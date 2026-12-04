package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"

	"github.com/wrongendpoint/wrongendpoint/internal/auth"
	"github.com/wrongendpoint/wrongendpoint/internal/config"
	"github.com/wrongendpoint/wrongendpoint/internal/delivery"
	"github.com/wrongendpoint/wrongendpoint/internal/ids"
	"github.com/wrongendpoint/wrongendpoint/internal/ingest"
	"github.com/wrongendpoint/wrongendpoint/internal/jsondiff"
	"github.com/wrongendpoint/wrongendpoint/internal/live"
	"github.com/wrongendpoint/wrongendpoint/internal/outbound"
	"github.com/wrongendpoint/wrongendpoint/internal/redact"
	"github.com/wrongendpoint/wrongendpoint/internal/rules"
	"github.com/wrongendpoint/wrongendpoint/internal/signature"
	"github.com/wrongendpoint/wrongendpoint/internal/store"
	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

func storeEndpointFilter(projectID string, archived bool) store.EndpointFilter {
	return store.EndpointFilter{ProjectID: projectID, IncludeArchived: archived}
}

var httpMethods = map[string]bool{"GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "HEAD": true, "OPTIONS": true}

// resolveSigning produces the signature headers for a synthetic request.
//
// A stored endpoint secret is used only inside the server, for requests that are
// delivered to that same endpoint. The explicit-secret form is used everywhere else.
func (s *Server) resolveSigning(ctx context.Context, ws string, endpoint *api.Endpoint, spec *api.SigningSpec, body []byte, header func(string) string) (map[string]string, error) {
	if spec == nil {
		return nil, nil
	}
	policy := signature.Policy{Provider: spec.Provider, HMAC: spec.HMAC}
	if spec.UseEndpointPolicy {
		if endpoint == nil {
			return nil, errInvalid("signing.use_endpoint_policy", "use_endpoint_policy requires an endpoint target.")
		}
		policy = endpoint.Verification
	}
	if policy.Provider == "" || policy.Provider == signature.None {
		return nil, nil
	}
	if err := policy.Validate(); err != nil {
		return nil, errInvalid("signing", err.Error())
	}
	secret := spec.Secret
	if secret == "" {
		if endpoint == nil {
			return nil, errInvalid("signing.secret", "A signing secret is required.")
		}
		secrets, err := s.store.ActiveEndpointSecrets(ctx, ws, endpoint.ID)
		if err != nil {
			return nil, s.mapStoreErr(err, "secrets")
		}
		if len(secrets) == 0 {
			return nil, errInvalid("signing.secret", "The endpoint has no signing secret. Add one or pass signing.secret.")
		}
		secret = secrets[0].Value
	}
	in := signature.SignInput{Body: body, MessageID: spec.MessageID, Header: header}
	if spec.Timestamp != nil {
		in.Timestamp = *spec.Timestamp
	}
	if in.MessageID == "" {
		in.MessageID = "msg_" + ids.Token(12)
	}
	headers, err := signature.Sign(policy, secret, in)
	if err != nil {
		return nil, errInvalid("signing", err.Error())
	}
	return headers, nil
}

// buildSend converts an API send request into an ingest request for an endpoint.
func (s *Server) buildSend(ctx context.Context, ws string, e *api.Endpoint, in api.SendInput, origin string) (*ingest.Request, error) {
	method := strings.ToUpper(strings.TrimSpace(in.Method))
	if method == "" {
		method = http.MethodPost
	}
	if !httpMethods[method] {
		return nil, errInvalid("method", "The HTTP method is not supported.")
	}
	path := in.Path
	if path == "" {
		path = "/"
	}
	if !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "?# \r\n") {
		return nil, errInvalid("path", "The path must start with / and must not contain ?, # or whitespace.")
	}
	body, err := decodeBody(in.Body, in.BodyEncoding)
	if err != nil {
		return nil, err
	}
	headers := make([]api.Header, 0, len(in.Headers)+4)
	hasCT, hasUA := false, false
	for _, h := range in.Headers {
		if !rules.ValidHeaderName(h.Name) || !rules.ValidHeaderValue(h.Value) {
			return nil, errInvalid("headers", "The header "+strconv.Quote(h.Name)+" is not valid.")
		}
		canon := http.CanonicalHeaderKey(h.Name)
		if outbound.IsHopHeader(canon) {
			continue
		}
		hasCT = hasCT || canon == "Content-Type"
		hasUA = hasUA || canon == "User-Agent"
		headers = append(headers, api.Header{Name: canon, Value: h.Value})
	}
	if !hasCT && len(body) > 0 {
		headers = append(headers, api.Header{Name: "Content-Type", Value: "application/json"})
	}
	if !hasUA {
		headers = append(headers, api.Header{Name: "User-Agent", Value: "WrongEndpoint/" + config.Version})
	}
	lookup := func(name string) string {
		for _, h := range headers {
			if strings.EqualFold(h.Name, name) {
				return h.Value
			}
		}
		return ""
	}
	signed, err := s.resolveSigning(ctx, ws, e, in.Signing, body, lookup)
	if err != nil {
		return nil, err
	}
	for name, value := range signed {
		canon := http.CanonicalHeaderKey(name)
		kept := headers[:0]
		for _, h := range headers {
			if http.CanonicalHeaderKey(h.Name) != canon {
				kept = append(kept, h)
			}
		}
		headers = append(kept, api.Header{Name: canon, Value: value})
	}
	headers = append(headers, api.Header{Name: "Content-Length", Value: strconv.Itoa(len(body))})
	info := infoFrom(ctx)
	return &ingest.Request{
		Method: method, Path: path, RawQuery: strings.TrimPrefix(in.Query, "?"), Headers: headers, Body: body,
		RemoteAddr: info.IP, Host: s.cfg.IngestBaseURL.Host, Proto: "HTTP/1.1", TLS: s.cfg.IngestBaseURL.Scheme == "https",
		Origin: origin, RequestID: info.ID,
	}, nil
}

