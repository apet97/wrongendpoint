package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

type WorkflowActor struct {
	Kind, ID, UserID, Session string
}

func workflowActorCurrent(ctx context.Context, q DBTX, ws string, actor WorkflowActor, admin bool, scopes ...string) (bool, error) {
	var current bool
	err := q.QueryRow(ctx, `SELECT CASE $2::text WHEN 'user' THEN EXISTS (
		SELECT FROM memberships m JOIN users u ON u.id=m.user_id
		WHERE m.workspace_id=$1 AND u.id=$3 AND u.id=$4 AND u.disabled_at IS NULL
		  AND (m.role IN ('admin','owner') OR (NOT $5 AND m.role='member')) FOR SHARE OF m,u
	) WHEN 'token' THEN EXISTS (
		SELECT FROM api_tokens t JOIN memberships m ON (m.workspace_id,m.user_id)=(t.workspace_id,t.user_id)
		JOIN users u ON u.id=t.user_id
		WHERE t.workspace_id=$1 AND t.id=$3 AND u.id=$4 AND u.disabled_at IS NULL AND t.revoked_at IS NULL
		  AND (t.expires_at IS NULL OR t.expires_at>clock_timestamp()) AND NOT t.approval_required
		  AND (m.role IN ('admin','owner') OR (NOT $5 AND m.role='member'))
		  AND ($6::text[] <@ t.scopes OR '*'=ANY(t.scopes)) FOR SHARE OF t,m,u
	) ELSE false END`, ws, actor.Kind, actor.ID, actor.UserID, admin, scopes).Scan(&current)
	return current, err
}

func (s *Store) Workflows(ctx context.Context, ws string, p PageParams) (api.Page[api.Workflow], error) {
	rows, err := queryAll[api.Workflow](ctx, s.DB(ctx), `SELECT w.id,v.revision,v.name,v.steps
		FROM workflows w JOIN workflow_versions v ON (v.workspace_id,v.workflow_id,v.revision)=(w.workspace_id,w.id,w.revision)
		WHERE w.workspace_id=$1 AND ($2::uuid IS NULL OR w.id<$2) ORDER BY w.id DESC LIMIT $3`, ws, nullable(p.Cursor), p.limit()+1)
	return page(rows, p.limit(), func(row api.Workflow) string { return row.ID }), err
}

func (s *Store) Workflow(ctx context.Context, ws, id string, revision int64) (*api.Workflow, error) {
	return queryOne[api.Workflow](ctx, s.DB(ctx), `SELECT w.id,v.name,v.revision,v.steps FROM workflows w JOIN workflow_versions v
		ON (v.workspace_id,v.workflow_id,v.revision)=(w.workspace_id,w.id,CASE WHEN $3::bigint=0 THEN w.revision ELSE $3 END)
		WHERE w.workspace_id=$1 AND w.id=$2`, ws, id, revision)
}

func workflowDestinationRevision(ctx context.Context, q DBTX, ws, dest string) (int64, error) {
	var revision int64
	err := q.QueryRow(ctx, `SELECT dispatch_version FROM destinations WHERE workspace_id=$1 AND id=$2
		AND archived_at IS NULL AND auth_type='none' AND position('?' in url)=0
		AND verification_method NOT IN ('local_enrollment','operator_test')
		AND destination_proven(verified_at,verification_method,proof_revision,dispatch_version,operator_proof_expires_at)
		FOR SHARE`, ws, dest).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrDestinationBinding
	}
	return revision, err
}

