package httpapi

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/ingest"
	"github.com/apet97/wrongendpoint/internal/redact"
	"github.com/apet97/wrongendpoint/internal/schema"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/danielgtaylor/huma/v2"
)

type contractRevisionIn struct {
	IDIn
	Revision int64 `query:"revision" minimum:"0"`
}

type contractEditIn struct {
	IDIn
	Revision int64 `query:"revision" required:"true" minimum:"1"`
	Body     api.ContractInput
}

type contractDocument struct {
	api.ContractRevision
	Document string `json:"document"`
}

func (s *Server) saveContract(ctx context.Context, id string, revision int64, input api.ContractInput) (*Out[api.ContractRevision], error) {
	name := strings.TrimSpace(input.Name)
	if name == "" {
		return nil, errInvalid("name", "Choose a contract name.")
	}
	doc, err := schema.ParseCustomerContract([]byte(input.Document))
	if err != nil {
		return nil, errInvalid("document", err.Error())
	}
	raw, err := doc.Document()
	if err != nil || len(raw) > 256<<10 || s.cfg.DataCredentials().ContainsOutputCredential(string(raw)) {
		return nil, errInvalid("document", "The normalized contract exceeds its storage limit, contains a platform credential or cannot be stored as JSON.")
	}
	row, err := s.store.SaveCustomerContract(ctx, mustPrincipal(ctx).WorkspaceID, id, name, revision, raw)
	if errors.Is(err, store.ErrContractLimit) {
		return nil, errLimit("The workspace can retain up to 32 contracts and 50 revisions per contract.")
	}
	if err != nil {
		return nil, s.mapStoreErr(err, "customer contract")
	}
	if _, err := schema.ParseCustomerContract([]byte(row.Document)); err != nil {
		return nil, errInvalid("document", err.Error())
	}
	if err = s.audit(ctx, "customer_contract.save", "customer_contract", row.ID, map[string]any{"revision": row.Revision}); err != nil {
		return nil, err
	}
	return out(row.ContractRevision), nil
}

func contractSourceScope(kind string) string {
	switch kind {
	case "capture":
		return "events:read"
	case "proxy":
		return "proxy:read"
	case "consumer":
		return "destinations:read"
	default:
		return ""
	}
}

