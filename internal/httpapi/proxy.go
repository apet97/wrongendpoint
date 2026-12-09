package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/ingest"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/schema"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

const proxyMaxBody = 64 << 10
const proxyOperationHeader = "X-WrongEndpoint-Operation-Id"
const proxyMutateHeader = "X-WrongEndpoint-Proxy-Mutate"
const proxyMirrorHeader = "X-WrongEndpoint-Proxy-Mirror"
const proxyRawHeader = "X-WrongEndpoint-Proxy-Raw"

func proxyRequestHeader(name string) bool {
	name = http.CanonicalHeaderKey(name)
	return !outbound.IsHopHeader(name) && !strings.HasPrefix(name, "X-Forwarded-") &&
		!strings.HasPrefix(name, "X-Wrongendpoint-") && !strings.HasPrefix(name, "Sec-") &&
		name != "Authorization" && name != "Idempotency-Key" && name != "X-Idempotency-Key" &&
		name != "Forwarded" && name != "Via" && name != "Origin" && name != "Accept-Encoding"
}

func proxyRequestHeaders(headers http.Header, credentials config.DataCredentials) ([]api.Header, int, error) {
	connection := outbound.ConnectionFields(headers)
	var result []api.Header
	size, omitted := 0, 0
	for _, name := range slices.Sorted(maps.Keys(headers)) {
		for _, value := range headers[name] {
			v, ok := credentials.PublicHeader(name, value)
			if !proxyRequestHeader(name) || connection[http.CanonicalHeaderKey(name)] || !ok || credentials.ContainsOutputCredential(name+" "+v) {
				omitted++
				continue
			}
			if v != value {
				omitted++
			}
			size += len(v) + len(name)
			if size > 16<<10 || len(result) >= 64 {
				return nil, 0, errInvalid("headers", "Proxy request headers exceed the supported limits.")
			}
			result = append(result, api.Header{Name: name, Value: v})
		}
	}
	return result, omitted, nil
}

func proxyAcceptsRequestBody(method string) bool {
	return method != http.MethodGet && method != http.MethodHead
}

func proxyOptions(r *http.Request, p *auth.Principal) (store.ProxyDispatch, error) {
	var options store.ProxyDispatch
	for _, opt := range []struct {
		name, scope, role string
		target            *bool
	}{
		{proxyMutateHeader, "proxy:mutate", api.RoleMember, &options.Mutate},
		{proxyMirrorHeader, "proxy:mirror", api.RoleMember, &options.Mirror},
		{proxyRawHeader, "proxy:raw", api.RoleAdmin, &options.Raw},
	} {
		v := r.Header.Values(opt.name)
		if len(v) == 0 || (len(v) == 1 && v[0] == "false") {
			continue
		}
		if len(v) != 1 || v[0] != "true" {
			return options, errInvalid("headers", "A proxy option must be true or false.")
		}
		if !p.Allows(perm(opt.role, opt.scope)) {
			return options, errForbidden("This API token cannot use the requested proxy action.")
		}
		*opt.target = true
	}
	return options, nil
}

