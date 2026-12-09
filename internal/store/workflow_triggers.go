package store

import (
	"context"
	"errors"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

func (s *Store) queueWorkflowCaptures(ctx context.Context, q DBTX, e *EventRow) error {
	if e.EndpointID == nil || !e.Accepted || e.CaptureEligibility == nil {
		return nil
	}
	eligibility := *e.CaptureEligibility
	if e.InternalWorkflow {
		eligibility = "internal"
	}
	if eligibility != "signed" && eligibility != "unsigned" && eligibility != "internal" {
		return nil
	}
	exists := false
	if err := q.QueryRow(ctx, `SELECT EXISTS(SELECT FROM workflow_triggers WHERE workspace_id=$1 AND endpoint_id=$2 AND enabled
		AND ($3='signed' OR ($3='unsigned' AND allow_unsigned) OR ($3='internal' AND allow_internal)))`,
		e.WorkspaceID, e.EndpointID, eligibility).Scan(&exists); err != nil || !exists {
		return err
	}
	if err := s.checkExecution(ctx, q); err != nil {
		return err
	}
	if err := featureLock(ctx, q, e.WorkspaceID); err != nil {
		return err
	}
	if err := workflowCapacity(ctx, q, e.WorkspaceID); errors.Is(err, ErrFeatureBudget) {
		return ErrGatewayCapacity
	} else if err != nil {
		return err
	}
	initKind, initID, initOrigin, initUser, key := "", "", "", "", ""
	var generation *int64
	if eligibility == "signed" {
		key = e.Verification.MatchedSecretID
		generation = &e.Verification.MatchedSecretGeneration
	} else if eligibility == "internal" {
		initKind, initID, initOrigin, initUser = e.ActorKind, e.ActorID, e.Origin, e.ActorUserID
	}
	// Use PG UUID generation to allocate a stable run identity for each
	// consumer. The surrounding capture transaction owns the eligibility.
	_, err := q.Exec(ctx, `INSERT INTO workflow_capture_starts(workspace_id,event_id,workflow_id,revision,trigger_revision,
		endpoint_id,eligibility,signature_policy,key_id,key_generation,initiator_kind,initiator_id,initiator_origin,initiator_user_id,
		actor_kind,actor_id,actor_user_id,generation,run_id)
		SELECT t.workspace_id,$3,t.workflow_id,w.revision,t.revision,t.endpoint_id,$4,e.verification,$5,$6,$7,$8,$9,$10,
			t.actor_kind,t.actor_id,t.actor_user_id,coalesce(cut.generation,cut.bootstrap_generation),gen_random_uuid()
		FROM workflow_triggers t JOIN workflows w ON (w.workspace_id,w.id)=(t.workspace_id,t.workflow_id)
		JOIN endpoints e ON (e.workspace_id,e.id)=(t.workspace_id,t.endpoint_id) CROSS JOIN execution_cutover cut
		WHERE t.workspace_id=$1 AND t.endpoint_id=$2 AND t.enabled AND
		($4='signed' OR ($4='unsigned' AND t.allow_unsigned) OR ($4='internal' AND t.allow_internal AND $10::uuid IS NOT NULL AND
		  capture_actor_current(t.workspace_id,$7,$8,'workflows:trigger-internal')))`,
		e.WorkspaceID, e.EndpointID, e.ID, eligibility, nullable(key), generation, nullable(initKind), nullable(initID), nullable(initOrigin), nullable(initUser))
	return err
}

func workflowCaptureCurrent(ctx context.Context, q DBTX, ws, id string) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS(SELECT FROM workflow_capture_starts c
		JOIN workflow_triggers t ON (t.workspace_id,t.workflow_id,t.revision,t.endpoint_id)=(c.workspace_id,c.workflow_id,c.trigger_revision,c.endpoint_id)
		JOIN endpoints e ON (e.workspace_id,e.id)=(c.workspace_id,c.endpoint_id) CROSS JOIN execution_cutover cut
		WHERE c.generation=coalesce(cut.generation,cut.bootstrap_generation) AND c.workspace_id=$1 AND c.run_id=$2 AND t.enabled AND NOT e.paused AND e.archived_at IS NULL
		AND coalesce(e.expires_at,'infinity')>clock_timestamp() AND e.verification IS NOT DISTINCT FROM c.signature_policy
		AND (c.eligibility='unsigned' AND t.allow_unsigned OR c.eligibility='internal' AND t.allow_internal AND c.initiator_user_id IS NOT NULL
			AND capture_actor_current(c.workspace_id,c.initiator_kind,c.initiator_id,'workflows:trigger-internal')
			AND capture_actor_current(c.workspace_id,c.initiator_kind,c.initiator_id,CASE c.initiator_origin WHEN 'api' THEN 'events:write' ELSE 'tests:write' END)
			AND (c.initiator_kind='user' OR EXISTS(SELECT FROM api_tokens tok WHERE (tok.workspace_id,tok.id)=(c.workspace_id,c.initiator_id)
				AND tok.user_id=c.initiator_user_id AND NOT tok.approval_required AND tok.revoked_at IS NULL AND coalesce(tok.expires_at,'infinity')>clock_timestamp() FOR SHARE OF tok))
			OR c.eligibility='signed' AND EXISTS(
				SELECT FROM endpoint_secrets k WHERE (k.workspace_id,k.endpoint_id,k.id,k.generation)=
					(c.workspace_id,c.endpoint_id,c.key_id,c.key_generation) AND k.use_class='verification_only'
					AND coalesce(k.expires_at,'infinity')>clock_timestamp() FOR SHARE OF k))
		FOR SHARE OF c,t,e)`, ws, id).Scan(&ok)
	return ok, err
}

func (s *Store) ConsumeWorkflowCaptures(ctx context.Context) error {
	return s.Tx(ctx, func(tx pgx.Tx) error {
		if err := s.checkExecution(ctx, tx); err != nil {
			return err
		}
		type start struct {
			WorkspaceID, EventID, WorkflowID, RunID string
			ActorKind, ActorID, ActorUserID         string
			Revision                                int64
		}
		c, err := queryOne[start](ctx, tx, `SELECT workspace_id,event_id,workflow_id,run_id,revision,actor_kind,actor_id,actor_user_id FROM workflow_capture_starts
			WHERE consumed_at IS NULL ORDER BY created_at,run_id LIMIT 1 FOR UPDATE SKIP LOCKED`)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		actor := WorkflowActor{Kind: c.ActorKind, ID: c.ActorID, UserID: c.ActorUserID}
		live, err := workflowActorCurrent(ctx, tx, c.WorkspaceID, actor, true, "workflows:run", "destinations:write")
		if err != nil {
			return err
		}
		eligible, err := workflowCaptureCurrent(ctx, tx, c.WorkspaceID, c.RunID)
		if err != nil {
			return err
		}
		status := "running"
		if !live || !eligible {
			status = "cancelled"
		}
		run, err := insertWorkflowRun(ctx, tx, c.WorkspaceID, newWorkflowRun{id: c.RunID, workflow: c.WorkflowID, revision: c.Revision, source: "capture",
			event: c.EventID, actor: actor, status: status})
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if run != nil {
			if err := s.InsertAudit(ctx, tx, AuditRecord{WorkspaceID: c.WorkspaceID, ActorType: actor.Kind, ActorID: actor.ID,
				Action: "workflow.capture_start", TargetType: "workflow_run", TargetID: run.ID, Detail: map[string]any{"revision": c.Revision, "status": status}}); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE workflow_capture_starts SET consumed_at=clock_timestamp()
			WHERE workspace_id=$1 AND run_id=$2`, c.WorkspaceID, c.RunID)
		return err
	})
}

