package store

import (
	"context"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

const mockCols = `m.id, m.project_id, m.name, m.description, m.token, m.enabled, m.record_requests, m.profile, m.created_at, m.updated_at,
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
	var created *api.Mock
	err := s.Atomic(ctx, func(ctx context.Context) error {
		db := s.DB(ctx)
		var limit, count int
		if err := db.QueryRow(ctx, `SELECT max_mocks FROM workspaces WHERE id=$1 FOR NO KEY UPDATE`, ws).Scan(&limit); err != nil {
			return err
		}
		if err := db.QueryRow(ctx, `SELECT count(*) FROM mocks WHERE workspace_id=$1`, ws).Scan(&count); err != nil {
			return err
		}
		if count >= limit {
			return ErrMockLimit
		}
		profile := m.Profile
		if profile == "" {
			profile = "dynamic"
		}
		var err error
		created, err = queryOne[api.Mock](ctx, db, `INSERT INTO mocks AS m (id, workspace_id, project_id, name, description, token, record_requests, profile)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING `+mockCols, ids.New(), ws, m.ProjectID, m.Name, m.Description, m.Token, m.RecordRequests, profile)
		if err != nil {
			return err
		}
		_, err = db.Exec(ctx, `INSERT INTO mock_environments(workspace_id,mock_id,id,name,pinned_clock,pinned_id,seed)
			VALUES ($1,$2,$2,'Default','2000-01-01T00:00:00Z',$3,0)`, ws, created.ID, created.ID)
		return err
	})
	return created, err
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

const mockRuleCols = `id, mock_id, revision, name, enabled, priority, method, path, conditions, responses, sequence_mode, transition, hit_count, created_at, updated_at`

func (s *Store) ListMockRules(ctx context.Context, ws, mockID string) ([]api.MockRule, error) {
	return queryAll[api.MockRule](ctx, s.DB(ctx), `SELECT `+mockRuleCols+` FROM mock_rules WHERE workspace_id = $1 AND mock_id = $2 ORDER BY id LIMIT 2000`, ws, mockID)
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
	return queryOne[api.MockRule](ctx, db, `INSERT INTO mock_rules (id, workspace_id, mock_id, name, enabled, priority, method, path, conditions, responses, sequence_mode, transition)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12) RETURNING `+mockRuleCols,
		ids.New(), ws, r.MockID, r.Name, r.Enabled, r.Priority, r.Method, r.Path, r.Conditions, r.Responses, r.SequenceMode, r.Transition)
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
	c.set(b.Transition != nil || b.ClearTransition, "transition", r.Transition)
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
	err = s.Atomic(ctx, func(ctx context.Context) error {
		var locked int
		if err := s.DB(ctx).QueryRow(ctx, `SELECT 1 FROM mocks WHERE workspace_id=$1 AND id=$2 FOR SHARE`, ws, mockID).Scan(&locked); err != nil {
			return err
		}
		if err := s.ResetMockFixture(ctx, ws, mockID, mockID); err != nil {
			return err
		}
		if !deleteRequests {
			return nil
		}
		return s.DB(ctx).QueryRow(ctx, `WITH del AS (DELETE FROM events WHERE workspace_id=$1 AND mock_id=$2 RETURNING body_size)
			SELECT count(*)::int,coalesce(sum(body_size),0)::bigint FROM del`, ws, mockID).Scan(&deleted, &bytes)
	})
	return deleted, bytes, err
}

const (
	MaxMockRulesBytes = 8 << 20
	MaxMockRules      = 500
)

// MockRuleSnapshot reads the rules and their epoch in one statement snapshot.
func (s *Store) MockRuleSnapshot(ctx context.Context, m *ServeMock) ([]api.MockRule, error) {
	if m.SuiteRules {
		var rows []api.MockRule
		err := s.DB(ctx).QueryRow(ctx, `SELECT rules FROM test_suite_mock_revisions
         WHERE (workspace_id,mock_id,revision)=($1,$2,$3)`, m.WorkspaceID, m.ID, m.RulesRevision).Scan(&rows)
		return rows, err
	}
	return queryAll[api.MockRule](ctx, s.DB(ctx), `SELECT `+mockRuleCols+` FROM mock_rules r
		WHERE workspace_id=$1 AND mock_id=$2 AND EXISTS(SELECT FROM mocks WHERE workspace_id=$1 AND id=$2
		AND rules_revision=$3 AND rules_bytes<=$4) ORDER BY id LIMIT $5`, m.WorkspaceID, m.ID, m.RulesRevision, MaxMockRulesBytes, MaxMockRules+1)
}

// MockRuleCandidate is the routing metadata needed to order legacy rules
// without loading response bodies or decoding complete rule definitions.
type MockRuleCandidate struct {
	ID, Path, Method, Scenario string
	Priority, FieldConditions  int
	Expression                 string
	Enabled                    bool
}

// VisitMockRuleCandidates streams metadata while the caller holds the mock's
// shared configuration lock. The visitor must finish before fetching rules.
func (s *Store) VisitMockRuleCandidates(ctx context.Context, m *ServeMock, visit func(MockRuleCandidate) error) error {
	rows, err := s.DB(ctx).Query(ctx, `SELECT id,path,method,coalesce(transition->>'scenario',''),priority,
		coalesce(jsonb_array_length(nullif(conditions->'headers','null')),0)
		+coalesce(jsonb_array_length(nullif(conditions->'query','null')),0)
		+coalesce(jsonb_array_length(nullif(conditions->'body','null')),0),
		coalesce(conditions->>'expression',''),enabled
		FROM mock_rules WHERE workspace_id=$1 AND mock_id=$2 LIMIT $3`, m.WorkspaceID, m.ID, MaxMockRules+1)
	if err != nil {
		return err
	}
	var r MockRuleCandidate
	_, err = pgx.ForEachRow(rows, []any{&r.ID, &r.Path, &r.Method, &r.Scenario, &r.Priority, &r.FieldConditions, &r.Expression, &r.Enabled},
		func() error { return visit(r) })
	return err
}

type ServeMock struct {
	SuiteRules       bool
	RulesRevision    int64
	RulesBytes       int64
	ID               string
	WorkspaceID      string
	EnvironmentID    string
	Profile          string
	Enabled          bool
	RecordRequests   bool
	WsMaxBodyBytes   int
	WsIngestRate     int
	WsMaxEvents      int64
	WsMaxStorage     int64
	WorkspaceExpired bool
}

func (s *Store) ServeMockByToken(ctx context.Context, token string, lock bool) (*ServeMock, error) {
	clause := ""
	if lock {
		clause = " FOR SHARE OF m"
	}
	return queryOne[ServeMock](ctx, s.DB(ctx), `WITH binding AS (
		SELECT workspace_id,id AS mock_id,id AS environment_id,true AS baseline,NULL::bigint AS suite_rules_revision,NULL::uuid AS suite_source_id FROM mocks WHERE token=$1
		UNION ALL
		SELECT workspace_id,mock_id,id,false,suite_rules_revision,suite_source_id FROM mock_environments WHERE token=$1
          AND coalesce(suite_expires_at,'infinity')>clock_timestamp()
	)
	SELECT m.id,m.workspace_id,b.environment_id,m.profile,m.enabled,coalesce(p.revision,m.rules_revision) AS rules_revision,
        coalesce(p.rules_bytes,m.rules_bytes) AS rules_bytes, (p.revision IS NOT NULL) AS suite_rules,
		(m.record_requests AND b.baseline) AS record_requests,w.max_body_bytes AS ws_max_body_bytes,
		w.ingest_rate_per_sec AS ws_ingest_rate,w.max_events AS ws_max_events,w.max_storage_bytes AS ws_max_storage,
		(w.expires_at IS NOT NULL AND w.expires_at<clock_timestamp()) AS workspace_expired
		FROM binding b JOIN mocks m ON (m.workspace_id,m.id)=(b.workspace_id,b.mock_id)
			JOIN workspaces w ON w.id=m.workspace_id
        LEFT JOIN test_suite_mock_revisions p
          ON (p.workspace_id,p.mock_id,p.revision)=(m.workspace_id,m.id,b.suite_rules_revision)
        WHERE b.suite_rules_revision IS NULL OR (p.revision IS NOT NULL AND m.profile='strict'
          AND EXISTS (SELECT FROM mock_environments e
            WHERE (e.workspace_id,e.mock_id,e.id)=(b.workspace_id,b.mock_id,b.suite_source_id)
              AND e.token IS NOT NULL AND e.suite_expires_at IS NULL FOR SHARE)) `+clause, token)
}

func (s *Store) MockEvents(ctx context.Context, ws, mockID string, since any, limit int) ([]EventRow, error) {
	return s.readFullEvents(ctx, `SELECT `+eventCols+`, ev.workspace_id, ev.headers, ev.body, ev.verification, ev.schema_errors,ev.sealed_details
		FROM events ev WHERE ev.workspace_id = $1 AND ev.mock_id = $2 AND ($3::timestamptz IS NULL OR ev.received_at >= $3)
		ORDER BY ev.id DESC LIMIT $4`, ws, mockID, since, limit)
}