func (s *Server) registerContracts() {
	const tag = "Contracts"
	read, manage := perm(api.RoleViewer, "contracts:read"), perm(api.RoleAdmin, "contracts:manage")
	reg(s, http.MethodGet, "/contracts", "list-customer-contracts", tag, "List customer OpenAPI contracts", read,
		func(ctx context.Context, _ *struct{}) (*Out[[]api.ContractRevision], error) {
			rows, err := s.store.CustomerContracts(ctx, mustPrincipal(ctx).WorkspaceID)
			return out(rows), s.mapStoreErr(err, "customer contracts")
		})
	reg(s, http.MethodGet, "/contracts/{id}", "get-customer-contract", tag, "Read a retained contract revision", read,
		func(ctx context.Context, in *contractRevisionIn) (*Out[contractDocument], error) {
			row, err := s.store.CustomerContract(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.Revision)
			if err != nil {
				return nil, s.mapStoreErr(err, "customer contract")
			}
			return out(contractDocument{row.ContractRevision, string(row.Document)}), nil
		})
	regAtomic(s, http.MethodPost, "/contracts", "import-customer-contract", tag, "Import a draft OpenAPI contract", manage,
		func(ctx context.Context, in *struct{ Body api.ContractInput }) (*Out[api.ContractRevision], error) {
			return s.saveContract(ctx, "", 0, in.Body)
		}, maxBody(2<<20), status(http.StatusCreated))
	regAtomic(s, http.MethodPut, "/contracts/{id}", "revise-customer-contract", tag, "Create an immutable draft revision", manage,
		func(ctx context.Context, in *contractEditIn) (*Out[api.ContractRevision], error) {
			return s.saveContract(ctx, in.ID, in.Revision, in.Body)
		}, maxBody(2<<20))
	type approvalIn struct {
		IDIn
		Body struct {
			Revision int64 `json:"revision" minimum:"1"`
		}
	}
	regAtomic(s, http.MethodPost, "/contracts/{id}/approve", "approve-customer-contract", tag, "Approve a specific draft for future observations", manage,
		func(ctx context.Context, in *approvalIn) (*Out[api.ContractRevision], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			if err := s.store.ApproveCustomerContract(ctx, ws, in.ID, in.Body.Revision); err != nil {
				return nil, s.mapStoreErr(err, "customer contract")
			}
			if err := s.audit(ctx, "customer_contract.approve", "customer_contract", in.ID, map[string]any{"revision": in.Body.Revision}); err != nil {
				return nil, err
			}
			row, err := s.store.CustomerContract(ctx, ws, in.ID, in.Body.Revision)
			if err != nil {
				return nil, s.mapStoreErr(err, "customer contract")
			}
			if _, err := schema.ParseCustomerContract([]byte(row.Document)); err != nil {
				return nil, errInvalid("revision", "The retained revision cannot be approved. Import a valid draft.")
			}
			return out(row.ContractRevision), nil
		})
	type bindingIn struct {
		IDIn
		Body api.ContractBindingInput
	}
	regAtomic(s, http.MethodPut, "/contracts/{id}/binding", "bind-customer-contract", tag, "Observe an endpoint or recording proxy with this contract", manage,
		func(ctx context.Context, in *bindingIn) (*Out[api.ContractBindingInput], error) {
			p := mustPrincipal(ctx)
			scope := "endpoints:write"
			if in.Body.Kind == "proxy" {
				scope = "proxy:manage"
			}
			if err := workflowGrant(p, contractSourceScope(in.Body.Kind), scope); err != nil {
				return nil, err
			}
			if err := s.store.BindCustomerContract(ctx, p.WorkspaceID, in.ID, in.Body); err != nil {
				return nil, s.mapStoreErr(err, "contract binding")
			}
			if err := s.audit(ctx, "customer_contract.bind", "customer_contract", in.ID, map[string]any{"source": in.Body.Kind, "source_id": in.Body.SourceID, "allow_unsigned": in.Body.AllowUnsigned}); err != nil {
				return nil, err
			}
			return out(in.Body), nil
		})
	type observationsIn struct {
		IDIn
		PageIn
		Source string `query:"source" enum:"capture,proxy,consumer" required:"true"`
	}
	regAtomic(s, http.MethodGet, "/contracts/{id}/observations", "list-contract-observations", tag, "Read directional findings by evidence source", read,
		func(ctx context.Context, in *observationsIn) (*Out[api.Page[api.ContractObservation]], error) {
			p := mustPrincipal(ctx)
			if !p.HasScope(contractSourceScope(in.Source)) {
				return nil, errForbidden("Reading findings requires access to their evidence source.")
			}
			rows, err := s.store.ContractHistory(ctx, p.WorkspaceID, in.ID, in.Source, in.params())
			if err != nil {
				return nil, s.mapStoreErr(err, "contract observations")
			}
			if in.Source == "capture" {
				reveal := canReveal(p) && !p.ApprovalRequired
				protected := 0
				for i := range rows.Items {
					observation := &rows.Items[i]
					if observation.Direction == "response" && observation.Finding.Outcome != "evidence_unavailable" {
						protected++
						if !reveal {
							observation.Finding = contractIncomplete("protected")
						}
					}
				}
				if reveal && protected > 0 {
					if err = s.store.LockCaptureFindingDisclosure(ctx, p.WorkspaceID, executionActor(p)); err != nil {
						return nil, s.mapStoreErr(err, "contract observations")
					}
					if err = s.audit(ctx, "customer_contract.capture_response_findings", "customer_contract", in.ID, map[string]any{"items": protected}); err != nil {
						return nil, err
					}
				}
			}
			if in.Source == "proxy" && len(rows.Items) > 0 {
				if p.Allows(perm(api.RoleAdmin, "proxy:raw")) && !p.ApprovalRequired {
					if err = s.store.LockProxyDisclosure(ctx, p.WorkspaceID, executionActor(p), "proxy:read"); err != nil {
						return nil, s.mapStoreErr(err, "contract observations")
					}
					if err = s.audit(ctx, "customer_contract.proxy_findings", "customer_contract", in.ID, map[string]any{"items": len(rows.Items)}); err != nil {
						return nil, err
					}
				} else {
					for i := range rows.Items {
						rows.Items[i].Finding = contractIncomplete("protected")
					}
				}
			}
			return out(rows), nil
		})
	type compareIn struct {
		IDIn
		From int64 `query:"from" required:"true" minimum:"1"`
		To   int64 `query:"to" required:"true" minimum:"1"`
	}
	reg(s, http.MethodGet, "/contracts/{id}/compatibility", "compare-contract-revisions", tag, "Compare request and response compatibility", read,
		func(ctx context.Context, in *compareIn) (*Out[api.ContractCompatibility], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			a, err := s.loadContract(ctx, ws, in.ID, in.From)
			if err != nil {
				return nil, err
			}
			b, err := s.loadContract(ctx, ws, in.ID, in.To)
			if err != nil {
				return nil, err
			}
			return out(schema.CompareCustomerContracts(a, b)), nil
		})

	type diagnosticIn struct {
		IDIn
		Body struct {
			EventID  string `json:"event_id" format:"uuid"`
			Revision int64  `json:"revision" minimum:"1"`
		}
	}
	reg(s, http.MethodPost, "/contracts/{id}/preview", "preview-contract-event", tag, "Validate the visible Inbox request offline", read,
		func(ctx context.Context, in *diagnosticIn) (*Out[api.ContractFinding], error) {
			p := mustPrincipal(ctx)
			ev, err := s.computationEvent(ctx, in.Body.EventID, false)
			if err != nil {
				return nil, err
			}
			c, err := s.loadContract(ctx, p.WorkspaceID, in.ID, in.Body.Revision)
			if err != nil {
				return nil, err
			}
			e := captureContractRequest(ev)
			projectContractInputs(&e, ev.Redaction)
			return out(c.Validate(e, "request")), nil
		}, func(op *huma.Operation) { op.Metadata["offline"] = true })
	regAtomic(s, http.MethodPost, "/contracts/{id}/diagnose", "diagnose-contract-event", tag, "Audit validation of an original Inbox request", perm(api.RoleAdmin, "diagnostics:original"),
		func(ctx context.Context, in *diagnosticIn) (*Out[api.ContractFinding], error) {
			p := mustPrincipal(ctx)
			if !p.HasScope("contracts:read") {
				return nil, errForbidden("Contract diagnostics require contracts:read.")
			}
			ev, err := s.computationEvent(ctx, in.Body.EventID, true)
			if err != nil {
				return nil, err
			}
			c, err := s.loadContract(ctx, p.WorkspaceID, in.ID, in.Body.Revision)
			if err != nil {
				return nil, err
			}
			if err = s.audit(ctx, "event.diagnose", "event", ev.ID, map[string]any{"via": "customer_openapi", "contract_id": in.ID, "revision": in.Body.Revision}); err != nil {
				return nil, err
			}
			return out(c.Validate(captureContractRequest(ev), "request")), nil
		})
	s.registerConsumerContracts()
}