func (s *Store) SaveWorkflow(ctx context.Context, ws, id string, prior int64, definition api.WorkflowDefinition, actor WorkflowActor) (*api.Workflow, error) {
	q := s.DB(ctx)
	if err := featureLock(ctx, q, ws); err != nil {
		return nil, err
	}
	for i, step := range definition.Steps {
		switch step.Kind {
		case "http":
			revision, err := workflowDestinationRevision(ctx, q, ws, step.DestinationID)
			if err != nil {
				return nil, err
			}
			definition.Steps[i].DestinationRev = revision
		case "connector":
			b, err := s.connectorBindingForDispatch(ctx, ws, step.Connector.BindingID)
			if err != nil {
				return nil, err
			}
			if err := workflowConnectorAuthority(ctx, q, ws, actor, b); err != nil {
				return nil, err
			}
		case "publish":
			if err := requirePublisherTopic(ctx, q, ws, *step.Publication); err != nil {
				return nil, err
			}
		case "subflow":
			if _, err := s.Workflow(ctx, ws, step.WorkflowID, step.Revision); err != nil {
				return nil, err
			}
		}
	}
	if id == "" {
		id = ids.New()
		tag, err := q.Exec(ctx, `INSERT INTO workflows(workspace_id,id,revision) SELECT $1,$2,1
			WHERE (SELECT count(*) FROM workflows WHERE workspace_id=$1)<64`, ws, id)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 0 {
			return nil, ErrFeatureBudget
		}
	} else {
		var current int64
		err := q.QueryRow(ctx, "SELECT revision FROM workflows WHERE workspace_id=$1 AND id=$2 FOR UPDATE", ws, id).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		if current != prior {
			return nil, ErrConflict
		}
		if prior >= 256 {
			return nil, ErrFeatureBudget
		}
		tag, err := q.Exec(ctx, "UPDATE workflows SET revision=revision+1 WHERE workspace_id=$1 AND id=$2 AND revision=$3", ws, id, prior)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 0 {
			return nil, ErrConflict
		}
	}
	_, err := q.Exec(ctx, `INSERT INTO workflow_versions(workspace_id,workflow_id,revision,name,steps) VALUES($1,$2,$3,$4,$5)`,
		ws, id, prior+1, definition.Name, definition.Steps)
	return &api.Workflow{ID: id, Revision: prior + 1, WorkflowDefinition: definition}, err
}

func (s *Store) WorkflowTrigger(ctx context.Context, ws, id string) (*api.WorkflowTrigger, error) {
	return queryOne[api.WorkflowTrigger](ctx, s.DB(ctx), `SELECT workflow_id,endpoint_id,revision,enabled,allow_unsigned,allow_internal
		FROM workflow_triggers WHERE workspace_id=$1 AND workflow_id=$2`, ws, id)
}

func (s *Store) SaveWorkflowTrigger(ctx context.Context, ws, id string, input api.WorkflowTriggerInput, a WorkflowActor) (*api.WorkflowTrigger, error) {
	q := s.DB(ctx)
	// Captures share the workspace lock through the eligibility commit.
	if err := affected(q.Exec(ctx, "UPDATE workspaces SET approval_revision=approval_revision+1 WHERE id=$1", ws)); err != nil {
		return nil, err
	}
	return queryOne[api.WorkflowTrigger](ctx, q, `INSERT INTO workflow_triggers(workspace_id,workflow_id,endpoint_id,revision,
		enabled,allow_unsigned,allow_internal,actor_kind,actor_id,actor_user_id)
		SELECT $1,$2,$3,1,$4,$5,$6,$7,$8,$9 FROM endpoints e WHERE (e.workspace_id,e.id)=($1,$3)
		AND (SELECT count(*) FROM workflow_triggers WHERE workspace_id=$1 AND endpoint_id=$3 AND enabled AND workflow_id<>$2)<8
		ON CONFLICT(workspace_id,workflow_id) DO UPDATE SET endpoint_id=EXCLUDED.endpoint_id,revision=workflow_triggers.revision+1,
		    enabled=EXCLUDED.enabled,allow_unsigned=EXCLUDED.allow_unsigned,allow_internal=EXCLUDED.allow_internal,
		    actor_kind=EXCLUDED.actor_kind,actor_id=EXCLUDED.actor_id,actor_user_id=EXCLUDED.actor_user_id
		RETURNING workflow_id,endpoint_id,revision,enabled,allow_unsigned,allow_internal`, ws, id, input.EndpointID, input.Enabled, input.AllowUnsigned, input.AllowInternal, a.Kind, a.ID, a.UserID)
}

const workflowRunCols = `id,workflow_id,revision,root_id,parent_id,source,source_event_id AS event_id,scheduled_for,status,created_at,completed_at`

