package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/danielgtaylor/huma/v2"
)

func (s *Server) proxyDestination(ctx context.Context, ws, id, method string) (*api.Destination, error) {
	d, err := s.store.GetDestination(ctx, ws, id, true)
	if err != nil {
		return nil, err
	}
	u, err := s.outbound.Policy().CheckURL(d.URL)
	if err != nil || s.cfg.DataCredentials().ProtectedTarget(u) {
		return nil, store.ErrDestinationBinding
	}
	if d.VerificationMethod == "local_enrollment" {
		if s.cfg.SelfReturnEndpoint(d.URL) == "" {
			return nil, store.ErrDestinationBinding
		}
	} else {
		peer, _ := netip.ParseAddr(u.Hostname())
		if !s.applicationTargetAllowed(u, peer) {
			return nil, store.ErrDestinationBinding
		}
	}
	if err := s.store.CheckProxyDestination(ctx, ws, d, method); err != nil {
		return nil, err
	}
	return d, nil
}

func (s *Server) prepareProxyRoute(ctx context.Context, ws string, b api.ProxySettings) (*api.ProxyRoute, error) {
	b.Name = strings.TrimSpace(b.Name)
	if b.Name == "" || !store.ProxyMethod(b.Method) || b.DestinationID == b.ShadowDestinationID {
		return nil, errInvalid("", "Choose a name, a supported method and distinct receivers.")
	}
	if b.Mapping != nil {
		if !proxyAcceptsRequestBody(b.Method) || b.RequestBody != nil {
			return nil, errInvalid("mapping", "Choose a body-capable method and either a mapping or a body override.")
		}
		if _, err := s.bindMapping(ctx, *b.Mapping); err != nil {
			return nil, err
		}
	}
	credentials := s.cfg.DataCredentials()
	for k, v := range b.RequestHeaders {
		if len(k) > 128 || len(v) > 4096 || !rules.ValidHeaderName(k) || !rules.ValidHeaderValue(v) ||
			!proxyRequestHeader(k) || delivery.IsSensitiveHeader(k) || credentials.ContainsOutputCredential(k+" "+v) {
			return nil, errInvalid("request_headers", "A request header is invalid or reserved.")
		}
	}
	if b.RequestBody != nil && (len(*b.RequestBody) > proxyMaxBody || credentials.ContainsOutputCredential(*b.RequestBody)) {
		return nil, errInvalid("request_body", "The request override exceeds its limits or contains a platform credential.")
	}
	if b.Reply != nil && (credentials.ContainsOutputCredential(b.Reply.Body) || len(b.Reply.Body) > 4096) {
		return nil, errInvalid("reply", "The local reply exceeds its limits or contains a platform credential.")
	}
	d, err := s.proxyDestination(ctx, ws, b.DestinationID, b.Method)
	if err != nil {
		return nil, err
	}
	route := &api.ProxyRoute{ProxySettings: b, DestinationRevision: d.DispatchVersion}
	if b.ShadowDestinationID != "" {
		shadow, err := s.proxyDestination(ctx, ws, b.ShadowDestinationID, b.Method)
		if err != nil {
			return nil, err
		}
		if shadow.URL == d.URL {
			return nil, errInvalid("shadow_destination_id", "The shadow must resolve to a different receiver resource.")
		}
		route.ShadowDestinationRevision = &shadow.DispatchVersion
	}
	if b.ProfileID != "" {
		if d.VerificationMethod == "local_enrollment" {
			return nil, errInvalid("profile_id", "An enrolled diagnostic return cannot use a credential profile.")
		}
		route.ProfileRevision, err = s.store.BindProxyProfile(ctx, ws, b.ProfileID, d)
		if err != nil {
			return nil, err
		}
	}
	return route, nil
}

func (s *Server) finishProxyRoute(route *api.ProxyRoute) *api.ProxyRoute {
	route.URL = s.cfg.IngestBaseURL.String() + "/api/v1/proxy/" + route.ID + "/forward"
	return route
}