func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	received := time.Now()
	workLimit, writeLimit := received.Add(70*time.Second), received.Add(85*time.Second)
	workContext, stopWork := context.WithDeadline(r.Context(), workLimit)
	defer stopWork()
	fail := func(err error) {
		var apiErr *Error
		if !errors.As(s.mapStoreErr(err, "The proxy exchange"), &apiErr) {
			apiErr = newError(http.StatusServiceUnavailable, "unavailable", "The proxy is temporarily unavailable.")
		}
		writeError(w, r, apiErr)
	}
	if !store.ProxyMethod(r.Method) || r.URL.IsAbs() || r.URL.Opaque != "" {
		fail(newError(http.StatusMethodNotAllowed, "method_not_allowed", "This proxy route does not support the request method."))
		return
	}
	if len(r.Header.Values("Authorization")) != 1 || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		fail(newError(http.StatusUnauthorized, "invalid_token", "Supply a workspace API token."))
		return
	}
	p, apiErr := s.authenticate(r.WithContext(workContext), true, false)
	if apiErr != nil {
		fail(apiErr)
		return
	}
	if p.Kind != auth.TokenPrincipal || p.IsDemo || p.ApprovalRequired || !p.Allows(perm(api.RoleMember, "proxy:forward")) {
		fail(errForbidden("Forwarding requires a regular workspace API token with proxy:forward."))
		return
	}
	path := r.PathValue("id")
	if !ids.Valid(path) || r.URL.EscapedPath() != "/api/v1/proxy/"+path+"/forward" {
		fail(errNotFound("The proxy route"))
		return
	}
	if !s.apiLimiter.Allow(infoFrom(r.Context()).IP) {
		fail(newError(http.StatusTooManyRequests, "rate_limited", "Too many proxy requests."))
		return
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery || legacyReturn(r) || r.Header.Get("X-WrongEndpoint-Effect-Id") != "" {
		fail(errInvalid("", "Proxy routes use the bound receiver URL and accept no query or incoming lineage metadata."))
		return
	}
	keys := r.Header.Values("Idempotency-Key")
	if len(keys) != 1 || strings.TrimSpace(keys[0]) == "" || len(keys[0]) > 200 {
		fail(errInvalid("idempotency_key", "Supply one Idempotency-Key of at most 200 characters."))
		return
	}
	options, err := proxyOptions(r, p)
	if err != nil {
		fail(err)
		return
	}
	credentials := s.cfg.DataCredentials().WithCookies(r.Header.Values("Cookie"))
	encoding := r.Header.Values("Content-Encoding")
	if len(encoding) > 0 && (len(encoding) != 1 || !strings.EqualFold(encoding[0], "identity")) {
		fail(newError(http.StatusUnsupportedMediaType, "unsupported_encoding", "Send an unencoded request body."))
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(min(proxyMaxBody, s.cfg.MaxBodyBytes))))
	if err != nil {
		var max *http.MaxBytesError
		if errors.As(err, &max) {
			fail(newError(http.StatusRequestEntityTooLarge, "payload_too_large", "The proxy request body exceeds its limit."))
		} else {
			fail(errInvalid("", "The proxy request body could not be read."))
		}
		return
	}
	if !proxyAcceptsRequestBody(r.Method) && len(body) != 0 {
		fail(errInvalid("body", "GET and HEAD proxy requests must have an empty body."))
		return
	}
	if credentials.ContainsOutputCredential(string(body)) {
		fail(errInvalid("", "The proxy request body contains a platform credential."))
		return
	}
	headers, omitted, err := proxyRequestHeaders(r.Header, credentials)
	if err != nil {
		fail(err)
		return
	}
	for _, values := range r.Trailer {
		omitted += len(values)
	}
	ctx := context.WithValue(r.Context(), principalKey, p)
	start := synchronousStart(p, keys[0], "proxy:forward", path, false)
	input := api.ProxyEvidence{Method: r.Method, RequestHeaders: headers, RequestBody: body, OmittedFields: omitted}
	// Fingerprint the accepted direction and requested authorities. The current
	// route revision is pinned by the exchange and never changes a bound key.
	content, _ := json.Marshal(struct {
		Method   string
		Headers  []api.Header
		Body     []byte
		Dispatch store.ProxyDispatch
	}{r.Method, headers, body, options})
	hash := sha256.Sum256(append(start.RequestHash, content...))
	start.RequestHash = hash[:]
	preflight := context.WithValue(workContext, principalKey, p)
	prior, err := s.store.LookupSynchronousStart(preflight, start.StartIdentity)
	if err != nil {
		fail(err)
		return
	}
	if prior != nil {
		s.writeProxyReceipt(ctx, w, r, p.WorkspaceID, prior.ID)
		return
	}
	route, err := s.store.ProxyRoute(preflight, p.WorkspaceID, path, false)
	if err != nil {
		fail(err)
		return
	}
	if !route.Enabled || route.Method != r.Method {
		fail(errNotFound("An enabled proxy route for this method"))
		return
	}
	if options.Mirror && route.ShadowDestinationID == "" {
		fail(errInvalid("headers", "This route has no shadow receiver."))
		return
	}
	options.UseProfile = route.ProfileID != ""
	if options.UseProfile && !p.HasScope("auth-profiles:use") {
		fail(errForbidden("The receiver credential requires auth-profiles:use."))
		return
	}
	destination, err := s.proxyDestination(preflight, p.WorkspaceID, route.DestinationID, input.Method)
	if err != nil {
		fail(err)
		return
	}
	// The primary's timeout also bounds the combined wire work. The
	// installation cap leaves time for durable settlement and the client write.
	workUntil := time.Now().Add(time.Duration(destination.TimeoutMs) * time.Millisecond)
	if workLimit.Before(workUntil) {
		workUntil = workLimit
	}
	wireCtx, stopWire := context.WithDeadline(preflight, workUntil)
	defer stopWire()
	result, evidence, err := s.runProxy(wireCtx, start, route, options, input, credentials, destination)
	if err != nil {
		fail(err)
		return
	}
	operation := result.Operation
	w.Header().Set(proxyOperationHeader, operation.ID)
	if !result.Dispatched {
		s.writeProxyReceipt(ctx, w, r, p.WorkspaceID, operation.ID)
		return
	}

	// The shadow gets the permitted original body, never a primary credential,
	// transformation or receiver response. Its parent and budget are checked
	// in the same transaction as its own independent physical reservation.
	canShadow := time.Until(workUntil) >= 100*time.Millisecond && wireCtx.Err() == nil
	if options.Mirror && canShadow && result.Operation.Status == "settled" && result.SendError == nil {
		shadow := synchronousStart(p, operation.ID, "proxy:mirror", path, false)
		shadow.Key = "proxy-shadow:" + operation.ID
		shadowInput := input
		shadowInput.RequestHeaders = nil
		for _, h := range input.RequestHeaders {
			if !delivery.IsSensitiveHeader(h.Name) && !strings.EqualFold(h.Name, "Cookie") {
				shadowInput.RequestHeaders = append(shadowInput.RequestHeaders, h)
			} else {
				shadowInput.OmittedFields++
			}
		}
		_, _, err = s.runProxy(wireCtx, shadow, route, store.ProxyDispatch{ParentID: operation.ID}, shadowInput, credentials, nil)
	}
	shadowOutcome := ""
	if options.Mirror {
		switch {
		case !canShadow || ctx.Err() != nil || result.Operation.Status != "settled" || result.SendError != nil:
			shadowOutcome = "skipped"
		case err != nil:
			shadowOutcome = "blocked"
		}
	}
	choice, reply := proxyReply(route, options, evidence.Upstream)
	projectProxyResponse(reply, credentials, nil, false)
	if reply != nil && reply.BodyOmitted {
		choice, reply = "unavailable", proxyLocal(http.StatusBadGateway, "No complete upstream response is available.\n")
	}
	if options.Mutate && route.DelayMs > 0 {
		timer := time.NewTimer(time.Duration(route.DelayMs) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
	}
	if ctx.Err() != nil {
		choice, reply = "cancelled", nil
	}
	evidence.Client = proxyClientRepresentation(r.Method, reply)
	// Use the live request for raw authorization and a detached context for
	// recording a local cancellation. Neither branch writes before commit.
	saveUntil := time.Now().Add(5 * time.Second)
	if writeLimit.Before(saveUntil) {
		saveUntil = writeLimit
	}
	saveCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), saveUntil)
	defer cancel()
	recordClient := func(txCtx context.Context, choice string) error {
		if shadowOutcome != "" {
			if err := s.store.RecordProxyShadow(txCtx, p.WorkspaceID, operation.ID, shadowOutcome); err != nil {
				return err
			}
		}
		return s.store.PrepareProxyClient(txCtx, p.WorkspaceID, operation.ID, choice, evidence)
	}
	err = s.store.Atomic(saveCtx, func(txCtx context.Context) error {
		if choice == "raw" {
			live, err := s.authenticate(r.WithContext(txCtx), true, false)
			if err != nil || live.ActorID() != p.ActorID() || !live.HasScope("proxy:forward") || !live.Allows(perm(api.RoleAdmin, "proxy:raw")) {
				return errForbidden("Raw proxy access changed before disclosure.")
			}
			if err := s.store.LockProxyDisclosure(txCtx, p.WorkspaceID, store.ExecutionActor{Kind: string(p.Kind), ID: p.ActorID(), Session: p.SessionID}, "proxy:forward"); err != nil {
				return err
			}
			if err := s.audit(txCtx, "proxy_exchange.inline_reveal", "proxy_exchange", operation.ID, nil); err != nil {
				return err
			}
		}
		return recordClient(txCtx, choice)
	})
	if err != nil {
		reply = proxyLocal(http.StatusServiceUnavailable, "Proxy response unavailable.\n")
		evidence.Client = proxyClientRepresentation(r.Method, reply)
		fallback := "unavailable"
		if choice == "raw" {
			fallback = "audit_error"
		}
		if saveErr := s.store.Atomic(saveCtx, func(ctx context.Context) error { return recordClient(ctx, fallback) }); saveErr != nil {
			fail(newError(http.StatusServiceUnavailable, "audit_unavailable", "The proxy response cannot be released."))
			return
		}
	}
	_ = http.NewResponseController(w).SetWriteDeadline(writeLimit)
	flushed := ctx.Err() == nil && reply != nil && writeProxyResponse(w, r, reply)
	framed := flushed && (!proxyHasBody(r.Method, reply.Status) || len(reply.Trailers) == 0)
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer finishCancel()
	if err := s.store.FinishProxyClient(finishCtx, p.WorkspaceID, operation.ID, flushed, framed); err != nil {
		s.log.Warn("settle proxy client observation", "operation_id", operation.ID, "error", err)
	}
}

