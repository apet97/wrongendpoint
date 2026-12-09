package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func (s *Store) CapturedTestRedaction(ctx context.Context, ws, event string) (api.Redaction, error) {
	var r api.Redaction
	err := s.DB(ctx).QueryRow(ctx, `SELECT coalesce(p.redaction,'{}') FROM events e LEFT JOIN endpoints p ON p.workspace_id=e.workspace_id AND p.id=e.endpoint_id WHERE e.workspace_id=$1 AND e.id=$2 AND sequence_capture_visible(e.workspace_id,e.id)`, ws, event).Scan(&r)
	return r, err
}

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
	return s.TestCaseSensitiveHeadersAt(ctx, ws, id, nil)
}

func (s *Store) TestCaseSensitiveHeadersAt(ctx context.Context, ws, id string, revision *string) ([]api.Header, error) {
	var ct []byte
	if err := s.DB(ctx).QueryRow(ctx, `SELECT sensitive_ciphertext FROM test_cases WHERE workspace_id = $1 AND id = $2
     AND ($3::text IS NULL OR encode(sha256(sensitive_ciphertext),'hex')=$3) AND `+testCaptureVisible, ws, id, revision).Scan(&ct); err != nil {
		return nil, err
	}
	return s.openTestCaseHeaders(ws, id, ct)
}