const workflowScheduleCols = "id,name,workflow_id,revision,first_at,every_seconds,next_at,misfire,enabled"

func (s *Store) WorkflowSchedules(ctx context.Context, ws string, p PageParams) (api.Page[api.WorkflowSchedule], error) {
	rows, err := queryAll[api.WorkflowSchedule](ctx, s.DB(ctx), `SELECT `+workflowScheduleCols+` FROM workflow_schedules
		WHERE workspace_id=$1 AND NOT EXISTS(SELECT FROM monitors m WHERE (m.workspace_id,m.schedule_id)=(workflow_schedules.workspace_id,workflow_schedules.id)) AND ($2::uuid IS NULL OR id<$2) ORDER BY id DESC LIMIT $3`, ws, nullable(p.Cursor), p.limit()+1)
	return page(rows, p.limit(), func(row api.WorkflowSchedule) string { return row.ID }), err
}

func (s *Store) SaveWorkflowSchedule(ctx context.Context, ws string, b api.WorkflowScheduleInput, a WorkflowActor) (*api.WorkflowSchedule, error) {
	q := s.DB(ctx)
	if err := featureLock(ctx, q, ws); err != nil {
		return nil, err
	}
	return queryOne[api.WorkflowSchedule](ctx, q, `INSERT INTO workflow_schedules(workspace_id,id,workflow_id,revision,name,
		first_at,next_at,every_seconds,misfire,actor_kind,actor_id,actor_user_id)
		SELECT $1,$2,$3,$4,$5,$6,$6,$7,$8,$9,$10,$11 WHERE (SELECT count(*) FROM workflow_schedules WHERE workspace_id=$1)<64
		RETURNING `+workflowScheduleCols, ws, ids.New(), b.WorkflowID, b.Revision, b.Name, b.FirstAt, b.Every, b.Misfire, a.Kind, a.ID, a.UserID)
}