func (s *Server) registerProxy() {
	const tag = "Proxy"
	s.describeProxyForward()
	s.registerRecordingMocks()
	read, manage := perm(api.RoleViewer, "proxy:read"), perm(api.RoleAdmin, "proxy:manage")
	type input struct{ Body api.ProxySettings }
	reg(s, http.MethodGet, "/proxy/routes", "list-proxy-routes", tag, "List recording proxy routes", read,
		func(ctx context.Context, in *PageIn) (*Out[api.Page[api.ProxyRoute]], error) {
			ret, err := s.store.ProxyRoutes(ctx, mustPrincipal(ctx).WorkspaceID, in.params())
			for i := range ret.Items {
				s.finishProxyRoute(&ret.Items[i])
			}
			return out(ret), s.mapStoreErr(err, "proxy routes")
		})
	reg(s, http.MethodGet, "/proxy/routes/{id}", "get-proxy-route", tag, "Get a recording proxy route", read,
		func(ctx context.Context, in *IDIn) (*Out[api.ProxyRoute], error) {
			ret, err := s.store.ProxyRoute(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, false)
			if err != nil {
				return nil, s.mapStoreErr(err, "The proxy route")
			}
			return out(*s.finishProxyRoute(ret)), nil
		})
	regAtomic(s, http.MethodPost, "/proxy/routes", "create-proxy-route", tag, "Bind a recording proxy to a proven receiver", manage,
		func(ctx context.Context, in *input) (*Out[api.ProxyRoute], error) {
			p := mustPrincipal(ctx)
			if p.IsDemo || !p.HasScope("destinations:read") {
				return nil, errForbidden("Proxy management requires a regular workspace and destination access.")
			}
			route, err := s.prepareProxyRoute(ctx, p.WorkspaceID, in.Body)
			if err != nil {
				return nil, s.mapStoreErr(err, "The receiver binding")
			}
			ret, err := s.store.SaveProxyRoute(ctx, p.WorkspaceID, *route)
			if errors.Is(err, store.ErrProxyLimit) {
				return nil, errLimit("The workspace can have at most 100 proxy routes.")
			}
			if err != nil {
				return nil, s.mapStoreErr(err, "The proxy route")
			}
			if err := s.audit(ctx, "proxy_route.create", "proxy_route", ret.ID, map[string]any{"revision": ret.Revision}); err != nil {
				return nil, err
			}
			return out(*s.finishProxyRoute(ret)), nil
		}, status(http.StatusCreated))
	type RevisionIn struct {
		IDIn
		Revision int64 `query:"revision" required:"true" minimum:"1"`
	}
	type replaceIn struct {
		RevisionIn
		Body api.ProxySettings
	}
	regAtomic(s, http.MethodPut, "/proxy/routes/{id}", "replace-proxy-route", tag, "Edit and rebind a recording proxy route", manage,
		func(ctx context.Context, in *replaceIn) (*Out[api.ProxyRoute], error) {
			p := mustPrincipal(ctx)
			if p.IsDemo || !p.HasScope("destinations:read") {
				return nil, errForbidden("Proxy management requires a regular workspace and destination access.")
			}
			if _, err := s.store.ProxyRoute(ctx, p.WorkspaceID, in.ID, false); err != nil {
				return nil, s.mapStoreErr(err, "The proxy route")
			}
			route, err := s.prepareProxyRoute(ctx, p.WorkspaceID, in.Body)
			if err != nil {
				return nil, s.mapStoreErr(err, "The receiver binding")
			}
			route.ID, route.Revision = in.ID, in.Revision
			ret, err := s.store.SaveProxyRoute(ctx, p.WorkspaceID, *route)
			if err != nil {
				return nil, s.mapStoreErr(err, "The proxy route")
			}
			if err := s.audit(ctx, "proxy_route.update", "proxy_route", ret.ID, map[string]any{"revision": ret.Revision}); err != nil {
				return nil, err
			}
			return out(*s.finishProxyRoute(ret)), nil
		})
	regAtomic(s, http.MethodDelete, "/proxy/routes/{id}", "delete-proxy-route", tag, "Remove a recording proxy route", manage,
		func(ctx context.Context, in *RevisionIn) (*struct{}, error) {
			if err := s.store.DeleteProxyRoute(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.Revision); err != nil {
				return nil, s.mapStoreErr(err, "The proxy route")
			}
			return nil, s.audit(ctx, "proxy_route.delete", "proxy_route", in.ID, nil)
		}, status(http.StatusNoContent))
	type exchangesIn struct {
		IDIn
		PageIn
	}
	reg(s, http.MethodGet, "/proxy/routes/{id}/exchanges", "list-proxy-exchanges", tag, "List retained proxy exchange receipts", read,
		func(ctx context.Context, in *exchangesIn) (*Out[api.Page[api.ProxyExchange]], error) {
			v, err := s.store.ProxyExchanges(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.params())
			return out(v), s.mapStoreErr(err, "proxy exchanges")
		})
	reg(s, http.MethodGet, "/proxy/exchanges/{id}", "get-proxy-exchange", tag, "Get an exchange receipt and its observer state", read,
		func(ctx context.Context, in *IDIn) (*Out[api.ProxyExchange], error) {
			v, err := s.store.ProxyExchange(ctx, mustPrincipal(ctx).WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The proxy exchange")
			}
			return out(*v), nil
		})
	regAtomic(s, http.MethodPost, "/proxy/exchanges/{id}/reveal", "reveal-proxy-exchange", tag, "Audit and reveal retained proxy evidence", perm(api.RoleAdmin, "proxy:raw"),
		func(ctx context.Context, in *IDIn) (*Out[api.ProxyEvidence], error) {
			p := mustPrincipal(ctx)
			if !p.HasScope("proxy:read") {
				return nil, errForbidden("Revealing an exchange requires proxy:read.")
			}
			if err := s.store.LockProxyDisclosure(ctx, p.WorkspaceID, store.ExecutionActor{Kind: string(p.Kind), ID: p.ActorID(), Session: p.SessionID}, "proxy:read"); err != nil {
				return nil, s.mapStoreErr(err, "The proxy exchange")
			}
			v, err := s.store.ReadProxyEvidence(ctx, p.WorkspaceID, in.ID)
			if errors.Is(err, store.ErrNotFound) {
				return nil, newError(http.StatusNotFound, "evidence_unavailable", "No retained exchange evidence is available.")
			}
			if err != nil {
				return nil, s.mapStoreErr(err, "The proxy exchange")
			}
			credentials := s.cfg.DataCredentials()
			if target, parseErr := url.Parse(v.URL); parseErr != nil || credentials.ProtectedTarget(target) || credentials.ContainsOutputCredential(v.URL) {
				v.URL = api.SensitiveValueMask
			}
			fields := make([]api.Header, 0, len(v.RequestHeaders))
			for _, h := range v.RequestHeaders {
				value, ok := credentials.OutputHeader(h.Name, h.Value)
				if !ok || value != h.Value {
					v.OmittedFields++
				}
				if ok {
					fields = append(fields, api.Header{Name: h.Name, Value: value})
				}
			}
			v.RequestHeaders = fields
			if credentials.ContainsOutputCredential(string(v.RequestBody)) {
				v.RequestBody = []byte{}
				v.RequestBodyOmitted = true
			}
			projectProxyResponse(v.Upstream, credentials, nil, false)
			projectProxyResponse(v.Client, credentials, nil, false)
			if err := s.audit(ctx, "proxy_exchange.reveal", "proxy_exchange", in.ID, nil); err != nil {
				return nil, err
			}
			return out(*v), nil
		})
}

