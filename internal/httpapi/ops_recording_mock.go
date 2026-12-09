package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/ingest"
	"github.com/apet97/wrongendpoint/internal/redact"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

type recordingConversion struct {
	store.ProxyMockConversion
	Rule api.MockRule `json:"rule"`
}

func (s *Server) registerRecordingMocks() {
	type conversionIn struct {
		IDIn
		Body struct {
			MockID   string `json:"mock_id" format:"uuid"`
			Name     string `json:"name" minLength:"1" maxLength:"100"`
			Approved bool   `json:"approved" doc:"Confirm the complete, credential-free upstream response can be retained in this editable mock."`
		}
	}
	regAtomic(s, http.MethodPost, "/proxy/exchanges/{id}/mock-rule", "convert-proxy-recording", "Proxy", "Create an editable mock draft from a complete upstream recording",
		perm(api.RoleAdmin, "proxy:raw"), func(ctx context.Context, in *conversionIn) (*Out[recordingConversion], error) {
			p := mustPrincipal(ctx)
			ws := p.WorkspaceID
			if err := workflowGrant(p, "proxy:read", "mocks:read", "mocks:write"); err != nil {
				return nil, err
			}
			if !in.Body.Approved || strings.TrimSpace(in.Body.Name) == "" {
				return nil, errInvalid("approved", "Confirm that the upstream response can be retained as a mock fixture.")
			}
			if err := s.store.LockProxyDisclosure(ctx, ws, executionActor(p), "proxy:read"); err != nil {
				return nil, s.mapStoreErr(err, "proxy recording")
			}
			m, err := s.store.LockMock(ctx, ws, in.Body.MockID)
			if err != nil {
				return nil, s.mapStoreErr(err, "destination mock")
			}
			ex, err := s.store.ProxyExchange(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "proxy exchange")
			}
			v, err := s.store.ReadProxyEvidence(ctx, ws, in.ID)
			if errors.Is(err, store.ErrNotFound) {
				return nil, errConflict("evidence_unavailable", "The upstream recording is unavailable.")
			}
			if err != nil {
				return nil, s.mapStoreErr(err, "proxy recording")
			}
			if ex.UpstreamState != "complete" || v.Upstream == nil || v.Upstream.Truncated || v.Upstream.Incomplete || v.Upstream.BodyOmitted || v.ProfileRevision != nil {
				return nil, errConflict("incomplete_recording", "A complete recording without receiver credentials is required.")
			}
			// A deleted or previous conversion receipt cannot be reused to
			// overwrite a rule edited since approval.
			n, err := s.store.CountMockRules(ctx, ws, m.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "mock rules")
			}
			if n >= store.MaxMockRules {
				return nil, errLimit("The mock has reached its rule limit.")
			}
			tokens, err := s.store.RecordingRouteTokens(ctx, ws)
			if err != nil {
				return nil, s.mapStoreErr(err, "conversion credential policy")
			}
			rule, err := recordingRule(s.cfg.DataCredentials(), tokens, m.ID, strings.TrimSpace(in.Body.Name), v)
			if err != nil {
				return nil, err
			}
			if err = validateMockRule(rule, m.Profile, true); err != nil {
				return nil, err
			}
			created, err := s.store.CreateMockRule(ctx, s.store.DB(ctx), ws, rule)
			if err != nil {
				return nil, s.mapStoreErr(err, "mock rule")
			}
			receipt, err := s.store.SaveProxyMockReceipt(ctx, ws, store.ProxyMockConversion{
				ExchangeID: ex.ID, MockID: m.ID, RuleID: created.ID, RouteID: ex.RouteID, RouteRevision: ex.RouteRevision,
			})
			if err != nil {
				return nil, s.mapStoreErr(err, "conversion receipt")
			}
			if err = s.audit(ctx, "proxy_exchange.convert", "proxy_exchange", ex.ID, map[string]any{"mock_id": m.ID, "rule_id": created.ID, "route_revision": ex.RouteRevision}); err != nil {
				return nil, err
			}
			s.editedConfig(ctx, "mock:"+m.ID)
			return out(recordingConversion{*receipt, *created}), nil
		}, status(http.StatusCreated))
	reg(s, http.MethodGet, "/mocks/{id}/rules/{rule_id}/recording", "get-mock-recording-provenance", "Mocks", "Read the source receipt of a converted mock rule",
		perm(api.RoleViewer, "mocks:read"), func(ctx context.Context, in *struct {
			IDIn
			RuleID string `path:"rule_id" format:"uuid"`
		}) (*Out[store.ProxyMockConversion], error) {
			p := mustPrincipal(ctx)
			if err := workflowGrant(p, "proxy:read"); err != nil {
				return nil, err
			}
			row, err := s.store.ProxyMockReceipt(ctx, p.WorkspaceID, in.ID, in.RuleID)
			if err != nil {
				return nil, s.mapStoreErr(err, "recording provenance")
			}
			return out(*row), nil
		})
}

func recordingRule(credentials config.DataCredentials, tokens []string, mockID, name string, v *api.ProxyEvidence) (*api.MockRule, error) {
	blocked := func(value string) bool {
		lower := strings.ToLower(value)
		if credentials.ContainsOutputCredential(value) || strings.Contains(lower, "/in/") || strings.Contains(lower, "/mock/") {
			return true
		}
		for _, token := range tokens {
			if strings.Contains(value, token) {
				return true
			}
		}
		return false
	}
	u, err := url.Parse(v.URL)
	wire := v.Upstream
	if err != nil || credentials.ProtectedTarget(u) || u.RawQuery != "" || u.ForceQuery || strings.ContainsAny(u.Path, "{}*") || strings.Contains(strings.ToLower(u.EscapedPath()), "%2f") ||
		blocked(u.Path) || blocked(name) || blocked(string(wire.Body)) || !utf8.Valid(wire.Body) || len(wire.Trailers) > 0 ||
		wire.Status < 200 || wire.OmittedFields > 0 || v.RequestBodyOmitted {
		return nil, errConflict("unrepresentable_recording", "The recording contains protected, omitted or unsupported fields.")
	}
	for _, h := range v.RequestHeaders {
		if h.Sensitive || delivery.IsSensitiveHeader(h.Name) {
			return nil, errConflict("unrepresentable_recording", "Receiver credential headers prevent conversion.")
		}
	}
	if _, _, changed := redact.Body(wire.Body, api.Redaction{Patterns: []string{"bearer_token"}}); changed {
		return nil, errConflict("unrepresentable_recording", "Receiver output contains bearer credentials.")
	}
	path := u.Path
	if path == "" {
		path = "/"
	}
	response := api.MockResponse{Status: wire.Status, Body: string(wire.Body), Headers: map[string]string{}}
	for _, h := range wire.Headers {
		key := http.CanonicalHeaderKey(h.Name)
		if key == "Date" || key == "Content-Length" || key == "Transfer-Encoding" || key == "Connection" {
			continue
		}
		if delivery.IsSensitiveHeader(h.Name) || !ingest.ResponseHeaderAllowed(h.Name) || blocked(h.Name+" "+h.Value) {
			return nil, errConflict("unrepresentable_recording", "The recording contains response fields that cannot be replayed safely.")
		}
		if _, duplicate := response.Headers[key]; duplicate {
			return nil, errConflict("unrepresentable_recording", "The recording has repeated response fields that the mock cannot reproduce.")
		}
		response.Headers[key] = h.Value
	}
	return &api.MockRule{MockID: mockID, Name: name, Enabled: false, Method: v.Method, Path: path, Responses: []api.MockResponse{response}}, nil
}