func (s *Store) EnableWorkflowSchedule(ctx context.Context, ws, id string, enabled bool) (*api.WorkflowSchedule, error) {
	return queryOne[api.WorkflowSchedule](ctx, s.DB(ctx), `UPDATE workflow_schedules SET enabled=$3
		WHERE workspace_id=$1 AND id=$2 AND NOT EXISTS(SELECT FROM monitors m WHERE (m.workspace_id,m.schedule_id)=(workflow_schedules.workspace_id,workflow_schedules.id)) RETURNING `+workflowScheduleCols, ws, id, enabled)
}

func (s *Store) ConsumeWorkflowSchedules(ctx context.Context) error {
	return s.Tx(ctx, func(tx pgx.Tx) error {
		if err := s.checkExecution(ctx, tx); err != nil {
			return err
		}
		type schedule struct {
			api.WorkflowSchedule
			WorkspaceID, ActorKind, ActorID, ActorUserID string
			Now                                          time.Time
		}
		row, err := queryOne[schedule](ctx, tx, `SELECT `+workflowScheduleCols+`,workspace_id,actor_kind,actor_id,actor_user_id,clock_timestamp() AS now
			FROM workflow_schedules WHERE enabled AND next_at<=now() AND coalesce(defer_until,'-infinity')<=now() ORDER BY next_at,id LIMIT 1 FOR UPDATE SKIP LOCKED`)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		a := WorkflowActor{Kind: row.ActorKind, ID: row.ActorID, UserID: row.ActorUserID}
		ok, err := workflowActorCurrent(ctx, tx, row.WorkspaceID, a, false, "workflows:run", "destinations:write")
		if err != nil {
			return err
		}
		if ok {
			var monitored bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM monitors WHERE workspace_id=$1 AND schedule_id=$2)`, row.WorkspaceID, row.ID).Scan(&monitored); err != nil {
				return err
			}
			if monitored {
				ok, err = workflowActorCurrent(ctx, tx, row.WorkspaceID, a, true, "workspace:admin", "workflows:run", "destinations:write")
				if err != nil {
					return err
				}
			}
		}
		interval := time.Duration(row.Every) * time.Second
		missed := row.Now.Sub(row.NextAt) / interval
		occurrence := row.NextAt.Add(missed * interval)
		if ok && (row.Misfire == "once" || row.Now.Sub(occurrence) <= 30*time.Second) {
			if err := featureLock(ctx, tx, row.WorkspaceID); err != nil {
				return err
			}
			if err := workflowCapacity(ctx, tx, row.WorkspaceID); err != nil {
				// Defer bounded capacity pressure without starving other schedules.
				if errors.Is(err, ErrFeatureBudget) {
					_, err = tx.Exec(ctx, "UPDATE workflow_schedules SET defer_until=clock_timestamp()+interval '5 seconds' WHERE workspace_id=$1 AND id=$2", row.WorkspaceID, row.ID)
				}
				return err
			}
			run, err := insertWorkflowRun(ctx, tx, row.WorkspaceID, newWorkflowRun{id: ids.New(), workflow: row.WorkflowID, revision: row.Revision, source: "schedule",
				schedule: row.ID, occurrence: &occurrence, actor: a})
			if err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			if run != nil {
				if _, err := tx.Exec(ctx, `UPDATE workflow_runs r SET monitor_projection_id=m.id FROM monitors m
					WHERE (m.workspace_id,m.schedule_id)=(r.workspace_id,r.schedule_id) AND (r.workspace_id,r.id)=($1,$2)`, row.WorkspaceID, run.ID); err != nil {
					return err
				}
				if err := s.InsertAudit(ctx, tx, AuditRecord{WorkspaceID: row.WorkspaceID, ActorType: a.Kind, ActorID: a.ID,
					Action: "schedule.occurrence", TargetType: "workflow_run", TargetID: run.ID, Detail: map[string]any{"schedule_id": row.ID, "scheduled_for": occurrence}}); err != nil {
					return err
				}
			}
		}
		if !ok {
			if _, err := tx.Exec(ctx, `UPDATE monitors SET enabled=false WHERE workspace_id=$1 AND schedule_id=$2`, row.WorkspaceID, row.ID); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, "UPDATE workflow_schedules SET next_at=$3,enabled=$4,defer_until=NULL WHERE workspace_id=$1 AND id=$2",
			row.WorkspaceID, row.ID, occurrence.Add(interval), ok)
		return err
	})
}