func (s *Server) loadContract(ctx context.Context, ws, id string, revision int64) (*schema.CustomerContract, error) {
	row, err := s.store.CustomerContract(ctx, ws, id, revision)
	if err != nil {
		return nil, s.mapStoreErr(err, "customer contract revision")
	}
	c, err := schema.ParseCustomerContract([]byte(row.Document))
	if err != nil {
		return nil, s.mapStoreErr(err, "customer contract revision")
	}
	return c, nil
}

func contractHeaders(fields []api.Header) http.Header {
	h := http.Header{}
	for _, field := range fields {
		h.Add(field.Name, field.Value)
	}
	return h
}

func captureContractRequest(e *store.EventRow) schema.ContractExchange {
	return schema.ContractExchange{Method: e.Method, Path: e.Path, Query: e.Query, RequestHeaders: contractHeaders(e.Headers),
		RequestBody: e.Body}
}

func projectContractInputs(e *schema.ContractExchange, policy api.Redaction) {
	protectedHeader := func(name string) bool {
		return redact.IsSensitiveHeader(name) || slices.ContainsFunc(policy.Headers, func(field string) bool {
			return strings.EqualFold(strings.TrimSpace(field), name)
		})
	}
	e.ProtectedRequestBody = len(policy.JSONFields) > 0 || len(policy.Patterns) > 0 || protectedHeader("Content-Type")
	e.ProtectedResponseBody = e.ProtectedRequestBody
	e.ProtectedRequestParameter = func(location, name string) bool {
		switch location {
		case "cookie":
			return protectedHeader("Cookie")
		case "header":
			return protectedHeader(name)
		case "query":
			return redact.IsSensitiveQuery(name)
		default:
			return false
		}
	}
	e.ProtectedResponseHeader = protectedHeader
}

func contractIncomplete(code string) api.ContractFinding {
	outcome := "indeterminate"
	if code == "evidence_unavailable" {
		outcome = code
	}
	return api.ContractFinding{Outcome: outcome, Issues: []api.ContractIssue{{Location: "exchange", Code: code}}}
}