func (s *Server) runProxy(ctx context.Context, start store.SynchronousStart, route *api.ProxyRoute, options store.ProxyDispatch, input api.ProxyEvidence, credentials config.DataCredentials, d *api.Destination) (delivery.ReceiverResult, api.ProxyEvidence, error) {
	var evidence api.ProxyEvidence
	ws := start.WorkspaceID
	destination, revision := route.DestinationID, route.DestinationRevision
	if options.ParentID != "" {
		destination, revision = route.ShadowDestinationID, *route.ShadowDestinationRevision
	}
	if d == nil {
		var err error
		d, err = s.proxyDestination(ctx, ws, destination, input.Method)
		if err != nil {
			return delivery.ReceiverResult{}, evidence, err
		}
	}
	if d.DispatchVersion != revision {
		return delivery.ReceiverResult{}, evidence, store.ErrDestinationBinding
	}
	request := outbound.Request{Method: input.Method, URL: d.URL, MaxResponseBytes: proxyMaxBody, CapturePartial: true}
	responseCredentials := credentials
	var encodedResponse, trailersComplete bool
	request.InspectResponseFields = func(headers, trailers http.Header, complete bool) {
		trailersComplete = complete
		if !complete {
			return
		}
		var cookies []string
		for _, fields := range []http.Header{headers, trailers} {
			cookies = append(cookies, fields.Values("Set-Cookie")...)
			cookies = append(cookies, fields.Values("Cookie")...)
			for _, value := range fields.Values("Content-Encoding") {
				encodedResponse = encodedResponse || !strings.EqualFold(strings.TrimSpace(value), "identity")
			}
		}
		responseCredentials = credentials.WithCookies(cookies)
	}
	if d.VerificationMethod != "local_enrollment" {
		u, err := s.outbound.Policy().CheckURL(d.URL)
		if err != nil {
			return delivery.ReceiverResult{}, evidence, err
		}
		request.PermitPeer = func(peer netip.AddrPort) bool { return s.applicationTargetAllowed(u, peer.Addr()) }
	}
	start.UsesMapping = options.Mutate && route.Mapping != nil
	if start.UsesMapping {
		if err := requireMappingGrant(mustPrincipal(ctx)); err != nil {
			return delivery.ReceiverResult{}, evidence, err
		}
	}
	start.ProxyWire = &request
	start.Prepare = func(txCtx context.Context, id string) (context.Context, error) {
		current, err := s.store.ProxyRoute(txCtx, ws, route.ID, true)
		if err != nil {
			return txCtx, err
		}
		if !current.Enabled || current.Revision != route.Revision {
			return txCtx, store.ErrConflict
		}
		if err := s.store.CheckProxyDestination(txCtx, ws, d, input.Method); err != nil {
			return txCtx, err
		}
		evidence = input
		evidence.URL = d.URL
		evidence.RequestHeaders = slices.Clone(input.RequestHeaders)
		if options.Mutate {
			if route.RequestBody != nil {
				evidence.RequestBody = []byte(*route.RequestBody)
			}
			for _, name := range slices.Sorted(maps.Keys(route.RequestHeaders)) {
				evidence.RequestHeaders = slices.DeleteFunc(evidence.RequestHeaders, func(h api.Header) bool { return strings.EqualFold(h.Name, name) })
				evidence.RequestHeaders = append(evidence.RequestHeaders, api.Header{Name: name, Value: route.RequestHeaders[name]})
			}
		}
		if start.UsesMapping {
			mapped, err := s.store.EvaluateMapping(txCtx, ws, *current.Mapping, input.RequestBody, nil, schema.PinnedInputs{}, false)
			if err != nil || len(mapped.Output) > proxyMaxBody {
				return txCtx, errInvalid("body", "The pinned mapping could not process the proxy body within its limit.")
			}
			mutation := &rules.OutRequest{}
			for _, h := range evidence.RequestHeaders {
				mutation.Headers = append(mutation.Headers, [2]string{h.Name, h.Value})
			}
			delivery.ApplyMappedBody(mutation, mapped)
			evidence.RequestBody = mutation.Body
			evidence.RequestHeaders = make([]api.Header, 0, len(mutation.Headers))
			for _, h := range mutation.Headers {
				evidence.RequestHeaders = append(evidence.RequestHeaders, api.Header{Name: h[0], Value: h[1]})
			}
		}
		if credentials.ContainsOutputCredential(string(evidence.RequestBody)) || credentials.ContainsOutputCredential(d.URL) {
			return txCtx, errInvalid("", "The receiver request contains a platform credential.")
		}
		wire := make([][2]string, 0, len(evidence.RequestHeaders))
		headerBytes := 0
		for _, h := range evidence.RequestHeaders {
			if credentials.ContainsOutputCredential(h.Name + " " + h.Value) {
				return txCtx, errInvalid("headers", "The receiver request contains a platform credential.")
			}
			headerBytes += len(h.Name) + len(h.Value)
			wire = append(wire, [2]string{h.Name, h.Value})
		}
		if headerBytes > 16<<10 || len(wire) > 64 {
			return txCtx, errInvalid("headers", "Proxy request headers exceed the supported limits.")
		}
		if options.UseProfile {
			evidence.ProfileRevision = route.ProfileRevision
			a, err := s.store.ProxyProfile(txCtx, ws, route.ProfileID, *route.ProfileRevision, d)
			if err != nil {
				return txCtx, err
			}
			for _, field := range []string{a.Token, a.Header, a.Value, a.Username, a.Password, a.Secret} {
				if credentials.ContainsOutputCredential(field) {
					return txCtx, errInvalid("profile_id", "A platform credential cannot be used at a proxy receiver.")
				}
			}
			wire, _, err = delivery.Finalize(&rules.OutRequest{Method: input.Method, URL: d.URL, Headers: wire, Body: evidence.RequestBody},
				delivery.DeliveryIdentity{}, a, time.Now())
			if err != nil {
				return txCtx, err
			}
		}
		request.Headers, request.Body = wire, evidence.RequestBody
		if err := s.store.BeginProxyExchange(txCtx, ws, id, route, options, evidence); err != nil {
			return txCtx, err
		}
		return txCtx, s.audit(txCtx, "proxy_exchange.dispatch", "proxy_exchange", id, map[string]any{"route_id": route.ID, "revision": route.Revision, "shadow": options.ParentID != ""})
	}
	result, err := delivery.SendPreparedDestination(ctx, s.store, s.outbound, start, d.ID, revision, true, &request,
		func(txCtx context.Context, result delivery.ReceiverResult) error {
			id, resp, sendErr := result.Operation.ID, result.Response, result.SendError
			evidence.Upstream = proxyObservedResponse(resp, sendErr, trailersComplete)
			if resp != nil && trailersComplete {
				projectProxyResponse(evidence.Upstream, responseCredentials, resp.ConnectionFields, encodedResponse)
			}
			state := "complete"
			switch {
			case evidence.Upstream != nil && (evidence.Upstream.Truncated || evidence.Upstream.Incomplete):
				state = "incomplete"
			case sendErr != nil:
				state = "unknown"
				var oe *outbound.Error
				if errors.As(sendErr, &oe) && (oe.Kind == outbound.KindBlocked || oe.Kind == outbound.KindDNS || oe.Kind == outbound.KindInvalidURL) {
					state = "blocked"
				}
			}
			return s.store.SaveProxyUpstream(txCtx, ws, id, state, evidence)
		})
	return result, evidence, err
}

