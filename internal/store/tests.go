package store

import (
	"context"

	"github.com/wrongendpoint/wrongendpoint/internal/ids"
	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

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
	return queryOne[api.TestCase](ctx, s.Pool, `SELECT `+testCaseCols+` FROM test_cases WHERE workspace_id = $1 AND id = $2`, ws, id)
}

func (s *Store) CountTestCases(ctx context.Context, ws string) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM test_cases WHERE workspace_id = $1`, ws).Scan(&n)
	return n, err
}

func (s *Store) CreateTestCase(ctx context.Context, ws string, t *api.TestCase) (*api.TestCase, error) {
	if t.Assertions == nil {
		t.Assertions = []api.Assertion{}
	}
	return queryOne[api.TestCase](ctx, s.Pool, `INSERT INTO test_cases (id, workspace_id, project_id, name, description, target, request, signing, assertions, source_event_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) RETURNING `+testCaseCols,
		ids.New(), ws, t.ProjectID, t.Name, t.Description, t.Target, t.Request, t.Signing, t.Assertions, t.SourceEventID)
}

func (s *Store) UpdateTestCase(ctx context.Context, ws string, t *api.TestCase) (*api.TestCase, error) {
	return queryOne[api.TestCase](ctx, s.Pool, `UPDATE test_cases SET name = $3, description = $4, target = $5, request = $6, signing = $7,
		assertions = $8, updated_at = now() WHERE workspace_id = $1 AND id = $2 RETURNING `+testCaseCols,
		ws, t.ID, t.Name, t.Description, t.Target, t.Request, t.Signing, t.Assertions)
}

func (s *Store) DeleteTestCase(ctx context.Context, ws, id string) error {
	return affected(s.Pool.Exec(ctx, `DELETE FROM test_cases WHERE workspace_id = $1 AND id = $2`, ws, id))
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

// LastTestRuns returns the newest run of each given test case.
func (s *Store) LastTestRuns(ctx context.Context, ws string, testCaseIDs []string) (map[string]*api.TestRun, error) {
	rows, err := queryAll[api.TestRun](ctx, s.Pool, `SELECT DISTINCT ON (test_case_id) `+testRunCols+` FROM test_runs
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
