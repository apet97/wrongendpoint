package store

import (
	"context"
	"encoding/json"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func testCaseSensitiveContext(ws, id string) string { return "test_case_sensitive:" + ws + ":" + id }

func (s *Store) sealTestCaseHeaders(ws, id string, headers []api.Header) ([]byte, error) {
	if len(headers) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(headers)
	if err != nil {
		return nil, err
	}
	return s.Box.Seal(raw, testCaseSensitiveContext(ws, id))
}

func (s *Store) TestCaseSensitiveHeaders(ctx context.Context, ws, id string) ([]api.Header, error) {
	var ct []byte
	if err := s.DB(ctx).QueryRow(ctx, `SELECT sensitive_ciphertext FROM test_cases WHERE workspace_id = $1 AND id = $2`, ws, id).Scan(&ct); err != nil {
		return nil, err
	}
	if len(ct) == 0 {
		return nil, nil
	}
	raw, err := s.Box.Open(ct, testCaseSensitiveContext(ws, id))
	if err != nil {
		return nil, err
	}
	var headers []api.Header
	if err := json.Unmarshal(raw, &headers); err != nil {
		return nil, err
	}
	return headers, nil
}

func (s *Store) MigrateTestCaseSensitiveHeaders(ctx context.Context, isSensitive func(string) bool) (int, error) {
	rows, err := s.Pool.Query(ctx, `SELECT workspace_id::text, id::text, request FROM test_cases`)
	if err != nil {
		return 0, err
	}
	type row struct {
		ws, id  string
		request api.TestRequest
	}
	var todo []row
	for rows.Next() {
		var r row
		var raw []byte
		if err := rows.Scan(&r.ws, &r.id, &raw); err != nil {
			rows.Close()
			return 0, err
		}
		if err := json.Unmarshal(raw, &r.request); err != nil {
			rows.Close()
			return 0, err
		}
		for _, h := range r.request.Headers {
			if isSensitive(h.Name) && !h.Sensitive && h.Value != api.SensitiveValueMask {
				todo = append(todo, r)
				break
			}
		}
	}
	rows.Close()
	if rows.Err() != nil {
		return 0, rows.Err()
	}
	for _, r := range todo {
		var sensitive []api.Header
		for i, h := range r.request.Headers {
			if isSensitive(h.Name) && !h.Sensitive && h.Value != api.SensitiveValueMask {
				sensitive = append(sensitive, h)
				r.request.Headers[i] = api.Header{Name: h.Name, Value: api.SensitiveValueMask, Sensitive: true}
			}
		}
		ct, err := s.sealTestCaseHeaders(r.ws, r.id, sensitive)
		if err != nil {
			return 0, err
		}
		if _, err := s.Pool.Exec(ctx, `UPDATE test_cases SET request = $3, sensitive_ciphertext = $4 WHERE workspace_id = $1 AND id = $2`,
			r.ws, r.id, r.request, ct); err != nil {
			return 0, err
		}
	}
	return len(todo), nil
}

const testCaseCols = `id, project_id, name, description, target, request, signing, assertions, source_event_id, created_at, updated_at`

func (s *Store) ListTestCases(ctx context.Context, ws, projectID string, p PageParams) (api.Page[api.TestCase], error) {
	limit := p.limit()
	rows, err := queryAll[api.TestCase](ctx, s.Pool, `SELECT `+testCaseCols+` FROM test_cases
		WHERE workspace_id = $1 AND ($2::uuid IS NULL OR id < $2) AND ($3::uuid IS NULL OR project_id = $3)
		ORDER BY id DESC LIMIT $4`, ws, nullable(p.Cursor), nullable(projectID), limit+1)
	if err != nil {
		return api.Page[api.TestCase]{}, err
	}
	return page(rows, limit, func(t api.TestCase) string { return t.ID }), nil
}

func (s *Store) GetTestCase(ctx context.Context, ws, id string) (*api.TestCase, error) {
	return queryOne[api.TestCase](ctx, s.DB(ctx), `SELECT `+testCaseCols+` FROM test_cases WHERE workspace_id = $1 AND id = $2`, ws, id)
}

func (s *Store) CountTestCases(ctx context.Context, ws string) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM test_cases WHERE workspace_id = $1`, ws).Scan(&n)
	return n, err
}

func (s *Store) CreateTestCase(ctx context.Context, ws string, t *api.TestCase, sensitive []api.Header) (*api.TestCase, error) {
	if t.Assertions == nil {
		t.Assertions = []api.Assertion{}
	}
	id := ids.New()
	ct, err := s.sealTestCaseHeaders(ws, id, sensitive)
	if err != nil {
		return nil, err
	}
	return queryOne[api.TestCase](ctx, s.Pool, `INSERT INTO test_cases (id, workspace_id, project_id, name, description, target, request, signing, assertions, source_event_id, sensitive_ciphertext)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) RETURNING `+testCaseCols,
		id, ws, t.ProjectID, t.Name, t.Description, t.Target, t.Request, t.Signing, t.Assertions, t.SourceEventID, ct)
}

func (s *Store) UpdateTestCase(ctx context.Context, ws string, t *api.TestCase, sensitive []api.Header, b api.TestCasePatch) (*api.TestCase, error) {
	var c changes
	c.set(b.Name != nil, "name", t.Name)
	c.set(b.Description != nil, "description", t.Description)
	c.set(b.Target != nil, "target", t.Target)
	c.set(b.Signing != nil, "signing", t.Signing)
	c.set(b.Assertions != nil, "assertions", t.Assertions)
	if b.Request != nil || b.Target != nil {
		ct, err := s.sealTestCaseHeaders(ws, t.ID, sensitive)
		if err != nil {
			return nil, err
		}
		c.set(true, "sensitive_ciphertext", ct)
		c.set(true, "request", t.Request)
	}
	if err := c.update(ctx, s.DB(ctx), "test_cases", ws, t.ID); err != nil {
		return nil, err
	}
	return s.GetTestCase(ctx, ws, t.ID)
}

func (s *Store) DeleteTestCase(ctx context.Context, ws, id string) error {
	return affected(s.DB(ctx).Exec(ctx, `DELETE FROM test_cases WHERE workspace_id = $1 AND id = $2`, ws, id))
}

const testRunCols = `id, test_case_id, test_name, status, runner, target_label, duration_ms, results, response, error, actor_label, created_at`

func (s *Store) InsertTestRun(ctx context.Context, ws string, r *api.TestRun) (*api.TestRun, error) {
	if r.Results == nil {
		r.Results = []api.AssertionResult{}
	}
	return queryOne[api.TestRun](ctx, s.Pool, `INSERT INTO test_runs (id, workspace_id, test_case_id, test_name, status, runner, target_label, duration_ms, results, response, error, actor_label)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12) RETURNING `+testRunCols,
		ids.New(), ws, r.TestCaseID, r.TestName, r.Status, r.Runner, r.TargetLabel, r.DurationMs, r.Results, r.Response, r.Error, r.ActorLabel)
}

func (s *Store) ListTestRuns(ctx context.Context, ws, testCaseID, status string, p PageParams) (api.Page[api.TestRun], error) {
	limit := p.limit()
	rows, err := queryAll[api.TestRun](ctx, s.Pool, `SELECT `+testRunCols+` FROM test_runs
		WHERE workspace_id = $1 AND ($2::uuid IS NULL OR id < $2) AND ($3::uuid IS NULL OR test_case_id = $3) AND ($4 = '' OR status = $4)
		ORDER BY id DESC LIMIT $5`, ws, nullable(p.Cursor), nullable(testCaseID), status, limit+1)
	if err != nil {
		return api.Page[api.TestRun]{}, err
	}
	return page(rows, limit, func(r api.TestRun) string { return r.ID }), nil
}

func (s *Store) GetTestRun(ctx context.Context, ws, id string) (*api.TestRun, error) {
	return queryOne[api.TestRun](ctx, s.Pool, `SELECT `+testRunCols+` FROM test_runs WHERE workspace_id = $1 AND id = $2`, ws, id)
}

func (s *Store) LastTestRuns(ctx context.Context, ws string, testCaseIDs []string) (map[string]*api.TestRun, error) {
	rows, err := queryAll[api.TestRun](ctx, s.DB(ctx), `SELECT DISTINCT ON (test_case_id) `+testRunCols+` FROM test_runs
		WHERE workspace_id = $1 AND test_case_id = ANY($2::uuid[]) ORDER BY test_case_id, id DESC`, ws, testCaseIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*api.TestRun, len(rows))
	for i := range rows {
		if rows[i].TestCaseID != nil {
			out[*rows[i].TestCaseID] = &rows[i]
		}
	}
	return out, nil
}