func proxyObservedResponse(resp *outbound.Response, sendErr error, trailersComplete bool) *api.ProxyWireResponse {
	if resp == nil {
		return nil
	}
	reply := &api.ProxyWireResponse{Status: resp.Status, Truncated: resp.Truncated, OmittedFields: resp.OmittedFields,
		Incomplete: sendErr != nil || resp.Termination != "" || !trailersComplete,
		Body:       []byte{}, Headers: []api.Header{}, Trailers: []api.Header{}}
	// An unread trailer can name an opaque credential echoed anywhere in
	// the response, including in an otherwise permitted header name.
	if !trailersComplete {
		reply.BodyOmitted = len(resp.Body) > 0
		reply.OmittedFields += len(resp.Headers) + len(resp.Trailers)
		return reply
	}
	reply.Body = resp.Body
	for _, h := range resp.Headers {
		reply.Headers = append(reply.Headers, api.Header{Name: h[0], Value: h[1]})
	}
	for _, h := range resp.Trailers {
		reply.Trailers = append(reply.Trailers, api.Header{Name: h[0], Value: h[1]})
	}
	return reply
}

func proxyLocal(status int, body string) *api.ProxyWireResponse {
	return &api.ProxyWireResponse{Status: status, Body: []byte(body), Headers: []api.Header{{Name: "Content-Type", Value: "text/plain; charset=utf-8"}}, Trailers: []api.Header{}}
}

