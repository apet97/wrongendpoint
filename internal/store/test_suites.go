package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/redact"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

type SuiteCasePin struct {
	Case           *api.TestCase         `json:"case,omitempty"`
	HeaderRevision string                `json:"header_revision,omitempty"`
	UpdatedAt      time.Time             `json:"updated_at"`
	Mock           *api.MockFixtureInput `json:"mock,omitempty"`
	MockRev        int64                 `json:"mock_revision,omitempty"`
}

// PinSuiteCase retains the request projection and assertion definition. Credential
// headers remain owned by the saved case and are usable only at the pinned revision.
func (s *Store) PinSuiteCase(ctx context.Context, ws, id string) (*api.TestCase, string, error) {
	q := s.DB(ctx)
	tc, err := queryOne[api.TestCase](ctx, q, `SELECT `+testCaseCols+` FROM test_cases
     WHERE workspace_id=$1 AND id=$2 FOR SHARE`, ws, id)
	if err != nil {
		return nil, "", err
	}
	rev, err := s.suiteHeaderRevision(ctx, ws, id)
	tc.Request.Query = redact.RawQuery(strings.TrimPrefix(tc.Request.Query, "?"))
	return tc, rev, err
}

func (s *Store) suiteHeaderRevision(ctx context.Context, ws, id string) (string, error) {
	var revision string
	err := s.DB(ctx).QueryRow(ctx, `SELECT coalesce(encode(sha256(sensitive_ciphertext),'hex'),'')
     FROM test_cases WHERE workspace_id=$1 AND id=$2`, ws, id).Scan(&revision)
	return revision, err
}

func (s *Store) SuiteCase(ctx context.Context, ws, id string, pin SuiteCasePin) (*api.TestCase, string, error) {
	if pin.Case == nil {
		// During upgrade the previous revision owns only its timestamp.
		// It can still use an unchanged case, under the current projection.
		tc, revision, err := s.PinSuiteCase(ctx, ws, id)
		if err == nil && !tc.UpdatedAt.Equal(pin.UpdatedAt) {
			err = ErrNotFound
		}
		return tc, revision, err
	}
	revision, err := s.suiteHeaderRevision(ctx, ws, id)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && revision != pin.HeaderRevision {
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", err
	}
	tc := *pin.Case
	tc.Request.Headers = append([]api.Header(nil), tc.Request.Headers...)
	return &tc, revision, nil
}

type SuiteVersion struct {
	SuiteID    string
	Revision   int64
	Definition api.TestSuiteDefinition
	Cases      []SuiteCasePin
}

func (r SuiteVersion) Suite() api.TestSuite {
	return api.TestSuite{ID: r.SuiteID, Revision: r.Revision, TestSuiteDefinition: r.Definition}
}

func (s *Store) SuiteVersion(ctx context.Context, ws, id string, rev int64) (*SuiteVersion, error) {
	return queryOne[SuiteVersion](ctx, s.DB(ctx), `SELECT v.suite_id,v.revision,v.definition,v.cases
		FROM test_suite_versions v JOIN test_suites h ON (h.workspace_id,h.id)=(v.workspace_id,v.suite_id)
		WHERE h.workspace_id=$1 AND h.id=$2 AND v.revision=coalesce(nullif($3,0),h.revision)`, ws, id, rev)
}

func (s *Store) Suites(ctx context.Context, ws string, p PageParams) (api.Page[api.TestSuite], error) {
	versions, err := queryAll[SuiteVersion](ctx, s.DB(ctx), `SELECT v.suite_id,v.revision,v.definition FROM test_suite_versions v
		JOIN test_suites h ON (h.workspace_id,h.id,h.revision)=(v.workspace_id,v.suite_id,v.revision)
		WHERE h.workspace_id=$1 AND ($2::uuid IS NULL OR h.id<$2) ORDER BY h.id DESC LIMIT $3`, ws, nullable(p.Cursor), p.limit()+1)
	items := make([]api.TestSuite, 0, len(versions))
	for _, v := range versions {
		items = append(items, v.Suite())
	}
	return page(items, p.limit(), func(row api.TestSuite) string { return row.ID }), err
}

