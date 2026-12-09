package store

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/schema"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

func formatRevision(revision int64) string { return strconv.FormatInt(revision, 10) }

type workflowRunRow struct {
	ProtectedConnectorResult bool
	api.WorkflowRun
	ActorKind, ActorID, ActorUserID     string
	Depth, Remaining, RemainingChildren int
	Input                               json.RawMessage
	CancelRequested                     bool
	ExpiresAt                           time.Time
	Generation                          string
}

const workflowPrivateCols = workflowRunCols + `,depth,input,actor_kind,actor_id,actor_user_id,cancel_requested,expires_at,remaining,remaining_children,generation,protected_connector_result`

func (r *workflowRunRow) actor() WorkflowActor {
	return WorkflowActor{Kind: r.ActorKind, ID: r.ActorID, UserID: r.ActorUserID}
}

func (s *Store) PollAutomation(ctx context.Context, log *slog.Logger) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			for _, poll := range []func(context.Context) error{s.FlushGateway, s.ExpirePendingAutomation, s.ConsumeWorkflowCaptures, s.ConsumeWorkflowSchedules, s.AdvanceWorkflows, s.PollMonitoring, s.ExpireSequences} {
				if err := poll(ctx); err != nil && ctx.Err() == nil {
					log.Warn("automation progression deferred", "error", err)
				}
			}
			timer.Reset(250 * time.Millisecond)
		}
	}
}

func (s *Store) AdvanceWorkflows(ctx context.Context) error {
	rows, err := queryAll[struct{ WorkspaceID, ID, RootID string }](ctx, s.DB(ctx), `SELECT workspace_id,id,root_id FROM workflow_runs
		WHERE status IN ('running','waiting') AND next_tick<=now() ORDER BY next_tick,id LIMIT 32`)
	if err != nil {
		return err
	}
	var failures []error
	for _, owner := range rows {
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := s.Tx(attempt, func(tx pgx.Tx) error {
			ctx := context.WithValue(attempt, editTxKey{}, tx)
			if err := s.checkExecution(ctx, tx); err != nil {
				return err
			}
			root, err := queryOne[workflowRunRow](ctx, tx, `SELECT `+workflowPrivateCols+` FROM workflow_runs
				WHERE workspace_id=$1 AND id=$2 FOR UPDATE SKIP LOCKED`, owner.WorkspaceID, owner.RootID)
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			run, err := queryOne[workflowRunRow](ctx, tx, `SELECT `+workflowPrivateCols+` FROM workflow_runs
				WHERE workspace_id=$1 AND id=$2 AND status IN ('running','waiting') AND next_tick<=clock_timestamp() FOR UPDATE`, owner.WorkspaceID, owner.ID)
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			return s.advanceWorkflow(ctx, tx, owner.WorkspaceID, root, run)
		})
		cancel()
		if err != nil {
			backoff, cancel := context.WithTimeout(ctx, time.Second)
			_, backoffErr := s.DB(backoff).Exec(backoff, `WITH due AS (
				SELECT workspace_id,id FROM workflow_runs WHERE workspace_id=$1 AND id=$2 AND status IN ('running','waiting')
				AND next_tick<=clock_timestamp() FOR NO KEY UPDATE SKIP LOCKED
			) UPDATE workflow_runs r SET next_tick=clock_timestamp()+interval '5 seconds' FROM due
			WHERE (r.workspace_id,r.id)=(due.workspace_id,due.id)`, owner.WorkspaceID, owner.ID)
			cancel()
			failures = append(failures, err, backoffErr)
		}
	}
	return errors.Join(failures...)
}