func proxyReply(route *api.ProxyRoute, options store.ProxyDispatch, observed *api.ProxyWireResponse) (string, *api.ProxyWireResponse) {
	if options.Mutate {
		if route.Fault == "unavailable" {
			return "fault", proxyLocal(http.StatusServiceUnavailable, "Proxy fault configured.\n")
		}
		if route.Reply != nil {
			return "override", proxyLocal(route.Reply.Status, route.Reply.Body)
		}
	}
	if !options.Raw {
		return "accepted", proxyLocal(http.StatusAccepted, "Proxy request recorded.\n")
	}
	if observed == nil || observed.Truncated || observed.Incomplete || observed.Status < 200 || observed.BodyOmitted {
		return "unavailable", proxyLocal(http.StatusBadGateway, "No complete upstream response is available.\n")
	}
	reply := *observed
	filter := func(values []api.Header) []api.Header {
		out := make([]api.Header, 0, len(values))
		for _, h := range values {
			if ingest.ResponseHeaderAllowed(h.Name) && !outbound.IsHopHeader(h.Name) && rules.ValidHeaderValue(h.Value) {
				out = append(out, h)
			} else {
				reply.OmittedFields++
			}
		}
		return out
	}
	reply.Headers, reply.Trailers = filter(reply.Headers), filter(reply.Trailers)
	return "raw", &reply
}