type workflowHistoryRow struct {
	api.WorkflowRun
	Protected bool
}

const workflowHistoryCols = workflowRunCols + `,(SELECT root.protected_connector_result FROM workflow_runs root
    WHERE (root.workspace_id,root.id)=(r.workspace_id,r.root_id)) AS protected`

func (r *workflowHistoryRow) project(canRead bool) {
	if r.Protected && !canRead {
		r.Status = "evidence_unavailable"
		r.CompletedAt = nil
	}
}

func (s *Store) WorkflowRuns(ctx context.Context, ws, id string, p PageParams, canRead bool) (api.Page[api.WorkflowRun], bool, error) {
	if _, err := s.Workflow(ctx, ws, id, 0); err != nil {
		return api.Page[api.WorkflowRun]{}, false, err
	}
	rows, err := queryAll[workflowHistoryRow](ctx, s.DB(ctx), `SELECT `+workflowHistoryCols+` FROM workflow_runs r
		WHERE workspace_id=$1 AND workflow_id=$2 AND ($3::uuid IS NULL OR (created_at,id)<(
			SELECT created_at,id FROM workflow_runs WHERE workspace_id=$1 AND workflow_id=$2 AND id=$3))
		ORDER BY created_at DESC,id DESC LIMIT $4`, ws, id, nullable(p.Cursor), p.limit()+1)
	runs := make([]api.WorkflowRun, 0, len(rows))
	disclosed := false
	for _, row := range rows {
		row.project(canRead)
		runs = append(runs, row.WorkflowRun)
		disclosed = disclosed || canRead && row.Protected
	}
	return page(runs, p.limit(), func(row api.WorkflowRun) string { return row.ID }), disclosed, err
}

func (s *Store) WorkflowRun(ctx context.Context, ws, id string, reviewer WorkflowActor, canRead bool) (*api.WorkflowRunDetail, bool, error) {
	q := s.DB(ctx)
	row, err := queryOne[workflowHistoryRow](ctx, q, "SELECT "+workflowHistoryCols+" FROM workflow_runs r WHERE workspace_id=$1 AND id=$2", ws, id)
	if err != nil {
		return nil, false, err
	}
	row.project(canRead)
	if row.Protected && !canRead {
		return &api.WorkflowRunDetail{WorkflowRun: row.WorkflowRun, Steps: []api.WorkflowStepRun{}}, false, nil
	}
	approve, revoke, err := workflowApprovalAccess(ctx, q, ws, id, reviewer, false)
	if err != nil {
		return nil, false, err
	}
	steps, err := queryAll[api.WorkflowStepRun](ctx, q, `SELECT step_id,iteration,status,ready_at,delivery_id,child_id,publication_id,approval_expires_at,
		$3::boolean AND status='blocked' AS approval_available,
		$4::boolean AND coalesce(approval_expires_at>clock_timestamp(),false) AS approval_revocable
		FROM workflow_steps WHERE workspace_id=$1 AND run_id=$2 ORDER BY step_id,iteration`, ws, id, approve, revoke)
	if !row.Protected {
		// A connector reservation can commit between the header and step reads.
		// Re-evaluate the classification after collecting the steps.
		var protected bool
		if scanErr := q.QueryRow(ctx, `SELECT protected_connector_result FROM workflow_runs WHERE workspace_id=$1 AND id=$2`, ws, row.RootID).Scan(&protected); scanErr != nil {
			return nil, false, scanErr
		}
		if protected {
			row.Protected = true
			if !canRead {
				row.project(false)
				steps = []api.WorkflowStepRun{}
			}
		}
	}
	return &api.WorkflowRunDetail{WorkflowRun: row.WorkflowRun, Steps: steps}, canRead && row.Protected, err
}

type newWorkflowRun struct {
	id, workflow, source, root, parent, event, schedule string
	key, hash                                           string
	revision                                            int64
	depth                                               int
	occurrence                                          *time.Time
	actor                                               WorkflowActor
	input                                               json.RawMessage
	status                                              string
}

