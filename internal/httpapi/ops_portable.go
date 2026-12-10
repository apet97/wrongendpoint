package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/apet97/wrongendpoint/internal/configuration"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

type PortableTarget struct {
	IDIn
	Kind   string `path:"kind" enum:"endpoint,destination,route,mock,mock_rule,test_case"`
	Parent string `query:"parent_id" format:"uuid" doc:"Mock ID for a mock_rule."`
}

type portablePreview struct {
	Fingerprint  string          `json:"fingerprint"`
	ReviewFields []string        `json:"review_fields"`
	Data         json.RawMessage `json:"data"`
}

type portableResource struct {
	scope  string
	fields []string
}

var portableKinds = map[string]portableResource{
	"endpoint":    {"endpoints:read", []string{"name", "description", "response_headers", "response_body", "request_schema"}},
	"destination": {"destinations:read", []string{"name", "description", "url (including encoded path and query)"}},
	"route":       {"routes:read", []string{"name", "filter", "transform templates and literals"}},
	"mock":        {"mocks:read", []string{"name", "description"}},
	"mock_rule":   {"mocks:read", []string{"name", "path", "conditions", "response headers, example bodies and templates"}},
	"test_case":   {"tests:read", []string{"name", "description", "target URL", "request path, query, headers and body", "assertion examples"}},
}

func (s *Server) portableCandidate(ctx context.Context, ws, kind, id, parent string) (*portablePreview, error) {
	var data any
	var err error
	switch kind {
	case "endpoint":
		var row *api.Endpoint
		row, err = s.store.GetEndpoint(ctx, ws, id)
		if err == nil {
			row.Token, row.URL, row.SecretCount = "", "", 0
		}
		data = row
	case "destination":
		var row *api.Destination
		row, err = s.store.GetDestination(ctx, ws, id, s.requireVerified())
		if err == nil {
			row.AuthHint, row.VerificationCode, row.VerificationMethod = "", "", ""
			row.Verified, row.VerifiedAt, row.VerificationExpiresAt = false, nil, nil
			row.Health = api.DestinationHealth{State: "unknown"}
		}
		data = row
	case "route":
		data, err = s.store.GetRoute(ctx, ws, id)
	case "mock":
		var row *api.Mock
		row, err = s.store.GetMock(ctx, ws, id)
		if err == nil {
			row.Token, row.URL, row.RuleCount = "", "", 0
		}
		data = row
	case "mock_rule":
		var row *api.MockRule
		row, err = s.store.GetMockRule(ctx, ws, parent, id)
		if err == nil {
			row.HitCount = 0
		}
		data = row
	case "test_case":
		var row *api.TestCase
		row, err = s.store.GetTestCase(ctx, ws, id)
		if err == nil {
			if row.SourceEventID != nil {
				return nil, store.ErrProtectedCapture
			}
			s.displayTestCase(ctx, ws, row)
		}
		data = row
	default:
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	if s.cfg.DataCredentials().ContainsOutputCredential(string(raw)) {
		return nil, store.ErrProtectedCapture
	}
	hash := sha256.Sum256(raw)
	return &portablePreview{Fingerprint: hex.EncodeToString(hash[:]), ReviewFields: portableKinds[kind].fields, Data: raw}, nil
}

func (s *Server) registerPortableReviews() {
	const tag = "Workspace"
	permission := perm(api.RoleAdmin, "portable:review")
	check := func(ctx context.Context, in *PortableTarget) error {
		p := mustPrincipal(ctx)
		if p.IsDemo || !p.HasScope(portableKinds[in.Kind].scope) {
			return errForbidden("Portable review requires access to the current configuration resource.")
		}
		if (in.Kind == "mock_rule") != (in.Parent != "") {
			return errInvalid("parent_id", "Supply the owning mock ID for a mock rule.")
		}
		return nil
	}
	const path = "/portable-reviews/{kind}/{id}"
	reg(s, http.MethodGet, path, "inspect-portable-resource", tag, "Inspect the exact bytes eligible for portable export", permission,
		func(ctx context.Context, in *PortableTarget) (*Out[portablePreview], error) {
			if err := check(ctx, in); err != nil {
				return nil, err
			}
			review, err := s.portableCandidate(ctx, mustPrincipal(ctx).WorkspaceID, in.Kind, in.ID, in.Parent)
			if err != nil {
				return nil, s.mapStoreErr(err, "portable resource")
			}
			if err := s.audit(ctx, "portable.inspect", in.Kind, in.ID, nil); err != nil {
				return nil, err
			}
			return out(*review), nil
		})
	type approvePortableIn struct {
		PortableTarget
		Body struct {
			Fingerprint string `json:"fingerprint" pattern:"^[a-f0-9]{64}$"`
		}
	}
	regAtomic(s, http.MethodPut, path, "approve-portable-resource", tag, "Approve this reviewed resource revision for portable export", permission,
		func(ctx context.Context, in *approvePortableIn) (*struct{}, error) {
			if err := check(ctx, &in.PortableTarget); err != nil {
				return nil, err
			}
			ws := mustPrincipal(ctx).WorkspaceID
			review, err := s.portableCandidate(ctx, ws, in.Kind, in.ID, in.Parent)
			if err != nil {
				return nil, s.mapStoreErr(err, "portable resource")
			}
			if review.Fingerprint != in.Body.Fingerprint {
				return nil, errConflict("precondition_failed", "Review the current resource before approving it.")
			}
			r := store.PortableReview{Kind: in.Kind, ResourceID: in.ID, ParentID: in.Parent, Fingerprint: review.Fingerprint}
			if err := s.store.RecordPortableReview(ctx, ws, r); err != nil {
				return nil, s.mapStoreErr(err, "portable review")
			}
			if err := s.audit(ctx, "portable.approve", in.Kind, in.ID, map[string]any{"fingerprint": review.Fingerprint}); err != nil {
				return nil, err
			}
			return nil, nil
		}, status(http.StatusNoContent))
	regAtomic(s, http.MethodDelete, path, "revoke-portable-resource", tag, "Revoke approval for a portable resource", permission,
		func(ctx context.Context, in *PortableTarget) (*struct{}, error) {
			if err := check(ctx, in); err != nil {
				return nil, err
			}
			if err := s.store.RevokePortableReview(ctx, mustPrincipal(ctx).WorkspaceID, in.Kind, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "portable review")
			}
			return nil, s.audit(ctx, "portable.revoke", in.Kind, in.ID, nil)
		}, status(http.StatusNoContent))
}