// Apply capture-time classification before sealing. Reveals recheck the
// filtered representation against the current installation credentials.
func projectProxyResponse(reply *api.ProxyWireResponse, credentials config.DataCredentials, connection map[string]bool, encoded bool) {
	if reply == nil {
		return
	}
	if len(reply.Body) > 0 && (encoded || credentials.ContainsOutputCredential(string(reply.Body))) {
		reply.Body = []byte{}
		reply.BodyOmitted = true
	}
	filter := func(values []api.Header) []api.Header {
		out := make([]api.Header, 0, len(values))
		for _, h := range values {
			v, ok := credentials.OutputHeader(h.Name, h.Value)
			name := http.CanonicalHeaderKey(h.Name)
			if !ok || connection[name] {
				reply.OmittedFields++
				continue
			}
			if v != h.Value {
				reply.OmittedFields++
			}
			out = append(out, api.Header{Name: h.Name, Value: v})
		}
		return out
	}
	reply.Headers, reply.Trailers = filter(reply.Headers), filter(reply.Trailers)
}

func (s *Server) writeProxyReceipt(ctx context.Context, w http.ResponseWriter, r *http.Request, ws, id string) {
	w.Header().Set(proxyOperationHeader, id)
	body, _ := json.Marshal(api.ProxyReceipt{OperationID: id})
	reply := proxyLocal(http.StatusAccepted, string(body)+"\n")
	reply.Headers[0].Value = "application/json"
	if writeProxyResponse(w, r, reply) {
		settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		if err := s.store.ConfirmProxyReceipt(settle, ws, id); err != nil {
			s.log.Warn("confirm proxy receipt flush", "operation_id", id, "error", err)
		}
	}
}