func (s *Server) evaluateCaptureContract(ctx context.Context, work *store.CustomerObservationWork, c *schema.CustomerContract) (api.ContractFinding, error) {
	ev, err := s.store.RetainedContractCapture(ctx, work.WorkspaceID, work.EvidenceID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && (ev.Exchange == nil || ev.EndpointID == nil || !ev.Accepted)) {
		return contractIncomplete("evidence_unavailable"), nil
	}
	if err != nil {
		return api.ContractFinding{}, err
	}
	ex := ev.Exchange
	ev.Project(ev.Redaction)
	e := captureContractRequest(ev)
	projectContractInputs(&e, ev.Redaction)
	if work.Direction == "request" {
		e.RequestUnknown = ex.RequestBodyState != "available" && ex.RequestBodyState != "missing"
		return c.Validate(e, work.Direction), nil
	}
	if ev.ExchangeResponseState == nil || *ev.ExchangeResponseState != "available" {
		e.ResponseUnknown = true
	} else {
		e.Status = ev.ResponseStatus
		e.ResponseUnknown = (ex.ResponseBodyState != "available" && ex.ResponseBodyState != "missing") ||
			(ex.ResponseBodyState == "available" && ex.ResponseBody == nil)
		h, _ := redact.Headers(ingest.ResponseEvidence(*ex, ev.ID, ev.RequestID), ev.Redaction.Headers)
		e.ResponseHeaders = contractHeaders(h)
		if ex.ResponseBody != nil {
			body := []byte(ex.ResponseBody.Data)
			if ex.ResponseBody.Encoding == "base64" {
				body, err = base64.StdEncoding.DecodeString(ex.ResponseBody.Data)
			}
			e.ResponseUnknown = e.ResponseUnknown || err != nil || ex.ResponseBody.Truncated
			e.ResponseBody, _, _ = redact.Body(body, ev.Redaction)
		}
	}
	return c.Validate(e, work.Direction), nil
}

func proxyContractExchange(v *api.ProxyEvidence) schema.ContractExchange {
	u, err := url.Parse(v.URL)
	e := schema.ContractExchange{Method: v.Method, RequestHeaders: contractHeaders(v.RequestHeaders), RequestBody: v.RequestBody, RequestUnknown: v.RequestBodyOmitted, ResponseUnknown: true}
	if err != nil {
		e.RequestUnknown = true
		return e
	}
	e.Path, e.Query = u.EscapedPath(), u.RawQuery
	if v.Upstream != nil {
		e.Status, e.ResponseHeaders, e.ResponseBody = v.Upstream.Status, contractHeaders(v.Upstream.Headers), v.Upstream.Body
		e.ResponseFieldsOmitted = v.Upstream.OmittedFields > 0
		e.ResponseUnknown = v.Upstream.Incomplete || v.Upstream.Truncated || v.Upstream.BodyOmitted
	}
	if v.ProfileRevision != nil {
		// Authenticated receiver state can encode secrets in status, shape or fields.
		e.ResponseUnknown = true
	}
	return e
}

func (s *Server) evaluateProxyContract(ctx context.Context, work *store.CustomerObservationWork, c *schema.CustomerContract) (api.ContractFinding, error) {
	v, err := s.store.ReadProxyEvidence(ctx, work.WorkspaceID, work.EvidenceID)
	if errors.Is(err, store.ErrNotFound) {
		return contractIncomplete("evidence_unavailable"), nil
	}
	if err != nil {
		return api.ContractFinding{}, err
	}
	e := proxyContractExchange(v)
	if s.cfg.DataCredentials().ContainsOutputCredential(v.URL) {
		return contractIncomplete("protected"), nil
	}
	return c.Validate(e, work.Direction), nil
}

// Poll the admission-owned records so a dropped wake or post-commit crash
// cannot drop or duplicate a finding. Claim and settlement share a transaction.
func (s *Server) RunContractObservations(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		err := s.store.Atomic(ctx, func(txCtx context.Context) error {
			work, err := s.store.ClaimContractObservation(txCtx)
			if err != nil {
				return err
			}
			row, err := s.store.CustomerContract(txCtx, work.WorkspaceID, work.ContractID, work.Revision)
			if err != nil {
				return err
			}
			c, err := schema.ParseCustomerContract([]byte(row.Document))
			if err != nil {
				return s.store.SaveContractFinding(txCtx, work.WorkspaceID, work.ID, contractIncomplete("invalid_revision"))
			}
			f := contractIncomplete("incomplete")
			switch work.Source {
			case "capture":
				f, err = s.evaluateCaptureContract(txCtx, work, c)
			case "proxy":
				f, err = s.evaluateProxyContract(txCtx, work, c)
			}
			if err != nil {
				return err
			}
			return s.store.SaveContractFinding(txCtx, work.WorkspaceID, work.ID, f)
		})
		delay := time.Duration(0)
		if err != nil {
			delay = 200 * time.Millisecond
			if !errors.Is(err, store.ErrNotFound) && ctx.Err() == nil {
				s.log.Warn("settle contract observation", "error", err)
			}
		}
		timer.Reset(delay)
	}
}
