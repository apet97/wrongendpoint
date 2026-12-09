package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/ingest"
	"github.com/apet97/wrongendpoint/internal/mock"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

const maxRulesPerMock = 500

func (s *Server) finishMock(m *api.Mock) *api.Mock {
	m.URL = s.cfg.IngestBaseURL.String() + "/mock/" + m.Token
	return m
}

func validateMockRule(r *api.MockRule, profile string, newResponses bool) error {
	if r.Method == "" {
		r.Method = "*"
	}
	r.Method = strings.ToUpper(r.Method)
	if r.SequenceMode == "" {
		r.SequenceMode = "cycle"
	}
	for i := range r.Responses {
		for name := range r.Responses[i].Headers {
			if !ingest.ResponseHeaderAllowed(name) {
				return errInvalid("responses", "The response header "+name+" cannot be configured.")
			}
		}
		if r.Responses[i].Fault == "none" {
			r.Responses[i].Fault = ""
		}
	}
	if newResponses {
		if err := mock.NormalizeResponseHeaders(r); err != nil {
			return errInvalid("responses", err.Error())
		}
	}
	if err := mock.ValidateRuleProfile(*r, profile); err != nil {
		return errInvalid("", err.Error())
	}
	return nil
}

func (s *Server) registerMocks() {
	const tag = "Mocks"
	read, write := perm(api.RoleViewer, "mocks:read"), perm(api.RoleMember, "mocks:write")

	type listIn struct {
		PageIn
		ProjectID string `query:"project_id" format:"uuid"`
	}
	reg(s, http.MethodGet, "/mocks", "list-mocks", tag, "List mock endpoints", read,
		func(ctx context.Context, in *listIn) (*Out[api.Page[api.Mock]], error) {
			pg, err := s.store.ListMocks(ctx, mustPrincipal(ctx).WorkspaceID, in.ProjectID, in.params())
			if err != nil {
				return nil, s.mapStoreErr(err, "mocks")
			}
			for i := range pg.Items {
				s.finishMock(&pg.Items[i])
			}
			return out(pg), nil
		})

	type createIn struct {
		DryRun
		Body api.MockInput
	}
	regMutation(s, http.MethodPost, "/mocks", "create-mock", tag, "Create a mock endpoint", write,
		func(ctx context.Context, in *createIn) (*Out[api.Mock], error) {
			p := mustPrincipal(ctx)
			ws, err := s.store.WorkspaceForUser(ctx, p.WorkspaceID, p.UserID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The workspace")
			}
			n, err := s.store.CountMocks(ctx, p.WorkspaceID)
			if err != nil {
				return nil, s.mapStoreErr(err, "mocks")
			}
			if n >= ws.MaxMocks {
				return nil, errLimit("The workspace has reached its limit of mock endpoints.")
			}
			if err := s.checkProject(ctx, p.WorkspaceID, in.Body.ProjectID); err != nil {
				return nil, err
			}
			m := &api.Mock{ProjectID: in.Body.ProjectID, Name: strings.TrimSpace(in.Body.Name), Description: in.Body.Description,
				RecordRequests: true, Profile: in.Body.Profile}
			if in.Body.RecordRequests != nil {
				m.RecordRequests = *in.Body.RecordRequests
			}
			if in.ValidateOnly {
				return nil, nil
			}
			m.Token = ids.Token(16)
			created, err := s.store.CreateMock(ctx, p.WorkspaceID, m)
			if errors.Is(err, store.ErrMockLimit) {
				return nil, errLimit("The workspace has reached its limit of mock endpoints.")
			}
			if err != nil {
				return nil, s.mapStoreErr(err, "mock")
			}
			if err := s.audit(ctx, "mock.create", "mock", created.ID, map[string]any{"name": created.Name}); err != nil {
				return nil, err
			}
			return out(*s.finishMock(created)), nil
		}, status(http.StatusCreated), idempotent())

	regRead(s, http.MethodGet, "/mocks/{id}", "get-mock", tag, "Get a mock endpoint", read,
		func(ctx context.Context, in *IDIn) (*Out[api.Mock], error) {
			m, err := s.store.GetMock(ctx, mustPrincipal(ctx).WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The mock")
			}
			return out(*s.finishMock(m)), nil
		})

	type patchIn struct {
		DryRun
		EditID
		Body api.MockPatch
	}
	regMutation(s, http.MethodPatch, "/mocks/{id}", "update-mock", tag, "Update a mock endpoint", write,
		func(ctx context.Context, in *patchIn) (*Out[api.Mock], error) {
			p := mustPrincipal(ctx)
			m, err := s.store.GetMock(ctx, p.WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The mock")
			}
			b := in.Body
			if b.Name != nil {
				m.Name = strings.TrimSpace(*b.Name)
			}
			if b.Description != nil {
				m.Description = *b.Description
			}
			if b.ProjectID != nil {
				if *b.ProjectID == "" {
					m.ProjectID = nil
				} else {
					if err := s.checkProject(ctx, p.WorkspaceID, b.ProjectID); err != nil {
						return nil, err
					}
					m.ProjectID = b.ProjectID
				}
			}
			if b.Enabled != nil {
				m.Enabled = *b.Enabled
			}
			if b.RecordRequests != nil {
				m.RecordRequests = *b.RecordRequests
			}
			if in.ValidateOnly {
				return nil, nil
			}
			updated, err := s.store.UpdateMock(ctx, p.WorkspaceID, m, b)
			if err != nil {
				return nil, s.mapStoreErr(err, "The mock")
			}
			s.editedConfig(ctx, "mock:"+m.ID)
			if err := s.audit(ctx, "mock.update", "mock", m.ID, nil); err != nil {
				return nil, err
			}
			return out(*s.finishMock(updated)), nil
		})

	regDelete(s, http.MethodDelete, "/mocks/{id}", "delete-mock", tag, "Delete a mock endpoint and its request history", write,
		func(ctx context.Context, in *EditID) (*struct{}, error) {
			p := mustPrincipal(ctx)
			if err := s.store.DeleteMock(ctx, p.WorkspaceID, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "The mock")
			}
			s.editedConfig(ctx, "mock:"+in.ID)
			afterEdit(ctx, func(ctx context.Context) { s.ingest.Usage.Resync(ctx, p.WorkspaceID) })
			if err := s.audit(ctx, "mock.delete", "mock", in.ID, nil); err != nil {
				return nil, err
			}
			return nil, nil
		}, status(http.StatusNoContent))

	reg(s, http.MethodGet, "/mocks/{id}/rules", "list-mock-rules", tag, "List the rules of a mock in resolution order", read,
		func(ctx context.Context, in *IDIn) (*Out[[]api.MockRule], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			if _, err := s.store.GetMock(ctx, ws, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "The mock")
			}
			list, err := s.store.ListMockRules(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "rules")
			}
			return out(mock.Ordered(list)), nil
		}, describe("Rules are returned in the order in which they are tried. The first rule that matches a request serves it: higher priority first, then more literal path segments, then no wildcard, then fewer path parameters, then a specific method, then more conditions, then the older rule."))

	type createRuleIn struct {
		IDIn
		Body api.MockRuleInput
	}
	regAtomic(s, http.MethodPost, "/mocks/{id}/rules", "create-mock-rule", tag, "Add a rule to a mock", write,
		func(ctx context.Context, in *createRuleIn) (*Out[api.MockRule], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			m, err := s.store.LockMock(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The mock")
			}
			n, err := s.store.CountMockRules(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "rules")
			}
			if n >= maxRulesPerMock {
				return nil, errLimit("A mock can have at most 500 rules.")
			}
			b := in.Body
			r := &api.MockRule{MockID: in.ID, Name: strings.TrimSpace(b.Name), Enabled: true, Priority: b.Priority, Method: b.Method,
				Path: b.Path, Responses: b.Responses, SequenceMode: b.SequenceMode, Transition: b.Transition}
			if b.Enabled != nil {
				r.Enabled = *b.Enabled
			}
			if b.Conditions != nil {
				r.Conditions = *b.Conditions
			}
			if err := validateMockRule(r, m.Profile, true); err != nil {
				return nil, err
			}
			created, err := s.store.CreateMockRule(ctx, s.store.DB(ctx), ws, r)
			if err != nil {
				return nil, s.mapStoreErr(err, "rule")
			}
			s.editedConfig(ctx, "mock:"+in.ID)
			return out(*created), nil
		}, status(http.StatusCreated), describe("Paths support literal segments, `{param}` segments and a trailing `/*`. Responses form a sequence: `cycle` repeats it, `hold_last` stays on the final response, `random` picks one. With `template: true`, `{{ expression }}` placeholders in the body, JSON values and header values are CEL expressions over method, path, params, query, headers and body, plus uuid(), now() and randomInt(a, b)."))

	regRead(s, http.MethodGet, "/mocks/{id}/rules/{rule_id}", "get-mock-rule", tag, "Get a mock rule", read, func(ctx context.Context, in *RulePath) (*Out[api.MockRule], error) {
		r, err := s.store.GetMockRule(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.RuleID)
		if err != nil {
			return nil, s.mapStoreErr(err, "The rule")
		}
		return out(*r), nil
	})
	type ruleIn struct {
		RulePath
		Match
	}
	type patchRuleIn struct {
		RulePath
		Match
		Body api.MockRulePatch
	}
	regPatch(s, http.MethodPatch, "/mocks/{id}/rules/{rule_id}", "update-mock-rule", tag, "Update a mock rule", write,
		func(ctx context.Context, in *patchRuleIn) (*Out[api.MockRule], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			m, err := s.store.GetMock(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The mock")
			}
			r, err := s.store.GetMockRule(ctx, ws, in.ID, in.RuleID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The rule")
			}
			b := in.Body
			if b.Name != nil {
				r.Name = strings.TrimSpace(*b.Name)
			}
			if b.Enabled != nil {
				r.Enabled = *b.Enabled
			}
			if b.Priority != nil {
				r.Priority = *b.Priority
			}
			if b.Method != nil {
				r.Method = *b.Method
			}
			if b.Path != nil {
				r.Path = *b.Path
			}
			if b.Conditions != nil {
				r.Conditions = *b.Conditions
			}
			if b.Responses != nil {
				r.Responses = *b.Responses
			}
			if b.SequenceMode != nil {
				r.SequenceMode = *b.SequenceMode
			}
			if b.Transition != nil && b.ClearTransition {
				return nil, errInvalid("transition", "Set or clear the transition in one edit.")
			}
			if b.Transition != nil || b.ClearTransition {
				r.Transition = b.Transition
			}
			if err := validateMockRule(r, m.Profile, b.Responses != nil); err != nil {
				return nil, err
			}
			updated, err := s.store.UpdateMockRule(ctx, ws, r, b)
			if err != nil {
				return nil, s.mapStoreErr(err, "The rule")
			}
			s.editedConfig(ctx, "mock:"+in.ID)
			return out(*updated), nil
		})

	regDelete(s, http.MethodDelete, "/mocks/{id}/rules/{rule_id}", "delete-mock-rule", tag, "Delete a mock rule", write,
		func(ctx context.Context, in *ruleIn) (*struct{}, error) {
			if err := s.store.DeleteMockRule(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.RuleID); err != nil {
				return nil, s.mapStoreErr(err, "The rule")
			}
			s.editedConfig(ctx, "mock:"+in.ID)
			return nil, nil
		}, status(http.StatusNoContent))

	type importIn struct {
		IDIn
		Body api.MockImportInput
	}
	regAtomic(s, http.MethodPost, "/mocks/{id}/import-openapi", "import-mock-openapi", tag, "Create rules from an OpenAPI document", write,
		func(ctx context.Context, in *importIn) (*Out[api.MockImportResult], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			m, err := s.store.LockMock(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The mock")
			}
			imported, warnings, err := mock.ImportOpenAPI(in.Body.Document)
			if err != nil {
				return nil, errInvalid("document", err.Error())
			}
			existing := 0
			if !in.Body.Replace {
				if existing, err = s.store.CountMockRules(ctx, ws, in.ID); err != nil {
					return nil, s.mapStoreErr(err, "rules")
				}
			}
			if existing+len(imported) > maxRulesPerMock {
				return nil, errLimit("The import would exceed the limit of 500 rules per mock.")
			}
			created := 0
			err = s.store.Tx(ctx, func(tx pgx.Tx) error {
				if in.Body.Replace {
					if err := s.store.DeleteMockRules(ctx, tx, ws, in.ID); err != nil {
						return err
					}
				}
				for i := range imported {
					r := imported[i]
					r.MockID = in.ID
					if err := validateMockRule(&r, m.Profile, true); err != nil {
						warnings = append(warnings, r.Method+" "+r.Path+" skipped: "+err.Error())
						continue
					}
					if _, err := s.store.CreateMockRule(ctx, tx, ws, &r); err != nil {
						return err
					}
					created++
				}
				return nil
			})
			if err != nil {
				return nil, s.mapStoreErr(err, "rules")
			}
			if warnings == nil {
				warnings = []string{}
			}
			s.editedConfig(ctx, "mock:"+in.ID)
			if err := s.audit(ctx, "mock.import_openapi", "mock", in.ID, map[string]any{"created": created, "replace": in.Body.Replace}); err != nil {
				return nil, err
			}
			return out(api.MockImportResult{Created: created, Warnings: warnings}), nil
		}, maxBody(4<<20), describe("Supports OpenAPI 3.0 and 3.1 as JSON or YAML. Each operation becomes one rule that answers with the documented example of its first successful response, or with a sample generated from the response schema. Only local `$ref` pointers are followed; external references are never fetched."))

	type verifyIn struct {
		IDIn
		Body api.MockVerifyInput
	}
	reg(s, http.MethodPost, "/mocks/{id}/verify", "verify-mock-requests", tag, "Verify that expected requests were received", read,
		func(ctx context.Context, in *verifyIn) (*Out[api.MockVerifyResult], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			if _, err := s.store.GetMock(ctx, ws, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "The mock")
			}
			if in.Body.Conditions != nil {
				if _, err := rules.CompileConditionsProfile(*in.Body.Conditions, rules.DynamicMockCEL); err != nil {
					return nil, errInvalid("conditions", err.Error())
				}
			}
			if !mustPrincipal(ctx).HasScope("events:read") {
				return nil, errForbidden("Inspecting recorded requests requires events:read.")
			}
			res, err := s.mocks.VerifyRequests(ctx, ws, in.ID, in.Body)
			if err != nil {
				return nil, errInvalid("", err.Error())
			}
			return out(*res), nil
		}, describe("Counts the recorded requests that match the criteria and compares the count with the expectation (exactly, at_least, at_most; default at least 1). Suitable for assertions in integration tests. The newest 5000 requests are inspected."))

	type resetIn struct {
		IDIn
		Body struct {
			DeleteRequests bool `json:"delete_requests,omitempty" doc:"Also delete the recorded request history."`
		}
	}
	regAtomic(s, http.MethodPost, "/mocks/{id}/reset", "reset-mock", tag, "Reset response sequences of a mock", write,
		func(ctx context.Context, in *resetIn) (*struct{}, error) {
			ws := mustPrincipal(ctx).WorkspaceID
			if _, err := s.store.GetMock(ctx, ws, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "The mock")
			}
			deleted, bytes, err := s.store.ResetMock(ctx, ws, in.ID, in.Body.DeleteRequests)
			if err != nil {
				return nil, s.mapStoreErr(err, "The mock")
			}
			if err := s.audit(ctx, "mock.reset", "mock", in.ID, map[string]any{"delete_requests": in.Body.DeleteRequests}); err != nil {
				return nil, err
			}
			afterEdit(ctx, func(context.Context) { s.ingest.Usage.Add(ws, -int64(deleted), -bytes) })
			return nil, nil
		}, status(http.StatusNoContent), describe("Use between test runs so that response sequences start from the first response again."))
	s.registerMockFixtures(read, write)
}