func proxyHasBody(method string, status int) bool {
	return method != http.MethodHead && status != http.StatusNoContent && status != http.StatusNotModified && status != http.StatusResetContent
}

func proxyClientRepresentation(method string, reply *api.ProxyWireResponse) *api.ProxyWireResponse {
	if reply != nil && !proxyHasBody(method, reply.Status) {
		client := *reply
		client.Body, client.Trailers = []byte{}, []api.Header{}
		return &client
	}
	return reply
}

func writeProxyResponse(w http.ResponseWriter, r *http.Request, reply *api.ProxyWireResponse) bool {
	for _, h := range reply.Headers {
		w.Header().Add(h.Name, h.Value)
	}
	hasBody := proxyHasBody(r.Method, reply.Status)
	if hasBody && len(reply.Trailers) == 0 {
		w.Header().Set("Content-Length", strconv.Itoa(len(reply.Body)))
	}
	if hasBody {
		names := map[string]bool{}
		for _, h := range reply.Trailers {
			names[h.Name] = true
		}
		for _, name := range slices.Sorted(maps.Keys(names)) {
			w.Header().Add("Trailer", name)
		}
	}
	w.WriteHeader(reply.Status)
	if hasBody {
		if _, err := w.Write(reply.Body); err != nil {
			return false
		}
		for _, h := range reply.Trailers {
			w.Header().Del(h.Name)
		}
		for _, h := range reply.Trailers {
			w.Header().Add(h.Name, h.Value)
		}
	}
	return http.NewResponseController(w).Flush() == nil && r.Context().Err() == nil
}