func workflowCapacity(ctx context.Context, q DBTX, ws string) error {
	var full bool
	err := q.QueryRow(ctx, `SELECT EXISTS(SELECT FROM workflow_runs WHERE workspace_id=$1
		ORDER BY id OFFSET 2047 LIMIT 1) OR EXISTS(SELECT FROM workflow_capture_starts WHERE workspace_id=$1
		AND consumed_at IS NULL OFFSET 255 LIMIT 1)`, ws).Scan(&full)
	if err == nil && full {
		return ErrFeatureBudget
	}
	return err
}

func insertWorkflowRun(ctx context.Context, q DBTX, ws string, n newWorkflowRun) (*api.WorkflowRun, error) {
	if n.root == "" {
		n.root = n.id
	}
	if n.status == "" {
		n.status = "running"
	}
	return queryOne[api.WorkflowRun](ctx, q, `INSERT INTO workflow_runs(workspace_id,id,workflow_id,revision,source,root_id,parent_id,source_event_id,
		schedule_id,scheduled_for,actor_kind,actor_id,actor_user_id,start_key,request_hash,input,depth,remaining,remaining_children,
		generation,status,next_tick,created_at,expires_at,completed_at)
		SELECT w.id,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,
		    CASE WHEN $17=0 THEN least(32,w.outbound_root_limit) ELSE 0 END,CASE WHEN $17=0 THEN 16 ELSE 0 END,
		    coalesce(c.generation,c.bootstrap_generation),$18,now(),now(),now()+interval '7 days',
		    CASE WHEN $18 IN ('cancelled','evidence_unavailable') THEN now() END
		FROM workspaces w CROSS JOIN execution_cutover c WHERE w.id=$1 AND coalesce(w.expires_at,'infinity')>clock_timestamp()
		RETURNING `+workflowRunCols, ws, n.id, n.workflow, n.revision, n.source, n.root, nullable(n.parent), nullable(n.event), nullable(n.schedule),
		n.occurrence, n.actor.Kind, n.actor.ID, n.actor.UserID, nullable(n.key), nullable(n.hash), n.input, n.depth, n.status)
}

func (s *Store) StartWorkflow(ctx context.Context, ws, id, key string, revision int64, input json.RawMessage, a WorkflowActor) (*api.WorkflowRun, bool, error) {
	q := s.DB(ctx)
	if err := s.checkExecution(ctx, q); err != nil {
		return nil, false, err
	}
	ok, err := workflowActorCurrent(ctx, q, ws, a, false, "workflows:run", "destinations:write")
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, ErrExecutionApproval
	}
	if err := featureLock(ctx, q, ws); err != nil {
		return nil, false, err
	}
	key = featureDigest(key)
	hash := featureDigest(string(input), formatRevision(revision))
	type bound struct {
		api.WorkflowRun
		Protected   bool
		RequestHash string
	}
	old, err := queryOne[bound](ctx, q, `SELECT `+workflowRunCols+`,request_hash,protected_connector_result AS protected FROM workflow_runs
		WHERE workspace_id=$1 AND workflow_id=$2 AND actor_kind=$3 AND actor_id=$4 AND start_key=$5 FOR SHARE`, ws, id, a.Kind, a.ID, key)
	if err == nil {
		if old.RequestHash != hash {
			return nil, false, ErrEffectKeyConflict
		}
		if old.Protected {
			allowed, err := workflowActorCurrent(ctx, q, ws, a, true, "receiver-results:reveal")
			if err != nil {
				return nil, false, err
			}
			if !allowed {
				old.Status, old.CompletedAt = "evidence_unavailable", nil
			}
		}
		return &old.WorkflowRun, false, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, false, err
	}
	if err := workflowCapacity(ctx, q, ws); err != nil {
		return nil, false, err
	}
	def, err := s.Workflow(ctx, ws, id, revision)
	if err != nil {
		return nil, false, err
	}
	run, err := insertWorkflowRun(ctx, q, ws, newWorkflowRun{id: ids.New(), workflow: id, revision: def.Revision, source: "manual", actor: a, key: key, hash: hash, input: input})
	return run, true, err
}

