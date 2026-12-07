package store

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
)

const mockCols = `m.id, m.project_id, m.name, m.description, m.token, m.enabled, m.record_requests, m.created_at, m.updated_at,
	(SELECT count(*) FROM mock_rules r WHERE r.mock_id = m.id)::int AS rule_count`

func (s *Store) ListMocks(ctx context.Context, ws, projectID string, p PageParams) (api.Page[api.Mock], error) {
	limit := p.limit()
	rows, err := queryAll[api.Mock](ctx, s.Pool, `SELECT `+mockCols+` FROM mocks m
		WHERE m.workspace_id = $1 AND ($2::uuid IS NULL OR m.id < $2) AND ($3::uuid IS NULL OR m.project_id = $3)
		ORDER BY m.id DESC LIMIT $4`, ws, nullable(p.Cursor), nullable(projectID), limit+1)
	if err != nil {
		return api.Page[api.Mock]{}, err
	}
	return page(rows, limit, func(m api.Mock) string { return m.ID }), nil
}

func (s *Store) GetMock(ctx context.Context, ws, id string) (*api.Mock, error) {
	return queryOne[api.Mock](ctx, s.DB(ctx), `SELECT `+mockCols+` FROM mocks m WHERE m.workspace_id = $1 AND m.id = $2`, ws, id)
}

func (s *Store) CountMocks(ctx context.Context, ws string) (int, error) {
	var n int
	err := s.DB(ctx).QueryRow(ctx, `SELECT count(*) FROM mocks WHERE workspace_id = $1`, ws).Scan(&n)
	return n, err
}

func (s *Store) CreateMock(ctx context.Context, ws string, m *api.Mock) (*api.Mock, error) {
	return queryOne[api.Mock](ctx, s.DB(ctx), `INSERT INTO mocks AS m (id, workspace_id, project_id, name, description, token, record_requests)
		VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING `+mockCols, ids.New(), ws, m.ProjectID, m.Name, m.Description, m.Token, m.RecordRequests)
}

func (s *Store) UpdateMock(ctx context.Context, ws string, m *api.Mock, b api.MockPatch) (*api.Mock, error) {
	var c changes
	c.set(b.ProjectID != nil, "project_id", m.ProjectID)
	c.set(b.Name != nil, "name", m.Name)
	c.set(b.Description != nil, "description", m.Description)
	c.set(b.Enabled != nil, "enabled", m.Enabled)
	c.set(b.RecordRequests != nil, "record_requests", m.RecordRequests)
	if err := c.update(ctx, s.DB(ctx), "mocks", ws, m.ID); err != nil {
		return nil, err
	}
	return s.GetMock(ctx, ws, m.ID)
}

func (s *Store) DeleteMock(ctx context.Context, ws, id string) error {
	return affected(s.DB(ctx).Exec(ctx, `DELETE FROM mocks WHERE workspace_id = $1 AND id = $2`, ws, id))
}

const mockRuleCols = `id, mock_id, name, enabled, priority, method, path, conditions, responses, sequence_mode, hit_count, created_at, updated_at`

func (s *Store) ListMockRules(ctx context.Context, ws, mockID string) ([]api.MockRule, error) {
	return queryAll[api.MockRule](ctx, s.Pool, `SELECT `+mockRuleCols+` FROM mock_rules WHERE workspace_id = $1 AND mock_id = $2 ORDER BY id LIMIT 2000`, ws, mockID)
}

func (s *Store) GetMockRule(ctx context.Context, ws, mockID, id string) (*api.MockRule, error) {
	return queryOne[api.MockRule](ctx, s.DB(ctx), `SELECT `+mockRuleCols+` FROM mock_rules WHERE workspace_id = $1 AND mock_id = $2 AND id = $3`, ws, mockID, id)
}

func (s *Store) CountMockRules(ctx context.Context, ws, mockID string) (int, error) {
	var n int
	err := s.DB(ctx).QueryRow(ctx, `SELECT count(*) FROM mock_rules WHERE workspace_id = $1 AND mock_id = $2`, ws, mockID).Scan(&n)
	return n, err
}

func (s *Store) CreateMockRule(ctx context.Context, db DBTX, ws string, r *api.MockRule) (*api.MockRule, error) {
	return queryOne[api.MockRule](ctx, db, `INSERT INTO mock_rules (id, workspace_id, mock_id, name, enabled, priority, method, path, conditions, responses, sequence_mode)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) RETURNING `+mockRuleCols,
		ids.New(), ws, r.MockID, r.Name, r.Enabled, r.Priority, r.Method, r.Path, r.Conditions, r.Responses, r.SequenceMode)
}