func canReveal(p *auth.Principal) bool {
	return auth.RoleAtLeast(p.Role, api.RoleMember) && p.HasScope("events:reveal")
}

// eventDetail builds the API representation of an event. Unless reveal is set, credential
// headers, credential-like query parameters and the configured body fields are masked.
func (s *Server) eventDetail(ctx context.Context, ev *store.EventRow, reveal bool) (*api.EventDetail, error) {
	d := &api.EventDetail{Event: ev.Event, Verification: ev.Verification, SchemaErrors: ev.SchemaErrors}
	if reveal {
		d.Headers = ev.Headers
		d.QueryParams, _ = redact.Query(ev.Query, true)
		d.Body = displayBody(ev.Body, false)
		return d, nil
	}
	var cfg api.Redaction
	if ev.EndpointID != nil {
		ep, err := s.store.GetEndpoint(ctx, ev.WorkspaceID, *ev.EndpointID)
		if err != nil {
			return nil, s.mapStoreErr(err, "The endpoint")
		}
		cfg = ep.Redaction
	}
	var fields []string
	d.Headers, fields = redact.Headers(ev.Headers, cfg.Headers)
	var qf []string
	d.QueryParams, qf = redact.Query(ev.Query, false)
	fields = append(fields, qf...)
	if len(qf) > 0 {
		d.Query = redact.RawQuery(ev.Query)
	}
	body, bf, changed := redact.Body(ev.Body, cfg)
	fields = append(fields, bf...)
	d.Body = displayBody(body, changed)
	d.Body.Size = len(ev.Body)
	d.Redacted, d.RedactedFields = len(fields) > 0, fields
	return d, nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// curlCommand renders an event as a cURL command line.
func curlCommand(ev *store.EventRow, baseURL string, includeSensitive bool) api.CurlExport {
	out := api.CurlExport{IncludeSensitive: includeSensitive}
	query := ev.Query
	if !includeSensitive {
		query = redact.RawQuery(query)
	}
	url := strings.TrimRight(baseURL, "/")
	if ev.Path != "/" {
		url += ev.Path
	}
	if query != "" {
		url += "?" + query
	}
	var sb strings.Builder
	sb.WriteString("curl -X " + shellQuote(ev.Method) + " " + shellQuote(url))
	for _, h := range ev.Headers {
		canon := http.CanonicalHeaderKey(h.Name)
		if outbound.IsHopHeader(canon) || canon == "Accept-Encoding" || strings.HasPrefix(canon, "X-Forwarded-") || canon == "X-Real-Ip" || canon == "Forwarded" {
			continue
		}
		if !includeSensitive && delivery.IsSensitiveHeader(h.Name) {
			out.OmittedHeaders = append(out.OmittedHeaders, canon)
			continue
		}
		sb.WriteString(" \\\n  -H " + shellQuote(canon+": "+h.Value))
	}
	switch {
	case len(ev.Body) == 0:
	case len(ev.Body) > 256<<10 || !utf8.Valid(ev.Body) || strings.ContainsRune(string(ev.Body), 0):
		out.BodyOmitted = true
		sb.WriteString(" \\\n  --data-binary @body.bin")
	default:
		sb.WriteString(" \\\n  --data-binary " + shellQuote(string(ev.Body)))
	}
	out.Command = sb.String()
	return out
}

func compareEvents(l, r *api.EventDetail, lb, rb []byte) api.EventComparison {
	c := api.EventComparison{LeftID: l.ID, RightID: r.ID, Headers: []api.DiffEntry{}, Query: []api.DiffEntry{}, Body: []api.DiffEntry{}}
	if l.Method != r.Method {
		c.Method = &api.DiffEntry{Path: "method", Kind: "changed", Left: l.Method, Right: r.Method}
	}
	if l.Path != r.Path {
		c.Path = &api.DiffEntry{Path: "path", Kind: "changed", Left: l.Path, Right: r.Path}
	}
	pairs := func(list []api.Header, canon bool) map[string]any {
		m := map[string]any{}
		for _, h := range list {
			name := h.Name
			if canon {
				name = http.CanonicalHeaderKey(name)
			}
			if prev, ok := m[name]; ok {
				m[name] = prev.(string) + ", " + h.Value
			} else {
				m[name] = h.Value
			}
		}
		return m
	}
	strip := func(entries []api.DiffEntry) []api.DiffEntry {
		for i := range entries {
			entries[i].Path = strings.TrimPrefix(strings.TrimPrefix(entries[i].Path, "$."), "$")
			entries[i].Path = strings.TrimSuffix(strings.TrimPrefix(entries[i].Path, "['"), "']")
		}
		if entries == nil {
			return []api.DiffEntry{}
		}
		return entries
	}
	hd, _ := jsondiff.Diff(pairs(l.Headers, true), pairs(r.Headers, true))
	c.Headers = strip(hd)
	qd, _ := jsondiff.Diff(pairs(l.QueryParams, false), pairs(r.QueryParams, false))
	c.Query = strip(qd)

	lj, lok := rules.DecodeJSON(lb)
	rj, rok := rules.DecodeJSON(rb)
	switch {
	case lok && rok:
		c.BodyKind = "json"
		c.Body, c.BodyTruncated = jsondiff.Diff(lj, rj)
		if c.Body == nil {
			c.Body = []api.DiffEntry{}
		}
	case utf8.Valid(lb) && utf8.Valid(rb):
		c.BodyKind = "text"
		if string(lb) != string(rb) {
			c.Body = []api.DiffEntry{{Path: "$", Kind: "changed", Left: clip(string(lb)), Right: clip(string(rb))}}
		}
	default:
		c.BodyKind = "binary"
		if string(lb) != string(rb) {
			c.Body = []api.DiffEntry{{Path: "$", Kind: "changed", Left: fmt.Sprintf("%d bytes", len(lb)), Right: fmt.Sprintf("%d bytes", len(rb))}}
		}
	}
	c.Identical = c.Method == nil && c.Path == nil && len(c.Headers) == 0 && len(c.Query) == 0 && len(c.Body) == 0
	return c
}

func clip(s string) string {
	if len(s) > 2000 {
		return s[:2000] + "…"
	}
	return s
}

func (s *Server) registerEvents() {
	const tag = "Events"
	read := perm(api.RoleViewer, "events:read")

	type listIn struct {
		PageIn
		EndpointID   string    `query:"endpoint_id" format:"uuid" doc:"Only events of this endpoint."`
		MockID       string    `query:"mock_id" format:"uuid" doc:"Only requests recorded by this mock."`
		Source       string    `query:"source" enum:"endpoint,mock"`
		Method       string    `query:"method" maxLength:"10"`
		Verification string    `query:"verification" enum:"none,valid,invalid,missing,expired,error"`
		Q            string    `query:"q" maxLength:"200" doc:"Case-insensitive substring search in body text, path, query string and headers."`
		Since        time.Time `query:"since" doc:"Received at or after this time (RFC 3339)."`
		Until        time.Time `query:"until" doc:"Received before this time (RFC 3339)."`
		Accepted     string    `query:"accepted" enum:"true,false"`
		After        string    `query:"after" format:"uuid" doc:"Return events newer than this event, oldest first. Use to catch up after a stream interruption."`
	}
	reg(s, http.MethodGet, "/events", "list-events", tag, "List captured events", read,
		func(ctx context.Context, in *listIn) (*Out[api.Page[api.Event]], error) {
			f := store.EventFilter{EndpointID: in.EndpointID, MockID: in.MockID, Source: in.Source, Method: in.Method,
				Verification: in.Verification, Search: in.Q, After: in.After}
			if !in.Since.IsZero() {
				f.Since = &in.Since
			}
			if !in.Until.IsZero() {
				f.Until = &in.Until
			}
			if in.Accepted != "" {
				v := in.Accepted == "true"
				f.Accepted = &v
			}
			pg, err := s.store.ListEvents(ctx, mustPrincipal(ctx).WorkspaceID, f, in.params())
			if err != nil {
				return nil, s.mapStoreErr(err, "events")
			}
			// Summaries carry the query string; credential-like parameters are masked here as
			// in the event detail. Originals are available only through an audited reveal.
			for i := range pg.Items {
				pg.Items[i].Query = redact.RawQuery(pg.Items[i].Query)
			}
			return out(pg), nil
		}, describe("Events are ordered newest first. Summaries never contain bodies or headers. Credential-like query parameters are masked."))

	type getIn struct {
		IDIn
		Reveal bool `query:"reveal" doc:"Return original values instead of the redacted representation. Requires the member role and the events:reveal scope; the access is written to the audit log."`
	}
	reg(s, http.MethodGet, "/events/{id}", "get-event", tag, "Get an event with headers and body", read,
		func(ctx context.Context, in *getIn) (*Out[api.EventDetail], error) {
			p := mustPrincipal(ctx)
			if in.Reveal && !canReveal(p) {
				return nil, newError(http.StatusForbidden, "reveal_not_permitted", "Revealing redacted values requires the member role and the events:reveal scope.")
			}
			ev, err := s.store.GetEvent(ctx, p.WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The event")
			}
			d, err := s.eventDetail(ctx, ev, in.Reveal)
			if err != nil {
				return nil, err
			}
			if in.Reveal {
				s.audit(ctx, "event.reveal", "event", ev.ID, nil)
			}
			return out(*d), nil
		}, describe("The body is a display representation: UTF-8 text or base64, cut at 1 MiB, with configured redactions applied. The stored bytes are never modified; download them with the raw body operation."))

	reg(s, http.MethodGet, "/events/{id}/body", "download-event-body", tag, "Download the original request body", perm(api.RoleMember, "events:reveal"),
		func(ctx context.Context, in *IDIn) (*huma.StreamResponse, error) {
			ev, err := s.store.GetEvent(ctx, mustPrincipal(ctx).WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The event")
			}
			s.audit(ctx, "event.download", "event", ev.ID, nil)
			return &huma.StreamResponse{Body: func(hc huma.Context) {
				// Untrusted bytes: force a download and forbid sniffing or rendering.
				hc.SetHeader("Content-Type", "application/octet-stream")
				hc.SetHeader("Content-Disposition", `attachment; filename="event-`+ev.ID+`.bin"`)
				hc.SetHeader("X-Content-Type-Options", "nosniff")
				hc.SetHeader("Content-Security-Policy", "sandbox; default-src 'none'")
				hc.SetHeader("X-Original-Content-Type", ev.ContentType)
				hc.BodyWriter().Write(ev.Body) //nolint:errcheck
			}}, nil
		}, describe("Returns the exact bytes that were received, as application/octet-stream."))

	type curlIn struct {
		IDIn
		IncludeSensitive bool   `query:"include_sensitive" doc:"Include credential headers and query parameters. Requires the member role and the events:reveal scope."`
		BaseURL          string `query:"base_url" maxLength:"2048" doc:"Target URL to use instead of the endpoint's ingest URL, for example http://localhost:3000/webhooks."`
	}
	reg(s, http.MethodGet, "/events/{id}/curl", "export-event-curl", tag, "Export an event as a cURL command", read,
		func(ctx context.Context, in *curlIn) (*Out[api.CurlExport], error) {
			p := mustPrincipal(ctx)
			if in.IncludeSensitive && !canReveal(p) {
				return nil, newError(http.StatusForbidden, "reveal_not_permitted", "Including sensitive values requires the member role and the events:reveal scope.")
			}
			ev, err := s.store.GetEvent(ctx, p.WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The event")
			}
			base := in.BaseURL
			if base == "" {
				base = s.cfg.IngestBaseURL.String()
				switch {
				case ev.EndpointID != nil:
					if ep, err := s.store.GetEndpoint(ctx, p.WorkspaceID, *ev.EndpointID); err == nil {
						base += "/in/" + ep.Token
					}
				case ev.MockID != nil:
					if m, err := s.store.GetMock(ctx, p.WorkspaceID, *ev.MockID); err == nil {
						base += "/mock/" + m.Token
					}
				}
			}
			if in.IncludeSensitive {
				s.audit(ctx, "event.reveal", "event", ev.ID, map[string]any{"via": "curl"})
			}
			return out(curlCommand(ev, base, in.IncludeSensitive)), nil
		}, describe("Credential headers (Authorization, Cookie, API keys) and credential-like query parameters are omitted by default."))

	type compareIn struct {
		IDIn
		OtherID string `path:"other_id" format:"uuid"`
	}
	reg(s, http.MethodGet, "/events/{id}/compare/{other_id}", "compare-events", tag, "Compare two events structurally", read,
		func(ctx context.Context, in *compareIn) (*Out[api.EventComparison], error) {
			p := mustPrincipal(ctx)
			events, err := s.store.GetEvents(ctx, p.WorkspaceID, []string{in.ID, in.OtherID})
			if err != nil {
				return nil, s.mapStoreErr(err, "events")
			}
			var left, right *store.EventRow
			for i := range events {
				if events[i].ID == in.ID {
					left = &events[i]
				}
				if events[i].ID == in.OtherID {
					right = &events[i]
				}
			}
			if left == nil || right == nil {
				return nil, errNotFound("The event")
			}
			ld, err := s.eventDetail(ctx, left, false)
			if err != nil {
				return nil, err
			}
			rd, err := s.eventDetail(ctx, right, false)
			if err != nil {
				return nil, err
			}
			// Compare the redacted representations so that a diff never leaks masked values.
			return out(compareEvents(ld, rd, bodyBytes(ld.Body, left.Body), bodyBytes(rd.Body, right.Body))), nil
		}, describe("JSON bodies are compared structurally (objects by key, arrays by index). The comparison uses redacted representations."))

	type verifyIn struct {
		IDIn
		Body struct {
			Secret string            `json:"secret,omitempty" maxLength:"1024" doc:"Secret to verify with. Defaults to the endpoint's active secrets."`
			Policy *signature.Policy `json:"policy,omitempty" doc:"Policy to verify with. Defaults to the endpoint's policy."`
			AtNow  bool              `json:"at_now,omitempty" doc:"Check the timestamp against the current time instead of the arrival time."`
		}
	}
	reg(s, http.MethodPost, "/events/{id}/verify", "verify-event", tag, "Re-run signature verification for an event", perm(api.RoleMember, "events:read"),
		func(ctx context.Context, in *verifyIn) (*Out[signature.Outcome], error) {
			p := mustPrincipal(ctx)
			ev, err := s.store.GetEvent(ctx, p.WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The event")
			}
			var policy signature.Policy
			var secrets []signature.Secret
			if ev.EndpointID != nil {
				ep, err := s.store.GetEndpoint(ctx, p.WorkspaceID, *ev.EndpointID)
				if err != nil {
					return nil, s.mapStoreErr(err, "The endpoint")
				}
				policy = ep.Verification
				if in.Body.Secret == "" {
					if secrets, err = s.store.ActiveEndpointSecrets(ctx, p.WorkspaceID, ep.ID); err != nil {
						return nil, s.mapStoreErr(err, "secrets")
					}
				}
			}
			if in.Body.Policy != nil {
				policy = *in.Body.Policy
			}
			if err := policy.Validate(); err != nil {
				return nil, errInvalid("policy", err.Error())
			}
			if in.Body.Secret != "" {
				secrets = []signature.Secret{{ID: "provided", Value: in.Body.Secret}}
			}
			at := ev.ReceivedAt
			if in.Body.AtNow {
				at = time.Now()
			}
			header := func(name string) string { v, _ := ev.Input().Header(name); return v }
			res := signature.Verify(policy, secrets, signature.Request{Header: header, Body: ev.Body}, at)
			return out(res), nil
		}, describe("Diagnostic operation: the stored event is not changed. Use it to test a different secret or policy against the original bytes."))

	reg(s, http.MethodDelete, "/events/{id}", "delete-event", tag, "Delete an event", perm(api.RoleMember, "events:write"),
		func(ctx context.Context, in *IDIn) (*struct{}, error) {
			p := mustPrincipal(ctx)
			deleted, bytes, kept, err := s.store.DeleteEvents(ctx, p.WorkspaceID, []string{in.ID})
			if err != nil {
				return nil, s.mapStoreErr(err, "The event")
			}
			if kept > 0 {
				return nil, errConflict("active_deliveries", "The event has deliveries that are pending or running. Cancel them first.")
			}
			if deleted == 0 {
				return nil, errNotFound("The event")
			}
			s.ingest.Usage.Add(p.WorkspaceID, -int64(deleted), -bytes)
			s.audit(ctx, "event.delete", "event", in.ID, nil)
			return nil, nil
		}, status(http.StatusNoContent))

	type bulkDeleteIn struct {
		Body struct {
			EventIDs []string `json:"event_ids" minItems:"1" maxItems:"1000"`
		}
	}
	type bulkDeleteOut struct {
		Deleted int `json:"deleted"`
		Kept    int `json:"kept" doc:"Events kept because a delivery is still pending or running."`
	}
	reg(s, http.MethodPost, "/events/delete", "delete-events", tag, "Delete several events", perm(api.RoleMember, "events:write"),
		func(ctx context.Context, in *bulkDeleteIn) (*Out[bulkDeleteOut], error) {
			p := mustPrincipal(ctx)
			for _, id := range in.Body.EventIDs {
				if !ids.Valid(id) {
					return nil, errInvalid("event_ids", "event_ids contains an invalid identifier.")
				}
			}
			deleted, bytes, kept, err := s.store.DeleteEvents(ctx, p.WorkspaceID, in.Body.EventIDs)
			if err != nil {
				return nil, s.mapStoreErr(err, "events")
			}
			s.ingest.Usage.Add(p.WorkspaceID, -int64(deleted), -bytes)
			s.audit(ctx, "event.delete", "event", "", map[string]any{"deleted": deleted, "kept": kept})
			return out(bulkDeleteOut{Deleted: deleted, Kept: kept}), nil
		})
}

// bodyBytes returns the bytes to diff: the redacted text when redaction changed the body.
func bodyBytes(display api.EventBody, original []byte) []byte {
	if display.Redacted && display.Encoding == "utf8" {
		return []byte(display.Data)
	}
	return original
}

// handleStream serves the live event stream as server-sent events.
//
//	event: event     data: Event summary (JSON)
//	event: delivery  data: {"delivery_id": "...", "status": "..."}
//	event: resync    data: {}   (the client may have missed messages; re-fetch lists)
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	p, apiErr := s.authenticate(r, true)
	if apiErr != nil {
		writeError(w, r, apiErr)
		return
	}
	if !p.Allows(perm(api.RoleViewer, "events:read")) {
		writeError(w, r, newError(http.StatusForbidden, "insufficient_scope", "The live stream requires the events:read scope."))
		return
	}
	q := r.URL.Query()
	f := live.Filter{EndpointID: q.Get("endpoint_id"), MockID: q.Get("mock_id")}
	if (f.EndpointID != "" && !ids.Valid(f.EndpointID)) || (f.MockID != "" && !ids.Valid(f.MockID)) {
		writeError(w, r, newError(http.StatusBadRequest, "", "endpoint_id and mock_id must be identifiers."))
		return
	}
	if types := q.Get("types"); types != "" {
		f.Types = map[string]bool{}
		for _, t := range strings.Split(types, ",") {
			f.Types[strings.TrimSpace(t)] = true
		}
	}
	if s.hub.Count(p.WorkspaceID) >= 200 {
		w.Header().Set("Retry-After", "10")
		writeError(w, r, newError(http.StatusTooManyRequests, "", "Too many live connections for this workspace."))
		return
	}
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	sub := s.hub.Subscribe(p.WorkspaceID, f)
	defer s.hub.Unsubscribe(sub)
	write := func(payload string) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(20 * time.Second))
		if _, err := w.Write([]byte(payload)); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	if !write("retry: 2000\n: connected\n\n") {
		return
	}
	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()
	// Re-check authorization periodically so that revoked access ends open streams.
	recheck := time.NewTicker(time.Minute)
	defer recheck.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-recheck.C:
			if _, apiErr := s.authenticate(r, true); apiErr != nil {
				return
			}
		case <-heartbeat.C:
			if !write(": ping\n\n") {
				return
			}
		case m := <-sub.C:
			var sb strings.Builder
			if sub.Lagged() {
				sb.WriteString("event: resync\ndata: {}\n\n")
			}
			sb.WriteString("event: " + m.Type + "\n")
			if m.ID != "" && m.Type == "event" {
				sb.WriteString("id: " + m.ID + "\n")
			}
			sb.WriteString("data: ")
			sb.Write(m.Data)
			sb.WriteString("\n\n")
			if !write(sb.String()) {
				return
			}
		}
	}
}