func lockWorkflowRoot(ctx context.Context, q DBTX, ws, id string) (*workflowRunRow, error) {
	return queryOne[workflowRunRow](ctx, q, `SELECT `+workflowPrivateCols+` FROM workflow_runs r WHERE r.workspace_id=$1
	AND r.id=(SELECT root_id FROM workflow_runs WHERE workspace_id=$1 AND id=$2) FOR UPDATE`, ws, id)
}

func (s *Store) CancelWorkflow(ctx context.Context, ws, id string) error {
	q := s.DB(ctx)
	root, err := lockWorkflowRoot(ctx, q, ws, id)
	if err != nil {
		return err
	}
	return affected(q.Exec(ctx, `UPDATE workflow_runs SET cancel_requested=true,next_tick=clock_timestamp()
		WHERE workspace_id=$1 AND root_id=$2 AND status IN ('running','waiting','held')`, ws, root.ID))
}

// Read and mutation share the same reviewer and lineage eligibility. The
// mutation holds the root lock and also locks the reviewer's live grant.
func workflowApprovalAccess(ctx context.Context, q DBTX, ws, id string, a WorkflowActor, lockReviewer bool) (approve, revoke bool, err error) {
	if a.Kind != "user" || a.ID != a.UserID || a.UserID == "" || a.Session == "" {
		return false, false, nil
	}
	lock := ""
	if lockReviewer {
		lock = " FOR SHARE OF m,u,s"
	}
	err = q.QueryRow(ctx, `SELECT target.status IN ('running','waiting'), target.status IN ('running','waiting','succeeded')
		FROM workflow_runs target
		JOIN workflow_runs root ON (root.workspace_id,root.id)=(target.workspace_id,target.root_id)
		JOIN workspaces w ON w.id=target.workspace_id
		JOIN memberships m ON (m.workspace_id,m.user_id)=(target.workspace_id,$3)
		JOIN users u ON u.id=m.user_id
		JOIN sessions s ON s.id=$4 AND s.user_id=u.id
		WHERE target.workspace_id=$1 AND target.id=$2 AND NOT target.cancel_requested
		AND root.status IN ('running','waiting') AND NOT root.cancel_requested AND root.expires_at>clock_timestamp()
		AND root.actor_user_id<>u.id AND NOT w.is_demo AND u.disabled_at IS NULL AND s.expires_at>clock_timestamp()
		AND m.role IN ('admin','owner') AND (NOT w.require_mfa OR s.mfa_verified)
		AND (root.source<>'capture' OR EXISTS(SELECT FROM workflow_capture_starts c
			WHERE (c.workspace_id,c.run_id)=(root.workspace_id,root.id)
			AND (c.eligibility<>'internal' OR c.initiator_user_id<>u.id)))`+lock, ws, id, a.UserID, a.Session).Scan(&approve, &revoke)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	return approve, revoke, err
}

func (s *Store) ApproveWorkflow(ctx context.Context, ws, id, step string, a WorkflowActor, revoke bool) error {
	q := s.DB(ctx)
	if _, err := lockWorkflowRoot(ctx, q, ws, id); err != nil {
		return err
	}
	canApprove, canRevoke, err := workflowApprovalAccess(ctx, q, ws, id, a, true)
	if err != nil {
		return err
	}
	if (revoke && !canRevoke) || (!revoke && !canApprove) {
		return ErrExecutionApproval
	}
	if revoke {
		return affected(q.Exec(ctx, `UPDATE workflow_steps SET approval_expires_at=clock_timestamp()
			WHERE workspace_id=$1 AND run_id=$2 AND step_id=$3 AND approval_expires_at>clock_timestamp()`, ws, id, step))
	}
	if err := affected(q.Exec(ctx, `UPDATE workflow_steps SET status='succeeded',approval_user_id=$4,approval_session_id=$5,
		approval_expires_at=clock_timestamp()+interval '1 hour'
		WHERE workspace_id=$1 AND run_id=$2 AND step_id=$3 AND status='blocked'`, ws, id, step, a.UserID, a.Session)); err != nil {
		return err
	}
	_, err = q.Exec(ctx, "UPDATE workflow_runs SET next_tick=clock_timestamp() WHERE workspace_id=$1 AND id=$2", ws, id)
	return err
}