func (s *Store) SaveSuite(ctx context.Context, ws, id string, rev int64, def api.TestSuiteDefinition, pins []SuiteCasePin) (*api.TestSuite, error) {
	q := s.DB(ctx)
	if err := lockWorkspaceResource(ctx, q.(pgx.Tx), ws, "test_suites"); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(pins)
	if err != nil {
		return nil, err
	}
	if len(raw) > 256<<10 {
		return nil, ErrFeatureBudget
	}
	var capacity bool
	if err := q.QueryRow(ctx, `SELECT coalesce(sum(pg_column_size(cases)),0)+$2<=33554432
      FROM test_suite_versions WHERE workspace_id=$1`, ws, len(raw)).Scan(&capacity); err != nil {
		return nil, err
	}
	if !capacity {
		return nil, ErrFeatureBudget
	}
	if id == "" {
		id = ids.New()
		tag, err := q.Exec(ctx, `INSERT INTO test_suites(workspace_id,id,revision) SELECT $1,$2,1
			WHERE (SELECT count(*) FROM test_suites WHERE workspace_id=$1)<64`, ws, id)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() != 1 {
			return nil, ErrFeatureBudget
		}
	} else {
		var current int64
		err := q.QueryRow(ctx, `SELECT revision FROM test_suites WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, ws, id).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		if current != rev || current >= 100 {
			return nil, ErrConflict
		}
		if _, err := q.Exec(ctx, `UPDATE test_suites SET revision=revision+1 WHERE workspace_id=$1 AND id=$2`, ws, id); err != nil {
			return nil, err
		}
	}
	_, err = q.Exec(ctx, `INSERT INTO test_suite_versions(workspace_id,suite_id,revision,definition,cases)
		VALUES($1,$2,$3,$4,$5)`, ws, id, rev+1, def, pins)
	if err != nil {
		return nil, err
	}
	if rev != 0 {
		// Carry only baselines whose named row and fixture-backed case still
		// identify the same saved resource. The new result must match again.
		_, err = q.Exec(ctx, `INSERT INTO test_suite_snapshots
			(workspace_id,suite_id,suite_revision,row_name,case_name,revision,sha256,document)
			SELECT b.workspace_id,b.suite_id,v.revision,b.row_name,b.case_name,1,b.sha256,b.document
			FROM test_suite_snapshots b
			JOIN test_suite_versions old ON (old.workspace_id,old.suite_id,old.revision)=(b.workspace_id,b.suite_id,b.suite_revision)
			JOIN test_suite_versions v ON (v.workspace_id,v.suite_id,v.revision)=(b.workspace_id,b.suite_id,b.suite_revision+1)
			WHERE (b.workspace_id,b.suite_id,b.suite_revision)=($1,$2,$3)
			  AND EXISTS(SELECT FROM jsonb_array_elements(v.definition->'cases') spec,
				jsonb_array_elements(old.definition->'cases') previous
				WHERE spec->>'name'=b.case_name AND previous->>'name'=b.case_name AND spec->>'snapshot'='true'
				AND (spec->>'test_case_id',spec->>'fixture_id')=(previous->>'test_case_id',previous->>'fixture_id'))
			  AND (b.row_name='default' AND v.definition->'rows' IS NULL OR EXISTS (
				SELECT FROM jsonb_array_elements(v.definition->'rows') spec WHERE spec->>'name'=b.row_name))`, ws, id, rev)
	}
	return &api.TestSuite{ID: id, Revision: rev + 1, TestSuiteDefinition: def}, err
}

const matrixCols = "id,suite_id,revision,CASE WHEN status='running' AND deadline_at<=clock_timestamp() THEN 'incomplete' ELSE status END AS status,created_at,total,cases"

var ErrMatrixReportExpired = errors.New("suite run report expired")

func (s *Store) MatrixRun(ctx context.Context, ws, id string) (*api.TestMatrixRun, error) {
	return queryOne[api.TestMatrixRun](ctx, s.DB(ctx), `SELECT `+matrixCols+` FROM test_matrix_runs
     WHERE workspace_id=$1 AND id=$2 AND NOT report_expired`, ws, id)
}

func (s *Store) BeginMatrixRun(ctx context.Context, ws, suite string, actor ExecutionActor, key string, rev int64, total int) (*api.TestMatrixRun, bool, error) {
	q := s.DB(ctx).(pgx.Tx)
	if err := s.checkExecution(ctx, q); err != nil {
		return nil, false, err
	}
	if err := liveExecutionActor(ctx, q, ws, actor, "tests:read", "tests:write"); err != nil {
		return nil, false, err
	}
	if err := lockWorkspaceResource(ctx, q, ws, "test_matrix_runs"); err != nil {
		return nil, false, err
	}
	keyHash := featureDigest(key)
	actorKey := actor.Kind + ":" + actor.ID
	var expired bool
	err := q.QueryRow(ctx, `SELECT report_expired FROM test_matrix_runs
     WHERE workspace_id=$1 AND suite_id=$2 AND actor_key=$3 AND start_hash=$4 FOR SHARE`, ws, suite, actorKey, keyHash).Scan(&expired)
	if err == nil {
		if expired {
			return nil, false, ErrMatrixReportExpired
		}
		row, err := queryOne[api.TestMatrixRun](ctx, q, `SELECT `+matrixCols+` FROM test_matrix_runs
         WHERE workspace_id=$1 AND suite_id=$2 AND actor_key=$3 AND start_hash=$4`, ws, suite, actorKey, keyHash)
		if err == nil && row.Revision != rev {
			return nil, false, ErrConflict
		}
		return row, false, err
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, err
	}
	gen, err := currentExecutionGeneration(ctx, q)
	if err != nil {
		return nil, false, err
	}
	row, err := queryOne[api.TestMatrixRun](ctx, q, `INSERT INTO test_matrix_runs
     (workspace_id,suite_id,revision,id,actor_key,start_hash,status,deadline_at,total,actor_session,generation)
     SELECT w.id,$2,$3,$4,$5,$6,'running',clock_timestamp()+interval '35 minutes',$7,$8,$9 FROM workspaces w
     WHERE w.id=$1 AND $7<=least(w.outbound_root_limit,32) AND NOT w.is_demo
       AND coalesce(w.expires_at,'infinity')>clock_timestamp()
       AND NOT EXISTS(SELECT FROM test_matrix_runs r WHERE workspace_id=w.id AND NOT r.report_expired ORDER BY created_at DESC OFFSET 8191 LIMIT 1)
       AND (SELECT count(*) FROM test_matrix_runs r WHERE workspace_id=w.id AND NOT r.report_expired AND r.created_at>now()-interval '1 minute')<8
       AND (SELECT count(*) FROM test_matrix_runs r WHERE workspace_id=w.id AND r.status='running' AND r.deadline_at>clock_timestamp())<2
     RETURNING `+matrixCols, ws, suite, rev, ids.New(), actorKey, keyHash, total, nullable(actor.Session), gen)
	if errors.Is(err, ErrNotFound) {
		err = ErrFeatureBudget
	}
	return row, err == nil, err
}

type MatrixWork struct {
	ID, WorkspaceID, SuiteID, ActorKey, Session string
	Revision                                    int64
	Deadline                                    time.Time
}

func (m MatrixWork) Actor() ExecutionActor {
	kind, id, _ := strings.Cut(m.ActorKey, ":")
	return ExecutionActor{Kind: kind, ID: id, Session: m.Session}
}

// A claimed matrix is never replayed after a worker dies. A receiver may
// already own a reserved attempt. The report expires to incomplete instead.
func (s *Store) ClaimMatrix(ctx context.Context) (*MatrixWork, error) {
	var work *MatrixWork
	err := s.Tx(ctx, func(q pgx.Tx) error {
		if err := s.checkExecution(ctx, q); err != nil {
			return err
		}
		var err error
		work, err = queryOne[MatrixWork](ctx, q, `WITH next AS (
         SELECT workspace_id,id FROM test_matrix_runs WHERE status='running' AND claimed_at IS NULL
           AND deadline_at>clock_timestamp() AND generation=(SELECT coalesce(generation,bootstrap_generation) FROM execution_cutover)
         ORDER BY created_at,id LIMIT 1 FOR UPDATE SKIP LOCKED
     ) UPDATE test_matrix_runs r SET claimed_at=clock_timestamp() FROM next
     WHERE (r.workspace_id,r.id)=(next.workspace_id,next.id)
     RETURNING r.id,r.workspace_id,r.suite_id,r.revision,r.actor_key,coalesce(r.actor_session::text,'') AS session,r.deadline_at AS deadline`)
		return err
	})
	return work, err
}

func (s *Store) MatrixAuthority(ctx context.Context, work MatrixWork) (*auth.Principal, error) {
	q := s.DB(ctx)
	if err := s.checkExecution(ctx, q); err != nil {
		return nil, err
	}
	actor := work.Actor()
	if err := liveExecutionActor(ctx, q, work.WorkspaceID, actor, "tests:read", "tests:write"); err != nil {
		return nil, err
	}
	p := &auth.Principal{Kind: auth.PrincipalKind(actor.Kind), WorkspaceID: work.WorkspaceID, SessionID: actor.Session}
	var err error
	switch p.Kind {
	case auth.UserPrincipal:
		err = q.QueryRow(ctx, `SELECT u.id,u.email,m.role FROM users u JOIN memberships m ON m.user_id=u.id
         WHERE m.workspace_id=$1 AND u.id=$2`, p.WorkspaceID, actor.ID).Scan(&p.UserID, &p.Email, &p.Role)
	case auth.TokenPrincipal:
		p.TokenID = actor.ID
		err = q.QueryRow(ctx, `SELECT u.id,u.email,m.role,t.name,t.scopes FROM api_tokens t
         JOIN users u ON u.id=t.user_id JOIN memberships m ON m.user_id=u.id AND m.workspace_id=t.workspace_id
         WHERE t.workspace_id=$1 AND t.id=$2`, p.WorkspaceID, actor.ID).Scan(&p.UserID, &p.Email, &p.Role, &p.TokenName, &p.Scopes)
	}
	var valid bool
	if err == nil {
		err = q.QueryRow(ctx, `SELECT EXISTS(SELECT FROM test_matrix_runs r JOIN workspaces w ON w.id=r.workspace_id
         WHERE (r.workspace_id,r.id)=($1,$2) AND r.status='running' AND r.claimed_at IS NOT NULL
         AND r.deadline_at>clock_timestamp() AND r.total<=w.outbound_root_limit AND coalesce(w.expires_at,'infinity')>clock_timestamp()
         AND r.generation=(SELECT coalesce(generation,bootstrap_generation) FROM execution_cutover))`, p.WorkspaceID, work.ID).Scan(&valid)
	}
	if err == nil && !valid {
		err = ErrExecutionApproval
	}
	return p, err
}

// BindMatrixReceiver commits the matrix's receiver identity in the existing
// synchronous start transaction, even if no case report can ever be saved.
func (s *Store) BindMatrixReceiver(ctx context.Context, ws, matrix, operation string) error {
	return affected(s.DB(ctx).Exec(ctx, `UPDATE test_matrix_runs SET receiver_operations=array_append(receiver_operations,$3::uuid)
    WHERE workspace_id=$1 AND id=$2 AND status='running' AND claimed_at IS NOT NULL
      AND deadline_at>clock_timestamp() AND cardinality(receiver_operations)<total`, ws, matrix, operation))
}

func (s *Store) RecordMatrixCase(ctx context.Context, ws, run string, c api.SuiteCaseResult) error {
	return affected(s.DB(ctx).Exec(ctx, `UPDATE test_matrix_runs SET cases=cases||$3::jsonb WHERE workspace_id=$1 AND id=$2
     AND status='running' AND deadline_at>clock_timestamp() AND jsonb_array_length(cases)<total`, ws, run, []api.SuiteCaseResult{c}))
}

func (s *Store) FinishMatrixRun(ctx context.Context, ws, run, status string) error {
	return affected(s.DB(ctx).Exec(ctx, `UPDATE test_matrix_runs SET
     status=CASE WHEN deadline_at<=clock_timestamp() THEN 'incomplete' ELSE $3 END,finished_at=clock_timestamp()
     WHERE workspace_id=$1 AND id=$2 AND status='running'`, ws, run, status))
}

func (s *Store) CleanTestMatrices(ctx context.Context) error {
	return s.Tx(ctx, func(q pgx.Tx) error {
		if _, err := q.Exec(ctx, `UPDATE test_matrix_runs SET status='incomplete',finished_at=deadline_at
         WHERE status='running' AND deadline_at<=clock_timestamp()`); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `DELETE FROM test_matrix_runs r
          WHERE r.status<>'running' AND r.finished_at<clock_timestamp()-interval '30 days'
            AND (r.generation IS NOT NULL OR r.status IN ('passed','failed'))
            AND NOT EXISTS (SELECT FROM deliveries d WHERE d.workspace_id=r.workspace_id
                AND d.id=ANY(r.receiver_operations)
                AND (d.completed_at IS NULL OR d.completed_at>=clock_timestamp()-interval '30 days'))`); err != nil {
			return err
		}
		// Preserve the start binding without retaining case/receiver output.
		_, err := q.Exec(ctx, `UPDATE test_matrix_runs SET report_expired=true,cases='[]',actor_session=NULL
         WHERE status='incomplete' AND NOT report_expired AND finished_at<clock_timestamp()-interval '30 days'`)
		return err
	})
}

func (s *Store) SuiteSnapshots(ctx context.Context, ws, suite string, rev int64) ([]api.SuiteSnapshot, error) {
	return queryAll[api.SuiteSnapshot](ctx, s.DB(ctx), `SELECT row_name AS row,case_name AS "case",revision,sha256,document FROM test_suite_snapshots
		WHERE workspace_id=$1 AND suite_id=$2 AND suite_revision=$3 ORDER BY row_name,case_name`, ws, suite, rev)
}

func (s *Store) SaveSuiteSnapshot(ctx context.Context, ws, suite string, rev int64, row, name, document, sha string, prior int64) (*api.SuiteSnapshot, error) {
	q := s.DB(ctx)
	if err := lockWorkspaceResource(ctx, q.(pgx.Tx), ws, "test_suite_snapshots"); err != nil {
		return nil, err
	}
	var tagErr error
	if prior == 0 {
		tagErr = affected(q.Exec(ctx, `INSERT INTO test_suite_snapshots(workspace_id,suite_id,suite_revision,row_name,case_name,revision,sha256,document)
			VALUES($1,$2,$3,$4,$5,1,$6,$7) ON CONFLICT DO NOTHING`, ws, suite, rev, row, name, sha, document))
	} else {
		tagErr = affected(q.Exec(ctx, `UPDATE test_suite_snapshots SET revision=revision+1,sha256=$6,document=$7 WHERE
			(workspace_id,suite_id,suite_revision,row_name,case_name,revision)=($1,$2,$3,$4,$5,$8)`,
			ws, suite, rev, row, name, sha, document, prior))
	}
	if errors.Is(tagErr, ErrNotFound) {
		return nil, ErrConflict
	}
	return &api.SuiteSnapshot{Row: row, Case: name, Revision: prior + 1, SHA256: sha, Document: document}, tagErr
}

func (s *Store) SuiteMockPin(ctx context.Context, ws, mockID, fixtureID string) (*SuiteCasePin, error) {
	q := s.DB(ctx).(pgx.Tx)
	if err := lockWorkspaceResource(ctx, q, ws, "test_suite_mock_revisions"); err != nil {
		return nil, err
	}
	pin, err := queryOne[SuiteCasePin](ctx, q, `SELECT m.rules_revision AS mock_rev,
     jsonb_build_object('name',e.name,'pinned_clock',e.pinned_clock,'pinned_id',e.pinned_id,'seed',e.seed) AS mock
     FROM mock_environments e JOIN mocks m ON (m.workspace_id,m.id)=(e.workspace_id,e.mock_id)
     WHERE (e.workspace_id,e.mock_id,e.id)=($1,$2,$3) AND e.token IS NOT NULL AND m.profile='strict'
       AND e.suite_expires_at IS NULL FOR SHARE OF m,e`, ws, mockID, fixtureID)
	if err != nil {
		return nil, err
	}
	var present bool
	if err := q.QueryRow(ctx, `SELECT EXISTS(SELECT FROM test_suite_mock_revisions WHERE (workspace_id,mock_id,revision)=($1,$2,$3))`, ws, mockID, pin.MockRev).Scan(&present); err != nil {
		return nil, err
	}
	if present {
		return pin, nil
	}
	rows, err := s.MockRuleSnapshot(ctx, &ServeMock{WorkspaceID: ws, ID: mockID, RulesRevision: pin.MockRev})
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	if len(rows) > MaxMockRules || len(raw) > MaxMockRulesBytes {
		return nil, ErrFeatureBudget
	}
	cmd, err := q.Exec(ctx, `INSERT INTO test_suite_mock_revisions(workspace_id,mock_id,revision,rules,rules_bytes)
     SELECT $1,$2,$3,$4,$5::bigint WHERE (SELECT coalesce(sum(rules_bytes),0) FROM test_suite_mock_revisions WHERE workspace_id=$1)+$5::bigint<=67108864
       AND (SELECT count(*) FROM test_suite_mock_revisions WHERE workspace_id=$1)<4096`,
		ws, mockID, pin.MockRev, raw, int64(len(raw)))
	if err == nil && cmd.RowsAffected() != 1 {
		err = ErrFeatureBudget
	}
	return pin, err
}

func (s *Store) CreateSuiteMock(ctx context.Context, ws, mockID, fixtureID string, pin SuiteCasePin) (*MockEnvironment, error) {
	return queryOne[MockEnvironment](ctx, s.DB(ctx), `INSERT INTO mock_environments
     (workspace_id,mock_id,id,token,name,pinned_clock,pinned_id,seed,suite_expires_at,suite_rules_revision,suite_source_id)
     SELECT m.workspace_id,m.id,$3,$4,$5,$6,$7,$8,clock_timestamp()+interval '35 minutes',p.revision,e.id
     FROM mocks m JOIN test_suite_mock_revisions p ON (p.workspace_id,p.mock_id)=(m.workspace_id,m.id)
     JOIN mock_environments e ON (e.workspace_id,e.mock_id)=(m.workspace_id,m.id)
     WHERE m.workspace_id=$1 AND m.id=$2 AND m.enabled AND m.profile='strict' AND p.revision=$9
       AND e.id=$10 AND e.token IS NOT NULL AND e.suite_expires_at IS NULL RETURNING `+mockEnvironmentCols,
		ws, mockID, ids.New(), "f_"+ids.Token(16), pin.Mock.Name, pin.Mock.PinnedClock, pin.Mock.PinnedID, pin.Mock.Seed, pin.MockRev, fixtureID)
}