// The raw data handler owns framing for HTTP status, body and trailers. Its
// public contract shares the API prefix and specifies the ingest origin.
func (s *Server) describeProxyForward() {
	for _, method := range []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"} {
		params := []*huma.Param{
			{Name: "id", In: "path", Required: true, Schema: &huma.Schema{Type: "string", Format: "uuid"}},
			{Name: "Idempotency-Key", In: "header", Required: true, Schema: &huma.Schema{Type: "string", MinLength: ptr(1), MaxLength: ptr(200)}},
			{Name: proxyMutateHeader, In: "header", Description: "Apply the configured transformation and local reply policy. Requires proxy:mutate.", Schema: &huma.Schema{Type: "boolean"}},
			{Name: proxyMirrorHeader, In: "header", Description: "Send one separately authorized shadow. Requires proxy:mirror.", Schema: &huma.Schema{Type: "boolean"}},
			{Name: proxyRawHeader, In: "header", Description: "Release the bounded upstream response after audit. Requires proxy:raw and an administrator role.", Schema: &huma.Schema{Type: "boolean"}},
		}
		raw := map[string]*huma.MediaType{"application/octet-stream": {Schema: &huma.Schema{Type: "string", Format: "binary"}}}
		headers := map[string]*huma.Param{proxyOperationHeader: {Description: "Durable exchange and effect identifier.", Schema: &huma.Schema{Type: "string", Format: "uuid"}}}
		reply := map[string]*huma.MediaType{
			"application/json": {Schema: &huma.Schema{Description: "An authorized raw response may contain any JSON value. A replay receipt is an object with an operation_id UUID."}},
			"text/plain":       {Schema: &huma.Schema{Type: "string"}},
			"*/*":              {Schema: &huma.Schema{Type: "string", Format: "binary"}},
		}
		op := &huma.Operation{
			Method: method, Path: "/proxy/{id}/forward", OperationID: "forward-proxy-" + strings.ToLower(method), Tags: []string{"Proxy"},
			Summary:     "Send to a bound recording proxy",
			Description: "Use the route URL on the ingest origin. Requires proxy:forward and a member role. GET and HEAD require an empty body. Other methods can send an unencoded body of at most 64 KiB. The selected method must match the route. The same key and request returns the original operation receipt without replaying an upstream response. The TypeScript SDK exposes this operation through proxy.forward.",
			Security:    []map[string][]string{{"bearerAuth": {}}}, Parameters: params,
			Extensions: map[string]any{"x-required-role": "member", "x-required-scope": "proxy:forward", "x-origin": "ingest"},
			Servers: []*huma.Server{{URL: "{ingestOrigin}/api/v1", Description: "Installation ingest origin", Variables: map[string]*huma.ServerVariable{
				"ingestOrigin": {Default: s.cfg.IngestBaseURL.String(), Description: "Use the origin of the saved proxy route URL."},
			}}},
			RequestBody: &huma.RequestBody{Content: raw},
			Responses: map[string]*huma.Response{
				"202":     {Description: "Local text acceptance, a JSON receipt for a previously bound operation, or an authorized upstream 202.", Headers: headers, Content: reply},
				"default": {Description: "A permitted receiver response, a local override, or a problem details response.", Content: raw, Headers: headers},
			},
		}
		if !proxyAcceptsRequestBody(method) {
			op.RequestBody = nil
		}
		if method == http.MethodHead {
			op.Responses["202"].Content = nil
			op.Responses["default"].Content = nil
		}
		s.OpenAPI().AddOperation(op)
	}
}