func (s *Store) advanceWorkflow(ctx context.Context, tx pgx.Tx, ws string, root, run *workflowRunRow) error {
	var now time.Time
	var generation string
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp(),coalesce(generation,bootstrap_generation) FROM execution_cutover`).Scan(&now, &generation); err != nil {
		return err
	}
	stop := ""
	if root.CancelRequested || run.CancelRequested || now.After(root.ExpiresAt) || generation != root.Generation {
		stop = "cancelled"
	}
	if stop == "" {
		ok, err := s.workflowRootAuthority(ctx, tx, ws, root)
		if err != nil {
			return err
		}
		if !ok {
			stop = "cancelled"
		}
	}
	v, err := queryOne[api.WorkflowDefinition](ctx, tx, `SELECT name,steps FROM workflow_versions
		WHERE (workspace_id,workflow_id,revision)=($1,$2,$3)`, ws, run.WorkflowID, run.Revision)
	if err != nil {
		return err
	}
	steps, err := queryAll[api.WorkflowStepRun](ctx, tx, `SELECT DISTINCT ON (step_id) step_id,iteration,status,ready_at,delivery_id,child_id,publication_id
		FROM workflow_steps WHERE workspace_id=$1 AND run_id=$2 ORDER BY step_id,iteration DESC`, ws, run.ID)
	if err != nil {
		return err
	}
	states := make(map[string]api.WorkflowStepRun, len(v.Steps))
	for _, step := range steps {
		states[step.StepID] = step
	}
	for _, step := range steps {
		if step.Status == "held" {
			// Cancellation or lost evidence cannot resolve an ambiguous effect.
			stop = "held"
			break
		}
		if step.Status == "evidence_unavailable" && stop != "cancelled" {
			stop = "evidence_unavailable"
		}
		if stop == "" {
			switch step.Status {
			case "failed", "destination_unavailable", "action_denied":
				stop = "failed"
			case "cancelled":
				stop = "cancelled"
			}
		}
	}

	inProgress, waiting := false, false
	next := now.Add(time.Second)
	for _, spec := range v.Steps {
		step := states[spec.ID]
		status := step.Status
		switch status {
		case "running":
			settled, err := s.settleWorkflowStep(ctx, tx, ws, root, run.ID, spec, step, stop)
			if err != nil {
				return err
			}
			if !settled {
				inProgress = true
			}
			if settled {
				return tickWorkflow(ctx, tx, ws, run.ID, "running", now)
			}
		case "succeeded", "skipped", "failed", "cancelled", "held", "evidence_unavailable", "destination_unavailable", "action_denied":
		default:
			if stop == "held" {
				continue
			}
			if stop != "" {
				if err := putWorkflowStep(ctx, tx, ws, run.ID, spec.ID, max(1, step.Iteration), "cancelled", nil, nil, nil); err != nil {
					return err
				}
				continue
			}
			if status == "blocked" {
				waiting = true
				continue
			}
			if status == "waiting" && now.Before(*step.ReadyAt) {
				inProgress = true
				next = minTime(next, *step.ReadyAt)
				continue
			}
			if !workflowDepsReady(spec.After, states) {
				continue
			}
			if run.Source != "capture" && root.Source != "capture" && spec.When != "" && !now.Before(root.CreatedAt.Add(24*time.Hour)) {
				if err := putWorkflowStep(ctx, tx, ws, run.ID, spec.ID, max(1, step.Iteration), "evidence_unavailable", nil, nil, nil); err != nil {
					return err
				}
				return tickWorkflow(ctx, tx, ws, run.ID, "running", now)
			}
			if err := s.startWorkflowStep(ctx, tx, ws, root, run, spec, step, states, now); err != nil {
				return err
			}
			return tickWorkflow(ctx, tx, ws, run.ID, "running", now)
		}
	}
	switch {
	case inProgress:
		return tickWorkflow(ctx, tx, ws, run.ID, "running", next)
	case stop != "":
		return finishWorkflow(ctx, tx, ws, run.ID, stop)
	case waiting:
		return tickWorkflow(ctx, tx, ws, run.ID, "waiting", next)
	default:
		return finishWorkflow(ctx, tx, ws, run.ID, "succeeded")
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func workflowDepsReady(deps []string, states map[string]api.WorkflowStepRun) bool {
	for _, dep := range deps {
		if step := states[dep]; step.Status != "succeeded" && step.Status != "skipped" {
			return false
		}
	}
	return true
}

func tickWorkflow(ctx context.Context, q DBTX, ws, id, status string, at time.Time) error {
	_, err := q.Exec(ctx, "UPDATE workflow_runs SET status=$3,next_tick=$4 WHERE workspace_id=$1 AND id=$2", ws, id, status, at)
	return err
}

func finishWorkflow(ctx context.Context, q DBTX, ws, id, status string) error {
	_, err := q.Exec(ctx, `UPDATE workflow_runs SET status=$3,completed_at=CASE WHEN $3<>'held' THEN clock_timestamp() END,input=CASE WHEN $3='held' THEN input END
		WHERE workspace_id=$1 AND id=$2`, ws, id, status)
	return err
}

func putWorkflowStep(ctx context.Context, q DBTX, ws, run, step string, iteration int, status string, ready *time.Time, delivery, child *string) error {
	_, err := q.Exec(ctx, `INSERT INTO workflow_steps(workspace_id,run_id,step_id,iteration,status,ready_at,delivery_id,child_id)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(workspace_id,run_id,step_id,iteration) DO UPDATE
		SET status=EXCLUDED.status,ready_at=EXCLUDED.ready_at,delivery_id=EXCLUDED.delivery_id,child_id=EXCLUDED.child_id`,
		ws, run, step, iteration, status, ready, delivery, child)
	return err
}

func (s *Store) settleWorkflowStep(ctx context.Context, q DBTX, ws string, root *workflowRunRow, run string, spec api.WorkflowStep, step api.WorkflowStepRun, stop string) (bool, error) {
	if step.PublicationID != nil {
		return settleWorkflowPublication(ctx, q, ws, run, step, stop)
	}
	var status, errorKind string
	var err error
	switch {
	case step.DeliveryID != nil:
		err = q.QueryRow(ctx, "SELECT status,coalesce(last_error_kind,'') FROM deliveries WHERE workspace_id=$1 AND id=$2", ws, *step.DeliveryID).Scan(&status, &errorKind)
		if err == nil && spec.Connector != nil && status != "pending" && status != "running" && status != "held" {
			var bindingID string
			var version int
			var protected, authorized, transmitted bool
			err = q.QueryRow(ctx, `SELECT d.connector_id,d.destination_version,b.document ? 'secret_id',d.workflow_result_authorized,
				EXISTS(SELECT FROM delivery_attempts a WHERE a.workspace_id=d.workspace_id AND a.delivery_id=d.id AND a.transmission_reserved_at IS NOT NULL)
				FROM deliveries d JOIN connector_bindings b ON (b.workspace_id,b.id)=(d.workspace_id,d.connector_id)
				WHERE (d.workspace_id,d.id)=($1,$2)`, ws, *step.DeliveryID).Scan(&bindingID, &version, &protected, &authorized, &transmitted)
			if err == nil && protected && transmitted {
				var granted bool
				granted, err = workflowActorCurrent(ctx, q, ws, root.actor(), true, "receiver-results:reveal")
				if !granted || !authorized {
					status = "evidence_unavailable"
				}
			}
			if err == nil && status == "succeeded" {
				switch {
				case !transmitted || bindingID != spec.Connector.BindingID || version != spec.Connector.Version:
					status = "evidence_unavailable"
				default:
					err = s.workflowConnectorProgressAuthority(ctx, q, ws, root.actor(), *spec.Connector)
					if errors.Is(err, ErrConnectorBinding) || errors.Is(err, ErrExecutionApproval) {
						status, err = "action_denied", nil
					}
				}
			}
		}
		if errorKind == "action_denied" && stop != "cancelled" {
			status = "action_denied"
		}
	case step.ChildID != nil:
		err = q.QueryRow(ctx, "SELECT status FROM workflow_runs WHERE workspace_id=$1 AND id=$2", ws, *step.ChildID).Scan(&status)
	default:
		status = "failed"
	}
	if errors.Is(err, pgx.ErrNoRows) {
		status = "failed"
	} else if err != nil {
		return false, err
	}
	switch status {
	case "pending":
		if stop == "" {
			return false, nil
		}
		// A worker may already hold the delivery lock while waiting for the
		// root. Skip that lock here and let the attempt settle against cancellation.
		result, err := q.Exec(ctx, `WITH pending AS (
			SELECT id FROM deliveries WHERE workspace_id=$1 AND id=$2 AND trigger='workflow' AND status='pending'
			FOR NO KEY UPDATE SKIP LOCKED
		) UPDATE deliveries d SET status='cancelled',completed_at=clock_timestamp(),updated_at=clock_timestamp(),
			last_error_kind='cancelled',body_override=NULL FROM pending p WHERE d.id=p.id`, ws, *step.DeliveryID)
		if err != nil || result.RowsAffected() == 0 {
			return false, err
		}
		status = "cancelled"
	case "running", "waiting":
		return false, nil
	case "succeeded", "held", "cancelled", "evidence_unavailable", "action_denied":
	default:
		status = "failed"
	}
	if err := putWorkflowStep(ctx, q, ws, run, spec.ID, step.Iteration, status, nil, step.DeliveryID, step.ChildID); err != nil {
		return false, err
	}
	if status == "succeeded" && step.Iteration < spec.Repeat && stop == "" {
		return true, putWorkflowStep(ctx, q, ws, run, spec.ID, step.Iteration+1, "pending", nil, nil, nil)
	}
	return true, nil
}

func (s *Store) startWorkflowStep(ctx context.Context, q DBTX, ws string, root, run *workflowRunRow, spec api.WorkflowStep, step api.WorkflowStepRun, states map[string]api.WorkflowStepRun, now time.Time) error {
	iteration := max(1, step.Iteration)
	record := func(status string, ready *time.Time, delivery, child *string) error {
		return putWorkflowStep(ctx, q, ws, run.ID, spec.ID, iteration, status, ready, delivery, child)
	}
	if step.Status == "waiting" {
		if err := record("succeeded", nil, nil, nil); err != nil {
			return err
		}
		if iteration < spec.Repeat {
			return putWorkflowStep(ctx, q, ws, run.ID, spec.ID, iteration+1, "pending", nil, nil, nil)
		}
		return nil
	}
	// A pre-upgrade conditional approval cannot satisfy downstream edges.
	if spec.Kind == "approval" && spec.When != "" {
		return record("failed", nil, nil, nil)
	}
	if iteration == 1 && spec.When != "" {
		expression, err := rules.CompileExpression(spec.When, true)
		if err != nil {
			return record("failed", nil, nil, nil)
		}
		params := map[string]string{}
		for _, dep := range spec.After {
			params[dep] = states[dep].Status
		}
		in := rules.Input{Body: root.Input, ContentType: "application/json", Params: params, EventID: root.ID, ReceivedAt: root.CreatedAt}
		if root.EventID != nil {
			in.EventID = *root.EventID
		}
		runIt, err := expression.EvalBool(ctx, in.Vars())
		switch {
		case err != nil:
			return record("failed", nil, nil, nil)
		case !runIt:
			return record("skipped", nil, nil, nil)
		}
	}
	switch spec.Kind {
	case "branch", "join":
		return record("succeeded", nil, nil, nil)
	case "approval":
		return record("blocked", nil, nil, nil)
	case "delay":
		due := now.Add(time.Duration(spec.Seconds) * time.Second)
		return record("waiting", &due, nil, nil)
	case "http":
		revision, err := workflowDestinationRevision(ctx, q, ws, spec.DestinationID)
		if errors.Is(err, ErrDestinationBinding) || (err == nil && revision != spec.DestinationRev) {
			return record("destination_unavailable", nil, nil, nil)
		}
		if err != nil {
			return err
		}
		id := ids.New()
		b, err := json.Marshal(struct {
			RunID     string `json:"run_id"`
			StepID    string `json:"step_id"`
			Iteration int    `json:"iteration"`
		}{run.ID, spec.ID, iteration})
		if err != nil {
			return err
		}
		contentType := ""
		if spec.Mapping != nil {
			mapped, err := s.workflowMapping(ctx, q, ws, root, *spec.Mapping)
			switch {
			case errors.Is(err, ErrExecutionApproval):
				return record("destination_unavailable", nil, nil, nil)
			case errors.Is(err, ErrNotFound):
				return record("evidence_unavailable", nil, nil, nil)
			case err != nil:
				return record("failed", nil, nil, nil)
			}
			b, contentType = []byte(mapped.Output), mapped.ContentType()
		}
		if err := s.insertAutomationDelivery(ctx, q, ws, id, spec.DestinationID, spec.DestinationRev, "workflow", 3, now, minTime(root.ExpiresAt, now.Add(time.Hour)), b); err != nil {
			return err
		}
		if contentType != "" {
			if _, err := q.Exec(ctx, "UPDATE deliveries SET automation_content_type=$3 WHERE workspace_id=$1 AND id=$2", ws, id, contentType); err != nil {
				return err
			}
		}
		return record("running", nil, &id, nil)
	case "connector", "publish":
		return s.startWorkflowAction(ctx, q, ws, root, run, spec, now)
	case "subflow":
		if root.RemainingChildren == 0 || run.Depth >= 4 {
			return record("failed", nil, nil, nil)
		}
		if _, err := q.Exec(ctx, `UPDATE workflow_runs SET remaining_children=remaining_children-1 WHERE workspace_id=$1 AND id=$2`, ws, root.ID); err != nil {
			return err
		}
		child, err := insertWorkflowRun(ctx, q, ws, newWorkflowRun{id: ids.New(), workflow: spec.WorkflowID, revision: spec.Revision, source: "subflow",
			root: root.ID, parent: run.ID, actor: root.actor(), depth: run.Depth + 1})
		if err != nil {
			return err
		}
		return record("running", nil, nil, &child.ID)
	default:
		return record("failed", nil, nil, nil)
	}
}

func (s *Store) workflowRootAuthority(ctx context.Context, q DBTX, ws string, root *workflowRunRow) (bool, error) {
	scopes := []string{"workflows:run", "destinations:write"}
	ok, err := workflowActorCurrent(ctx, q, ws, root.actor(), root.Source == "capture", scopes...)
	if err != nil || !ok {
		return ok, err
	}
	if root.ProtectedConnectorResult {
		ok, err = workflowActorCurrent(ctx, q, ws, root.actor(), true, "receiver-results:reveal")
		if err != nil || !ok {
			return ok, err
		}
	}
	switch root.Source {
	case "capture":
		return workflowCaptureCurrent(ctx, q, ws, root.ID)
	case "schedule":
		var enabled, monitored bool
		err := q.QueryRow(ctx, `SELECT EXISTS(SELECT FROM workflow_schedules s JOIN workflow_runs r
			ON (s.workspace_id,s.id)=(r.workspace_id,r.schedule_id)
			WHERE (r.workspace_id,r.id)=($1,$2) AND s.enabled FOR SHARE OF s),
			EXISTS(SELECT FROM monitors m JOIN workflow_runs r ON (r.workspace_id,r.schedule_id)=(m.workspace_id,m.schedule_id)
			WHERE (r.workspace_id,r.id)=($1,$2))`, ws, root.ID).Scan(&enabled, &monitored)
		if err != nil || !enabled || !monitored {
			return enabled, err
		}
		return workflowActorCurrent(ctx, q, ws, root.actor(), true, "workspace:admin", "workflows:run", "destinations:write")
	}
	return true, nil
}

func (s *Store) workflowDeliveryAuthority(ctx context.Context, q DBTX, c *ClaimedDelivery, charge bool) error {
	root, err := queryOne[workflowRunRow](ctx, q, `SELECT `+workflowPrivateCols+` FROM workflow_runs
		WHERE workspace_id=$1 AND id=(SELECT r.root_id FROM workflow_steps st JOIN workflow_runs r ON (r.workspace_id,r.id)=(st.workspace_id,st.run_id)
			WHERE st.workspace_id=$1 AND (st.delivery_id=$2 OR st.publication_id=(SELECT publication_id FROM deliveries WHERE workspace_id=$1 AND id=$2))
			  AND st.status='running' AND r.status='running' AND NOT r.cancel_requested)
		AND NOT cancel_requested AND status='running' AND expires_at>clock_timestamp() FOR UPDATE`, c.WorkspaceID, c.ID)
	if errors.Is(err, ErrNotFound) {
		return ErrExecutionApproval
	}
	if err != nil {
		return err
	}
	ok, err := s.workflowRootAuthority(ctx, q, c.WorkspaceID, root)
	if err != nil {
		return err
	}
	if !ok {
		return ErrExecutionApproval
	}
	if c.AutomationContentType != "" || c.ConnectorID != "" || c.Trigger == "publish" {
		if err := workflowMappingAuthority(ctx, q, c.WorkspaceID, root); err != nil {
			return err
		}
	}
	protectedConnector := false
	if c.ConnectorID != "" {
		b, err := s.connectorBindingForDispatch(ctx, c.WorkspaceID, c.ConnectorID)
		if err != nil {
			return err
		}
		if err := workflowConnectorAuthority(ctx, q, c.WorkspaceID, root.actor(), b); err != nil {
			return err
		}
		if err := workflowConnectorResultAuthority(ctx, q, c.WorkspaceID, root.actor(), b); err != nil {
			return err
		}
		protectedConnector = b.SecretID != ""
	}
	if c.Trigger == "publish" {
		ok, err := workflowActorCurrent(ctx, q, c.WorkspaceID, root.actor(), root.Source == "capture", "publishing:read", "publishing:send")
		if err != nil {
			return err
		}
		if !ok {
			return ErrExecutionApproval
		}
	}
	if err := requireWorkflowApprovals(ctx, q, c, root); err != nil {
		return err
	}
	if !charge {
		return nil
	}
	tag, err := q.Exec(ctx, `UPDATE workflow_runs r SET remaining=r.remaining-1,spent=r.spent+1,
        protected_connector_result=protected_connector_result OR $3 FROM workspaces w
        WHERE (r.workspace_id,r.id)=($1,$2) AND w.id=r.workspace_id AND r.remaining>0 AND r.spent<w.outbound_root_limit`, c.WorkspaceID, root.ID, protectedConnector)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrExecutionApproval
	}
	if root.EventID != nil {
		if err := chargeCaptureWorkflowRoot(ctx, q, c.WorkspaceID, *root.EventID); err != nil {
			return err
		}
	}
	return s.InsertAudit(ctx, q, AuditRecord{WorkspaceID: c.WorkspaceID, ActorType: root.ActorKind, ActorID: root.ActorID,
		Action: "workflow.dispatch", TargetType: "workflow_run", TargetID: root.ID, Detail: map[string]any{"delivery_id": c.ID, "attempt": c.Attempt, "connector_result_authorized": c.ConnectorID != ""}})
}

// A subflow enters with the launch step's prerequisites. Its completion
// depends on every step of the child that actually ran. Keep these edges
// distinct so an in-progress child does not require its own future approvals.
// The caller holds the lineage's root lock through dispatch.
func requireWorkflowApprovals(ctx context.Context, q DBTX, c *ClaimedDelivery, root *workflowRunRow) error {
	var invalid bool
	err := q.QueryRow(ctx, `WITH RECURSIVE required(run_id,step_id) AS (
		SELECT st.run_id,st.step_id FROM workflow_steps st WHERE st.workspace_id=$1 AND (st.delivery_id=$2 OR st.publication_id=(SELECT publication_id FROM deliveries WHERE workspace_id=$1 AND id=$2))
		UNION
		SELECT edge.run_id,edge.step_id FROM required d
		JOIN workflow_runs r ON (r.workspace_id,r.id)=($1,d.run_id)
		JOIN workflow_versions v ON (v.workspace_id,v.workflow_id,v.revision)=(r.workspace_id,r.workflow_id,r.revision)
		CROSS JOIN LATERAL (
			SELECT d.run_id,jsonb_array_elements_text(spec->'after') FROM jsonb_array_elements(v.steps) spec WHERE spec->>'id'=d.step_id
			UNION ALL
			SELECT parent.id,jsonb_array_elements_text(launch_spec->'after')
			FROM workflow_steps launch
			JOIN workflow_runs parent ON (parent.workspace_id,parent.id)=(launch.workspace_id,launch.run_id)
			JOIN workflow_versions pv ON (pv.workspace_id,pv.workflow_id,pv.revision)=(parent.workspace_id,parent.workflow_id,parent.revision)
			CROSS JOIN LATERAL jsonb_array_elements(pv.steps) launch_spec
			WHERE (launch.workspace_id,launch.run_id,launch.child_id)=($1,r.parent_id,r.id)
			AND launch.step_id=launch_spec->>'id'
			UNION ALL
			SELECT child.id,child_spec->>'id'
			FROM workflow_steps launch
			JOIN workflow_runs child ON (child.workspace_id,child.id,child.parent_id)=(launch.workspace_id,launch.child_id,launch.run_id)
			JOIN workflow_versions cv ON (cv.workspace_id,cv.workflow_id,cv.revision)=(child.workspace_id,child.workflow_id,child.revision)
			CROSS JOIN LATERAL jsonb_array_elements(cv.steps) child_spec
			WHERE (launch.workspace_id,launch.run_id,launch.step_id)=($1,d.run_id,d.step_id)
			AND launch.status='succeeded'
		) edge(run_id,step_id)
	)
	SELECT EXISTS(
		SELECT FROM required d JOIN workflow_runs r ON (r.workspace_id,r.id)=($1,d.run_id)
		JOIN workflow_versions v ON (v.workspace_id,v.workflow_id,v.revision)=(r.workspace_id,r.workflow_id,r.revision)
		CROSS JOIN LATERAL jsonb_array_elements(v.steps) spec
		WHERE spec->>'id'=d.step_id AND spec->>'kind'='approval'
		AND NOT EXISTS (
			SELECT FROM workflow_steps st JOIN sessions s ON s.id=st.approval_session_id
			JOIN users u ON u.id=st.approval_user_id AND u.id=s.user_id
			JOIN memberships m ON (m.workspace_id,m.user_id)=($1,u.id)
			JOIN workspaces w ON w.id=m.workspace_id
			WHERE (st.workspace_id,st.run_id,st.step_id)=($1,d.run_id,d.step_id)
			AND st.status='succeeded' AND st.approval_expires_at>clock_timestamp()
			AND u.id<>$3 AND u.disabled_at IS NULL AND s.expires_at>clock_timestamp()
			AND m.role IN ('admin','owner') AND (NOT w.require_mfa OR s.mfa_verified)
			AND NOT EXISTS(SELECT FROM workflow_capture_starts c WHERE (c.workspace_id,c.run_id)=($1,$4)
				AND c.eligibility='internal' AND (c.initiator_user_id IS NULL OR c.initiator_user_id=u.id))
			FOR SHARE OF s,u,m,w
		)
	)`, c.WorkspaceID, c.ID, root.ActorUserID, root.ID).Scan(&invalid)
	if err == nil && invalid {
		return ErrExecutionApproval
	}
	return err
}

func chargeCaptureWorkflowRoot(ctx context.Context, q DBTX, ws, event string) error {
	tag, err := q.Exec(ctx, `INSERT INTO execution_roots AS r(workspace_id,root_event_id,transmissions,allowance)
		SELECT id,$2,1,outbound_root_limit FROM workspaces WHERE id=$1 AND outbound_root_limit>0
		ON CONFLICT(workspace_id,root_event_id) DO UPDATE SET transmissions=r.transmissions+1
		WHERE r.transmissions<least(r.allowance,EXCLUDED.allowance)`, ws, event)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrRootBudget
	}
	return err
}

func workflowMappingAuthority(ctx context.Context, q DBTX, ws string, root *workflowRunRow) error {
	scopes := []string{"routes:read"}
	if root.EventID != nil {
		scopes = append(scopes, "events:read")
	}
	ok, err := workflowActorCurrent(ctx, q, ws, root.actor(), root.Source == "capture", scopes...)
	if err == nil && !ok {
		return ErrExecutionApproval
	}
	return err
}

func (s *Store) workflowMapping(ctx context.Context, q DBTX, ws string, root *workflowRunRow, ref api.MappingReference) (schema.MappingResult, error) {
	if err := workflowMappingAuthority(ctx, q, ws, root); err != nil {
		return schema.MappingResult{}, err
	}
	if root.EventID != nil {
		ev, err := s.GetEvent(ctx, ws, *root.EventID)
		if err != nil {
			return schema.MappingResult{}, err
		}
		input, pins := CaptureMappingInput(ev, &ev.Redaction)
		return s.EvaluateMapping(ctx, ws, ref, input.Body, input.Vars(), pins, false)
	}
	var expired bool
	if err := q.QueryRow(ctx, "SELECT $1::timestamptz+interval '24 hours'<=clock_timestamp()", root.CreatedAt).Scan(&expired); err != nil {
		return schema.MappingResult{}, err
	}
	if expired {
		return schema.MappingResult{}, ErrNotFound
	}
	data := root.Input
	if len(data) == 0 {
		data = json.RawMessage("{}")
	}
	return s.EvaluateMapping(ctx, ws, ref, data, nil, schema.PinnedInputs{}, false)
}