func (s *Server) exportReviewedPortable(ctx context.Context, ws string, emit func(any) bool) error {
	rows, err := s.store.ListPortableReviews(ctx, ws)
	if err != nil {
		return err
	}
	mocks := make(map[string]configuration.PortableMock)
	rules := make(map[string][]configuration.PortableMockRule)
	for _, row := range rows {
		if !mustPrincipal(ctx).HasScope(portableKinds[row.Kind].scope) {
			continue
		}
		review, err := s.portableCandidate(ctx, ws, row.Kind, row.ResourceID, row.ParentID)
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrProtectedCapture) {
			continue
		}
		if err != nil {
			return err
		}
		if review.Fingerprint != row.Fingerprint {
			continue
		}
		if !emit(map[string]any{"kind": row.Kind, "data": review.Data}) {
			return nil
		}
		switch row.Kind {
		case "mock":
			var producer api.Mock
			if err := json.Unmarshal(review.Data, &producer); err != nil {
				return err
			}
			mocks[row.ResourceID] = configuration.PortableMock{Name: producer.Name, Description: producer.Description}
		case "mock_rule":
			var producer api.MockRule
			if err := json.Unmarshal(review.Data, &producer); err != nil {
				return err
			}
			if rule, ok := configuration.ProjectMockRule(producer); ok {
				rules[row.ParentID] = append(rules[row.ParentID], rule)
			}
		}
	}
	doc := configuration.Document{Version: 1}
	for id, m := range mocks {
		count, err := s.store.CountMockRules(ctx, ws, id)
		if err != nil {
			return err
		}
		m.Rules = rules[id]
		if count == len(m.Rules) && (configuration.Document{Version: 1, Mocks: []configuration.PortableMock{m}}).Valid() {
			doc.Mocks = append(doc.Mocks, m)
		}
	}
	if len(doc.Mocks) > 0 && doc.Valid() {
		doc.Sort()
		if content, err := json.Marshal(doc); err != nil {
			return err
		} else if len(content) <= configuration.MaxDocumentBytes && s.checkPortableDocument(doc) == nil {
			emit(map[string]any{"kind": "configuration_document", "data": doc})
		}
	}
	return nil
}
