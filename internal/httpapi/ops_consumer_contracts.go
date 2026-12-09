package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/schema"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func (s *Server) verificationReceiver(ctx context.Context, ws, id, method string) (*api.Destination, *url.URL, error) {
	d, err := s.store.GetDestination(ctx, ws, id, true)
	if err != nil {
		return nil, nil, err
	}
	u, err := s.verificationURL(d)
	if err != nil {
		return nil, nil, err
	}
	if err = s.store.CheckProxyDestination(ctx, ws, d, method); err != nil {
		return nil, nil, err
	}
	return d, u, nil
}

func (s *Server) verificationURL(d *api.Destination) (*url.URL, error) {
	u, err := s.outbound.Policy().CheckURL(d.URL)
	if err != nil || s.cfg.DataCredentials().ProtectedTarget(u) || d.VerificationMethod == "local_enrollment" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, store.ErrDestinationBinding
	}
	peer, _ := netip.ParseAddr(u.Hostname())
	if !s.applicationTargetAllowed(u, peer) {
		return nil, store.ErrDestinationBinding
	}
	return u, nil
}

func (s *Server) verificationRequest(u *url.URL, method string, body []byte) outbound.Request {
	r := outbound.Request{URL: u.String(), Method: method, Body: body, MaxResponseBytes: 64 << 10,
		PermitPeer: func(peer netip.AddrPort) bool { return s.applicationTargetAllowed(u, peer.Addr()) }}
	if len(body) > 0 {
		r.Headers = [][2]string{{"Content-Type", "application/json"}}
	}
	return r
}

func (s *Server) registerConsumerContracts() {
	type startIn struct {
		IDIn
		Key  string `header:"Idempotency-Key" required:"true" minLength:"1" maxLength:"200"`
		Body api.ContractProviderInput
	}
	reg(s, http.MethodPost, "/contracts/{id}/verify", "verify-consumer-contract", "Contracts", "Verify a pinned consumer contract against a proven provider",
		perm(api.RoleMember, "contracts:verify"), func(ctx context.Context, in *startIn) (*Out[api.ReceiverOperation], error) {
			p := mustPrincipal(ctx)
			if err := workflowGrant(p, "contracts:read", "destinations:read"); err != nil {
				return nil, err
			}
			if p.IsDemo || (in.Body.JSON != "" && (in.Body.Method != "POST" || !json.Valid([]byte(in.Body.JSON)) ||
				s.cfg.DataCredentials().ContainsOutputCredential(in.Body.JSON))) {
				return nil, errInvalid("json", "Supply credential-free JSON for a POST or leave the body empty.")
			}
			requestIdentity, _ := json.Marshal(in.Body)
			start := synchronousStart(p, in.Key, "contracts:verify", in.ID+":"+string(requestIdentity), false)
			if prior, err := s.store.LookupSynchronousStart(ctx, start.StartIdentity); prior != nil || err != nil {
				if err != nil {
					return nil, s.featureError(err, "consumer verification")
				}
				return out(*prior), nil
			}
			ver, err := s.loadContract(ctx, p.WorkspaceID, in.ID, in.Body.Revision)
			if err != nil {
				return nil, err
			}
			d, u, err := s.verificationReceiver(ctx, p.WorkspaceID, in.Body.DestinationID, in.Body.Method)
			if err != nil {
				return nil, s.featureError(err, "provider receiver")
			}
			req := s.verificationRequest(u, in.Body.Method, []byte(in.Body.JSON))
			start.WireBytes = len(req.Body) + req.MaxResponseBytes
			ex := schema.ContractExchange{Method: in.Body.Method, Path: u.EscapedPath(), RequestBody: req.Body, RequestHeaders: http.Header{}}
			if len(req.Body) > 0 {
				ex.RequestHeaders.Set("Content-Type", "application/json")
			}
			requestFinding := ver.Validate(ex, "request")
			var report string
			start.Prepare = func(txCtx context.Context, operation string) (context.Context, error) {
				if err := s.store.CheckProxyDestination(txCtx, p.WorkspaceID, d, in.Body.Method); err != nil {
					return txCtx, err
				}
				var err error
				report, err = s.store.BeginConsumerContract(txCtx, p.WorkspaceID, in.ID, in.Body.Revision, d.ID, operation, requestFinding)
				if err != nil {
					return txCtx, err
				}
				return txCtx, s.audit(txCtx, "customer_contract.verify", "customer_contract", in.ID, map[string]any{"revision": in.Body.Revision, "destination_id": d.ID, "operation_id": operation})
			}
			result, err := delivery.SendPreparedDestination(ctx, s.store, s.outbound, start, d.ID, d.DispatchVersion, true, &req,
				func(txCtx context.Context, result delivery.ReceiverResult) error {
					s.projectConsumerResponse(&ex, result)
					return s.store.SaveContractFinding(txCtx, p.WorkspaceID, report, ver.Validate(ex, "response"))
				})
			if err != nil {
				return nil, s.featureError(err, "consumer verification")
			}
			if result.Operation == nil {
				return nil, s.featureError(store.ErrEffectUnavailable, "consumer verification")
			}
			return out(*result.Operation), nil
		}, maxBody(256<<10))
}

func (s *Server) projectConsumerResponse(ex *schema.ContractExchange, result delivery.ReceiverResult) {
	r := result.Response
	ex.ResponseUnknown = result.SendError != nil || r == nil
	if r == nil {
		return
	}
	complete := !r.Truncated && r.Termination == "" && r.OmittedFields == 0
	observed := proxyObservedResponse(r, result.SendError, complete)
	var cookies []string
	var encoded bool
	for _, fields := range [][]api.Header{observed.Headers, observed.Trailers} {
		for _, h := range fields {
			switch http.CanonicalHeaderKey(h.Name) {
			case "Set-Cookie", "Cookie":
				cookies = append(cookies, h.Value)
			case "Content-Encoding":
				encoded = encoded || !strings.EqualFold(strings.TrimSpace(h.Value), "identity")
			}
		}
	}
	projectProxyResponse(observed, s.cfg.DataCredentials().WithCookies(cookies), r.ConnectionFields, encoded)
	ex.Status, ex.ResponseBody, ex.ResponseHeaders = observed.Status, observed.Body, contractHeaders(observed.Headers)
	ex.ResponseUnknown = ex.ResponseUnknown || !complete || observed.BodyOmitted
	ex.ResponseFieldsOmitted = observed.OmittedFields > 0
}

func verificationErrorKind(err error) string {
	var wire *outbound.Error
	if errors.As(err, &wire) {
		return wire.Kind
	}
	if errors.Is(err, context.Canceled) {
		return outbound.KindCanceled
	}
	return "failed"
}
