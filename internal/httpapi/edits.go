package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/danielgtaylor/huma/v2"
)

type Match struct {
	IfMatch string `header:"If-Match" doc:"Optional strong ETag from the current resource. A mismatch returns 412 and the current ETag. A missing header allows the edit."`
}

func (m Match) condition() string { return m.IfMatch }

type EditID struct {
	IDIn
	Match
}

func (i IDIn) rowID() string { return i.ID }

type RulePath struct {
	IDIn
	RuleID string `path:"rule_id" format:"uuid"`
}

func (i RulePath) rowID() string    { return i.RuleID }
func (i RulePath) parentID() string { return i.ID }

type Tagged[T any] struct {
	ETag string `header:"ETag" doc:"Strong validator for this representation."`
	Body T
}
type Removed struct {
	ETag string `header:"ETag" doc:"Strong ETag of the version that was deleted."`
}

func entityTag(v any) (string, error) {
	switch rule := v.(type) {
	case api.MockRule:
		v = mockRuleVersion(rule.ID, rule.Revision)
	case *api.MockRule:
		v = mockRuleVersion(rule.ID, rule.Revision)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(raw)
	return `"` + hex.EncodeToString(h[:]) + `"`, nil
}
func mockRuleVersion(id string, revision int64) any {
	return struct {
		ID       string
		Revision int64
	}{id, revision}
}

func matchesTag(condition, current string) bool {
	if condition == "" {
		return true
	}
	condition = strings.TrimSpace(condition)
	if condition == "*" {
		return true
	}
	matched := false
	for condition != "" {
		if condition[0] == ',' {
			condition = strings.TrimSpace(condition[1:])
			continue
		}
		weak := strings.HasPrefix(condition, "W/")
		if weak {
			condition = condition[2:]
		}
		if len(condition) == 0 || condition[0] != '"' {
			return false
		}
		i := strings.IndexByte(condition[1:], '"')
		if i < 0 {
			return false
		}
		tag := condition[:i+2]
		for _, b := range []byte(tag[1 : len(tag)-1]) {
			if b < 0x21 || b == 0x7f {
				return false
			}
		}
		matched = matched || (!weak && tag == current)
		condition = strings.TrimSpace(condition[i+2:])
		if condition != "" && condition[0] != ',' {
			return false
		}
	}
	return matched
}

func regRead[I, T any](s *Server, method, path, id, tag, summary string, p auth.Permission, h func(context.Context, *I) (*Out[T], error), opts ...opOption) {
	reg(s, method, path, id, tag, summary, p, func(ctx context.Context, in *I) (*Tagged[T], error) {
		out, err := h(ctx, in)
		if err != nil {
			return nil, err
		}
		et, err := entityTag(out.Body)
		if err != nil {
			return nil, s.mapStoreErr(err, "resource")
		}
		return &Tagged[T]{et, out.Body}, nil
	}, opts...)
}

var editTables = map[string]string{"/alert-rules/{id}": "alert_rules", "/workspace": "workspaces", "/projects/{id}": "projects", "/endpoints/{id}": "endpoints", "/destinations/{id}": "destinations", "/routes/{id}": "routes", "/mocks/{id}": "mocks", "/mocks/{id}/rules/{rule_id}": "mock_rules", "/test-cases/{id}": "test_cases"}

func (s *Server) editView(ctx context.Context, table, ws, id, parent string) (any, error) {
	switch table {
	case "workspaces":
		return s.store.WorkspaceForUser(ctx, ws, mustPrincipal(ctx).UserID)
	case "alert_rules":
		return s.store.AlertRule(ctx, ws, id)
	case "projects":
		return s.store.GetProject(ctx, ws, id)
	case "destinations":
		return s.store.GetDestination(ctx, ws, id, s.requireVerified())
	case "routes":
		row, err := s.store.GetRoute(ctx, ws, id)
		if err == nil {
			classifyRoute(row)
		}
		return row, err
	case "mock_rules":
		return s.store.GetMockRule(ctx, ws, parent, id)
	case "endpoints":
		e, err := s.store.GetEndpoint(ctx, ws, id)
		if err != nil {
			return nil, err
		}
		return s.finishEndpoint(e), nil
	case "mocks":
		m, err := s.store.GetMock(ctx, ws, id)
		if err != nil {
			return nil, err
		}
		return s.finishMock(m), nil
	case "test_cases":
		t, err := s.store.GetTestCase(ctx, ws, id)
		if err != nil {
			return nil, err
		}
		if _, err := s.lastTestRun(ctx, ws, t, false); err != nil {
			return nil, err
		}
		s.displayTestCase(ctx, ws, t)
		return t, nil
	}
	return nil, errors.New("unknown editable resource")
}

type effectKey struct{}

func afterEdit(ctx context.Context, f func(context.Context)) {
	if list, ok := ctx.Value(effectKey{}).(*[]func(context.Context)); ok {
		*list = append(*list, f)
		return
	}
	f(ctx)
}
func (s *Server) runEdit(ctx context.Context, path string, in any, apply func(context.Context) error) (string, error) {
	ws := mustPrincipal(ctx).WorkspaceID
	id := ws
	var parent, current string
	if r, ok := in.(interface{ rowID() string }); ok {
		id = r.rowID()
	}
	if r, ok := in.(interface{ parentID() string }); ok {
		parent = r.parentID()
	}
	condition := in.(interface{ condition() string }).condition()
	table := editTables[path]
	var effects []func(context.Context)
	check := func(locked context.Context) error {
		view, err := s.editView(locked, table, ws, id, parent)
		if err != nil {
			return err
		}
		current, err = entityTag(view)
		if err != nil {
			return err
		}
		if !matchesTag(condition, current) {
			return newError(http.StatusPreconditionFailed, "precondition_failed", "This resource changed. Reload it and review your changes before saving again.")
		}
		if err := s.consumeApproval(locked); err != nil {
			return err
		}
		return apply(context.WithValue(locked, effectKey{}, &effects))
	}
	var err error
	if d, ok := in.(interface{ preview() *DryRun }); ok && d.preview().ValidateOnly {
		err = check(ctx)
	} else {
		err = s.store.LockedEdit(ctx, table, ws, id, parent, check)
	}
	if err != nil {
		var e *Error
		if errors.As(err, &e) && e.Status == 412 {
			return "", huma.ErrorWithHeaders(e, http.Header{"ETag": {current}})
		}
		return "", s.mapStoreErr(err, "The resource")
	}
	for _, f := range effects {
		f(ctx)
	}
	return current, nil
}
func (s *Server) atomic(ctx context.Context, apply func(context.Context) error) error {
	var effects []func(context.Context)
	err := s.store.Atomic(ctx, func(c context.Context) error {
		if err := s.consumeApproval(c); err != nil {
			return err
		}
		return apply(context.WithValue(approvedDispatchContext(c), effectKey{}, &effects))
	})
	if err != nil {
		return s.mapStoreErr(err, "operation")
	}
	for _, effect := range effects {
		effect(ctx)
	}
	return nil
}

func regAtomic[I, O any](s *Server, method, path, id, tag, summary string, p auth.Permission, h func(context.Context, *I) (*O, error), opts ...opOption) {
	reg(s, method, path, id, tag, summary, p, func(ctx context.Context, in *I) (*O, error) {
		var result *O
		err := s.atomic(ctx, func(c context.Context) error {
			var err error
			result, err = h(c, in)
			return err
		})
		return result, err
	}, opts...)
}

func editErrors(op *huma.Operation) {
	problem := map[string]*huma.MediaType{"application/problem+json": {Schema: &huma.Schema{Ref: "#/components/schemas/Error"}}}
	op.Responses = map[string]*huma.Response{"default": {Description: "Error", Content: problem}, "412": {Description: "Precondition failed", Content: problem, Headers: map[string]*huma.Param{"ETag": {Description: "Current strong ETag", Schema: &huma.Schema{Type: "string"}}}}}
}
func regPatch[I, T any](s *Server, method, path, id, tag, summary string, p auth.Permission, h func(context.Context, *I) (*Out[T], error), opts ...opOption) {
	reg(s, method, path, id, tag, summary, p, func(ctx context.Context, in *I) (out *Tagged[T], err error) {
		_, err = s.runEdit(ctx, path, in, func(ctx context.Context) error {
			v, err := h(ctx, in)
			if err != nil {
				return err
			}
			t, err := entityTag(v.Body)
			out = &Tagged[T]{t, v.Body}
			return err
		})
		return out, err
	}, append(opts, editErrors)...)
}
func regDelete[I any](s *Server, method, path, id, tag, summary string, p auth.Permission, h func(context.Context, *I) (*struct{}, error), opts ...opOption) {
	reg(s, method, path, id, tag, summary, p, func(ctx context.Context, in *I) (*Removed, error) {
		t, err := s.runEdit(ctx, path, in, func(ctx context.Context) error { _, err := h(ctx, in); return err })
		if err != nil {
			return nil, err
		}
		return &Removed{t}, nil
	}, append(opts, editErrors)...)
}