func (s *Store) UpdateMockRule(ctx context.Context, ws string, r *api.MockRule, b api.MockRulePatch) (*api.MockRule, error) {
	var c changes
	c.set(b.Name != nil, "name", r.Name)
	c.set(b.Enabled != nil, "enabled", r.Enabled)
	c.set(b.Priority != nil, "priority", r.Priority)
	c.set(b.Method != nil, "method", r.Method)
	c.set(b.Path != nil, "path", r.Path)
	c.set(b.Conditions != nil, "conditions", r.Conditions)
	c.set(b.Responses != nil, "responses", r.Responses)
	c.set(b.SequenceMode != nil, "sequence_mode", r.SequenceMode)
	if err := c.update(ctx, s.DB(ctx), "mock_rules", ws, r.ID); err != nil {
		return nil, err
	}
	return s.GetMockRule(ctx, ws, r.MockID, r.ID)
}

func (s *Store) DeleteMockRule(ctx context.Context, ws, mockID, id string) error {
	return affected(s.DB(ctx).Exec(ctx, `DELETE FROM mock_rules WHERE workspace_id = $1 AND mock_id = $2 AND id = $3`, ws, mockID, id))
}

func (s *Store) DeleteMockRules(ctx context.Context, db DBTX, ws, mockID string) error {
	_, err := db.Exec(ctx, `DELETE FROM mock_rules WHERE workspace_id = $1 AND mock_id = $2`, ws, mockID)
	return err
}

func (s *Store) ResetMock(ctx context.Context, ws, mockID string, deleteRequests bool) (deleted int, bytes int64, err error) {
	if _, err = s.Pool.Exec(ctx, `UPDATE mock_rules SET hit_count = 0 WHERE workspace_id = $1 AND mock_id = $2`, ws, mockID); err != nil {
		return 0, 0, err
	}
	if deleteRequests {
		err = s.Pool.QueryRow(ctx, `WITH del AS (DELETE FROM events WHERE workspace_id = $1 AND mock_id = $2 RETURNING body_size)
			SELECT count(*)::int, coalesce(sum(body_size), 0)::bigint FROM del`, ws, mockID).Scan(&deleted, &bytes)
	}
	return deleted, bytes, err
}

func (s *Store) NextMockHit(ctx context.Context, ws, ruleID string) (int64, error) {
	var n int64
	err := s.Pool.QueryRow(ctx, `UPDATE mock_rules SET hit_count = hit_count + 1 WHERE workspace_id = $1 AND id = $2 RETURNING hit_count - 1`, ws, ruleID).Scan(&n)
	if err == pgx.ErrNoRows {
		return 0, ErrNotFound
	}
	return n, err
}

type ServeMock struct {
	ID               string
	WorkspaceID      string
	Enabled          bool
	RecordRequests   bool
	WsMaxBodyBytes   int
	WsIngestRate     int
	WsMaxEvents      int64
	WsMaxStorage     int64
	WorkspaceExpired bool
}

func (s *Store) ServeMockByToken(ctx context.Context, token string) (*ServeMock, []api.MockRule, error) {
	m, err := queryOne[ServeMock](ctx, s.Pool, `SELECT m.id, m.workspace_id, m.enabled, m.record_requests, w.max_body_bytes AS ws_max_body_bytes,
		w.ingest_rate_per_sec AS ws_ingest_rate, w.max_events AS ws_max_events, w.max_storage_bytes AS ws_max_storage,
		(w.expires_at IS NOT NULL AND w.expires_at < now()) AS workspace_expired
		FROM mocks m JOIN workspaces w ON w.id = m.workspace_id WHERE m.token = $1`, token)
	if err != nil {
		return nil, nil, err
	}
	rules, err := queryAll[api.MockRule](ctx, s.Pool, `SELECT `+mockRuleCols+` FROM mock_rules WHERE workspace_id = $1 AND mock_id = $2 AND enabled ORDER BY id`, m.WorkspaceID, m.ID)
	return m, rules, err
}

func (s *Store) MockEvents(ctx context.Context, ws, mockID string, since any, limit int) ([]EventRow, error) {
	return s.readFullEvents(ctx, `SELECT `+eventCols+`, ev.workspace_id, ev.headers, ev.body, ev.verification, ev.schema_errors,ev.sealed_details
		FROM events ev WHERE ev.workspace_id = $1 AND ev.mock_id = $2 AND ($3::timestamptz IS NULL OR ev.received_at >= $3)
		ORDER BY ev.id DESC LIMIT $4`, ws, mockID, since, limit)
}