func (s *Store) openTestCaseHeaders(ws, id string, ct []byte) ([]api.Header, error) {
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
	type row struct {
		WS, ID     string
		Request    api.TestRequest
		Redaction  api.Redaction
		Ciphertext []byte
	}
	cursor := ""
	migrated := 0
	for {
		done := false
		changed := 0
		err := s.Tx(ctx, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT t.workspace_id, t.id, t.request, coalesce(e.redaction,'{}'),t.sensitive_ciphertext
 FROM test_cases t LEFT JOIN endpoints e ON t.target->>'type'='endpoint'
 AND e.id::text=t.target->>'id' AND e.workspace_id=t.workspace_id
 WHERE ($1::uuid IS NULL OR t.id>$1) ORDER BY t.id LIMIT 32 FOR UPDATE OF t`, nullable(cursor))
			if err != nil {
				return err
			}
			batch, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
			if err != nil {
				return err
			}
			done = len(batch) < 32
			for _, r := range batch {
				cursor = r.ID
				var added []api.Header
				for i, h := range r.Request.Headers {
					if h.Sensitive {
						continue
					}
					sensitive := isSensitive(h.Name)
					for _, n := range r.Redaction.Headers {
						if strings.EqualFold(h.Name, strings.TrimSpace(n)) {
							sensitive = true
							break
						}
					}
					if sensitive {
						added = append(added, h)
						r.Request.Headers[i] = api.Header{Name: h.Name, Value: api.SensitiveValueMask, Sensitive: true}
					}
				}
				if len(added) == 0 {
					continue
				}
				old, err := s.openTestCaseHeaders(r.WS, r.ID, r.Ciphertext)
				if err != nil {
					return err
				}
				ct, err := s.sealTestCaseHeaders(r.WS, r.ID, append(old, added...))
				if err != nil {
					return err
				}
				if _, err = tx.Exec(ctx, `UPDATE test_cases SET request=$3,sensitive_ciphertext=$4 WHERE workspace_id=$1 AND id=$2`, r.WS, r.ID, r.Request, ct); err != nil {
					return err
				}
				changed++
			}
			return nil
		})
		if err != nil {
			return migrated, err
		}
		migrated += changed
		if done {
			return migrated, nil
		}
	}
}

const testCaptureVisible = `sequence_capture_visible(workspace_id,source_event_id)`

const testCaseCols = `id, project_id, name, description, target, request, signing, assertions, source_event_id, coalesce(capture_input, CASE WHEN source_event_id IS NOT NULL THEN 'unknown' ELSE '' END) AS capture_input, created_at, updated_at`

func (s *Store) ListTestCases(ctx context.Context, ws, projectID string, p PageParams) (api.Page[api.TestCase], error) {
	limit := p.limit()
	rows, err := queryAll[api.TestCase](ctx, s.Pool, `SELECT `+testCaseCols+` FROM test_cases
		WHERE workspace_id = $1 AND ($2::uuid IS NULL OR id < $2) AND ($3::uuid IS NULL OR project_id = $3) AND `+testCaptureVisible+`
		ORDER BY id DESC LIMIT $4`, ws, nullable(p.Cursor), nullable(projectID), limit+1)
	if err != nil {
		return api.Page[api.TestCase]{}, err
	}
	return page(rows, limit, func(t api.TestCase) string { return t.ID }), nil
}

func (s *Store) GetTestCase(ctx context.Context, ws, id string) (*api.TestCase, error) {
	return queryOne[api.TestCase](ctx, s.DB(ctx), `SELECT `+testCaseCols+` FROM test_cases WHERE workspace_id = $1 AND id = $2 AND `+testCaptureVisible, ws, id)
}

func (s *Store) CountTestCases(ctx context.Context, ws string) (int, error) {
	var n int
	err := s.DB(ctx).QueryRow(ctx, `SELECT count(*) FROM test_cases WHERE workspace_id = $1`, ws).Scan(&n)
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
	return queryOne[api.TestCase](ctx, s.DB(ctx), `INSERT INTO test_cases (id, workspace_id, project_id, name, description, target, request, signing, assertions, source_event_id, sensitive_ciphertext, capture_input)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12) RETURNING `+testCaseCols,
		id, ws, t.ProjectID, t.Name, t.Description, t.Target, t.Request, t.Signing, t.Assertions, t.SourceEventID, ct, nullable(t.CaptureInput))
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

const testRunCols = `id, test_case_id, test_name, status, runner, target_label, duration_ms, results, response, error, actor_label, created_at, response_protected`

func (s *Store) CaptureRunPolicy(ctx context.Context, ws string, tc *api.TestCase) (json.RawMessage, error) {
	var policy json.RawMessage
	err := s.DB(ctx).QueryRow(ctx, `SELECT test_capture_policy(c) FROM test_cases c WHERE workspace_id=$1 AND id=$2 AND updated_at=$3`, ws, tc.ID, tc.UpdatedAt).Scan(&policy)
	if err == nil && len(policy) == 0 {
		err = ErrNotFound
	}
	return policy, err
}

const testRunReceiver = `(SELECT row_to_json(op) FROM (SELECT ` + synchronousOperationCols + synchronousOperationFrom + `
    WHERE d.workspace_id=test_runs.workspace_id AND d.id=test_runs.id AND d.trigger='synchronous') op) AS receiver_operation`

const testRunCaptureVisible = `NOT EXISTS (SELECT FROM test_cases c WHERE
	(c.workspace_id,c.id)=(test_runs.workspace_id,test_runs.test_case_id) AND NOT sequence_capture_visible(c.workspace_id,c.source_event_id))`

const sharedTestRun = `NOT EXISTS (SELECT 1 FROM test_cases c WHERE c.workspace_id=test_runs.workspace_id
    AND c.id=test_runs.test_case_id AND c.source_event_id IS NOT NULL AND (c.capture_input IS DISTINCT FROM 'projected'
    OR test_runs.capture_policy IS NULL OR test_runs.capture_policy IS DISTINCT FROM test_capture_policy(c)))`

func (s *Store) InsertTestRun(ctx context.Context, ws string, r *api.TestRun, policy json.RawMessage) (*api.TestRun, error) {
	return s.InsertTestRunWithFixture(ctx, ws, r, policy, false)
}

func (s *Store) InsertTestRunWithFixture(ctx context.Context, ws string, r *api.TestRun, policy json.RawMessage, fixture bool) (*api.TestRun, error) {
	if r.Results == nil {
		r.Results = []api.AssertionResult{}
	}
	id := r.ID
	if id == "" {
		id = ids.New()
	}
	return queryOne[api.TestRun](ctx, s.DB(ctx), `INSERT INTO test_runs (id, workspace_id, test_case_id, test_name, status, runner, target_label, duration_ms, results, response, error, actor_label,capture_policy,response_protected,suite_fixture)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15) RETURNING `+testRunCols,
		id, ws, r.TestCaseID, r.TestName, r.Status, r.Runner, r.TargetLabel, r.DurationMs, r.Results, r.Response, r.Error, r.ActorLabel, policy, r.ResponseProtected, fixture)
}

func (s *Store) ListTestRuns(ctx context.Context, ws, testCaseID, status string, p PageParams, includeProtected, includeFixture bool) (api.Page[api.TestRun], error) {
	limit := p.limit()
	rows, err := queryAll[api.TestRun](ctx, s.Pool, `SELECT `+testRunCols+`, `+testRunReceiver+` FROM visible_test_runs test_runs
		WHERE workspace_id = $1 AND ($2::uuid IS NULL OR id < $2) AND ($3::uuid IS NULL OR test_case_id = $3) AND ($4 = '' OR status = $4)
		  AND ($6 OR `+sharedTestRun+`) AND ($7 OR NOT suite_fixture) AND `+testRunCaptureVisible+`
		ORDER BY id DESC LIMIT $5`, ws, nullable(p.Cursor), nullable(testCaseID), status, limit+1, includeProtected, includeFixture)
	if err != nil {
		return api.Page[api.TestRun]{}, err
	}
	return page(rows, limit, func(r api.TestRun) string { return r.ID }), nil
}

type TestRunRecord struct {
	api.TestRun
	Shared, SuiteFixture bool
}

func (s *Store) GetTestRun(ctx context.Context, ws, id string) (*TestRunRecord, error) {
	const result = `SELECT ` + testRunCols + `, ` + sharedTestRun + ` AS shared`
	const source = ` FROM visible_test_runs test_runs WHERE workspace_id=$1 AND id=$2 AND ` + testRunCaptureVisible
	row, err := queryOne[TestRunRecord](ctx, s.DB(ctx), result+`, suite_fixture`+source, ws, id)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42703" {
		// Read the same historical projection during the staged upgrade.
		return queryOne[TestRunRecord](ctx, s.DB(ctx), result+source, ws, id)
	}
	return row, err
}

func (s *Store) LastTestRuns(ctx context.Context, ws string, testCaseIDs []string, includeProtected, includeFixture bool) (map[string]*TestRunRecord, error) {
	rows, err := queryAll[TestRunRecord](ctx, s.DB(ctx), `SELECT DISTINCT ON (test_case_id) `+testRunCols+`, `+testRunReceiver+`, `+sharedTestRun+` AS shared, suite_fixture FROM visible_test_runs test_runs
		WHERE workspace_id = $1 AND test_case_id = ANY($2::uuid[]) AND ($3 OR `+sharedTestRun+`) AND ($4 OR NOT suite_fixture) AND `+testRunCaptureVisible+` ORDER BY test_case_id, id DESC`, ws, testCaseIDs, includeProtected, includeFixture)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*TestRunRecord, len(rows))
	for i := range rows {
		if rows[i].TestCaseID != nil {
			out[*rows[i].TestCaseID] = &rows[i]
		}
	}
	return out, nil
}

// Check the entire response in one snapshot, including missing (deleted) runs.
// Only an explicitly authorized original run may bypass the shared projection,
// and only while its source still exists.
func (s *Store) TestResultsVisible(ctx context.Context, ws string, ids, originals []string, includeFixture bool) (bool, error) {
	var visible bool
	err := s.DB(ctx).QueryRow(ctx, `SELECT count(*)=cardinality($2::uuid[]) FROM test_runs WHERE workspace_id=$1 AND ($4 OR NOT suite_fixture) AND id=ANY($2) AND `+testRunCaptureVisible+`
		AND (`+sharedTestRun+` OR (id=ANY($3::uuid[]) AND EXISTS (
			SELECT 1 FROM test_cases c JOIN events e ON e.workspace_id=c.workspace_id AND e.id=c.source_event_id
			WHERE c.workspace_id=test_runs.workspace_id AND c.id=test_runs.test_case_id AND c.capture_input IS DISTINCT FROM 'projected' AND sequence_capture_visible(e.workspace_id,e.id))))`,
		ws, ids, originals, includeFixture).Scan(&visible)
	return visible, err
}
