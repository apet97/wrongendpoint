package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

func requirePublisherTopic(ctx context.Context, q DBTX, ws string, action api.WorkflowPublishAction) error {
	var exists int
	err := q.QueryRow(ctx, `SELECT 1 FROM publisher_topics WHERE workspace_id=$1 AND publisher_id=$2 AND topic=$3 FOR SHARE`,
		ws, action.PublisherID, action.Topic).Scan(&exists)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func workflowConnectorAuthority(ctx context.Context, q DBTX, ws string, actor WorkflowActor, b connectors.Binding) error {
	family, _, _ := strings.Cut(b.Action, ".")
	scopes := []string{"connectors:read", "connectors:invoke", "connectors:" + family}
	if b.SecretID != "" {
		scopes = append(scopes, "auth-profiles:use")
	}
	ok, err := workflowActorCurrent(ctx, q, ws, actor, false, scopes...)
	if err == nil && !ok {
		return ErrExecutionApproval
	}
	return err
}

// A credential-bearing receiver controls even the acknowledgement bit. A
// workflow may use it only under the live administrator result grant.
func workflowConnectorResultAuthority(ctx context.Context, q DBTX, ws string, actor WorkflowActor, b connectors.Binding) error {
	if b.SecretID == "" {
		return nil
	}
	ok, err := workflowActorCurrent(ctx, q, ws, actor, true, "receiver-results:reveal")
	if err == nil && !ok {
		return ErrExecutionApproval
	}
	return err
}

// A historical acknowledgement can be settled independently of whether the
// pinned binding still grants the workflow authority to use that result.
func (s *Store) workflowConnectorProgressAuthority(ctx context.Context, q DBTX, ws string, actor WorkflowActor, action api.WorkflowConnectorAction) error {
	b, err := s.connectorBindingForDispatch(ctx, ws, action.BindingID)
	if err != nil {
		return err
	}
	if b.Action != action.Action || b.Version != action.Version {
		return ErrConnectorBinding
	}
	if err := workflowConnectorAuthority(ctx, q, ws, actor, b); err != nil {
		return err
	}
	if b.SecretID != "" {
		_, err = s.ConnectorCredential(ctx, b)
	}
	return err
}

func (s *Store) startWorkflowAction(ctx context.Context, q DBTX, ws string, root, run *workflowRunRow, spec api.WorkflowStep, now time.Time) error {
	record := func(status string, delivery *string) error {
		return putWorkflowStep(ctx, q, ws, run.ID, spec.ID, 1, status, nil, delivery, nil)
	}
	mapped, err := s.workflowMapping(ctx, q, ws, root, *spec.Mapping)
	switch {
	case errors.Is(err, ErrExecutionApproval):
		return record("action_denied", nil)
	case errors.Is(err, ErrNotFound):
		return record("evidence_unavailable", nil)
	case err != nil || mapped.Format != "json" || len(mapped.Output) > connectors.MaxPayload ||
		s.dataCredentials.ContainsOutputCredential(mapped.Output):
		return record("failed", nil)
	}
	if root.Remaining == 0 {
		return record("action_denied", nil)
	}
	if action := spec.Connector; action != nil {
		binding, err := s.connectorBindingForDispatch(ctx, ws, action.BindingID)
		if errors.Is(err, ErrConnectorBinding) || err == nil && (binding.Action != action.Action || binding.Version != action.Version) {
			return record("action_denied", nil)
		}
		if err != nil {
			return err
		}
		if err := workflowConnectorAuthority(ctx, q, ws, root.actor(), binding); err != nil {
			if errors.Is(err, ErrExecutionApproval) {
				return record("action_denied", nil)
			}
			return err
		}
		id := ids.New()
		_, err = q.Exec(ctx, `INSERT INTO deliveries(workspace_id,id,connector_id,destination_version,trigger,status,
			max_attempts,next_attempt_at,deadline_at,body_override,automation_generation)
			VALUES($1,$2,$3,$4,'workflow','pending',1,$5,$6,$7,$8)`, ws, id, binding.ID, binding.Version, now,
			minTime(binding.ExpiresAt, minTime(root.ExpiresAt, now.Add(time.Hour))), []byte(mapped.Output), root.Generation)
		if err != nil {
			return err
		}
		return record("running", &id)
	}
	action := spec.Publication
	if err := requirePublisherTopic(ctx, q, ws, *action); err != nil {
		if errors.Is(err, ErrNotFound) {
			return record("action_denied", nil)
		}
		return err
	}
	actor := ExecutionActor{Kind: root.ActorKind, ID: root.ActorID}
	var publication *api.Publication
	// A denied fan-out must roll back the provisional publication row.
	err = s.Atomic(ctx, func(ctx context.Context) error {
		var err error
		publication, _, err = s.publishForActor(ctx, ws, action.PublisherID, actor, run.ID+"/"+spec.ID, action.Topic, mapped.Output, root)
		return err
	})
	if errors.Is(err, ErrFeatureBudget) || errors.Is(err, ErrExecutionApproval) {
		return record("action_denied", nil)
	}
	if err != nil {
		return err
	}
	if err := record("running", nil); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE workflow_steps SET publication_id=$4 WHERE workspace_id=$1 AND run_id=$2 AND step_id=$3 AND iteration=1`,
		ws, run.ID, spec.ID, publication.ID); err != nil {
		return err
	}
	return s.InsertAudit(ctx, q, AuditRecord{WorkspaceID: ws, ActorType: root.ActorKind, ActorID: root.ActorID,
		Action: "publisher.publish", TargetType: "publication", TargetID: publication.ID,
		Detail: map[string]any{"run_id": run.ID, "deliveries": publication.DeliveryCount}})
}

func settleWorkflowPublication(ctx context.Context, q DBTX, ws, run string, step api.WorkflowStepRun, stop string) (bool, error) {
	if stop != "" {
		if _, err := q.Exec(ctx, `WITH pending AS (
			SELECT id FROM deliveries WHERE workspace_id=$1 AND publication_id=$2 AND trigger='publish' AND status='pending'
			FOR NO KEY UPDATE SKIP LOCKED
		) UPDATE deliveries d SET status='cancelled',completed_at=clock_timestamp(),updated_at=clock_timestamp(),
			last_error_kind='cancelled' FROM pending p WHERE d.id=p.id`, ws, *step.PublicationID); err != nil {
			return false, err
		}
	}
	var expected, total, active, held, dead, cancelled int
	err := q.QueryRow(ctx, `SELECT p.delivery_count,count(d.id),count(*) FILTER (WHERE d.status IN ('pending','running')),
		count(*) FILTER (WHERE d.status='held'),count(*) FILTER (WHERE d.status='dead'),count(*) FILTER (WHERE d.status='cancelled')
		FROM publications p LEFT JOIN deliveries d ON (d.workspace_id,d.publisher_id,d.publication_id)=(p.workspace_id,p.publisher_id,p.id)
		WHERE p.workspace_id=$1 AND p.id=$2 GROUP BY p.delivery_count`, ws, *step.PublicationID).
		Scan(&expected, &total, &active, &held, &dead, &cancelled)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	status := "succeeded"
	switch {
	case active != 0:
		return false, nil
	case held != 0:
		status = "held"
	case err != nil || expected != total:
		status = "evidence_unavailable"
	case dead != 0:
		status = "failed"
	case cancelled != 0:
		status = "cancelled"
	}
	return true, affected(q.Exec(ctx, `UPDATE workflow_steps SET status=$5
		WHERE workspace_id=$1 AND run_id=$2 AND step_id=$3 AND iteration=$4`, ws, run, step.StepID, step.Iteration, status))
}

// WorkflowConnectorWork contains the pinned input and the shared attempt
// identity. Only the worker that owns the lease can consume the reserved send.
type WorkflowConnectorWork struct {
	Claim ClaimedDelivery
	Input api.ConnectorInput
}

type WorkflowConnectorPrepare func(context.Context, connectors.Binding, api.ConnectorInput) (int, error)

func (s *Store) ReserveWorkflowConnector(ctx context.Context, worker string, prepare WorkflowConnectorPrepare) (*WorkflowConnectorWork, error) {
	// Walk one ready job per workspace before revisiting a contended tenant.
	candidates, err := queryAll[struct{ WorkspaceID string }](ctx, s.DB(ctx), `SELECT workspace_id FROM (
		SELECT DISTINCT ON (workspace_id) workspace_id,next_attempt_at,id FROM deliveries
		WHERE trigger='workflow' AND status='pending' AND connector_id IS NOT NULL
		  AND deadline_at>statement_timestamp() AND next_attempt_at<=statement_timestamp()
		ORDER BY workspace_id,next_attempt_at,id
	) ready ORDER BY next_attempt_at,id LIMIT 16`)
	if err != nil {
		return nil, err
	}
	for _, c := range candidates {
		work, err := s.reserveWorkspaceConnector(ctx, worker, c.WorkspaceID, prepare)
		if work != nil || err != nil {
			return work, err
		}
	}
	return nil, nil
}

func (s *Store) reserveWorkspaceConnector(ctx context.Context, worker, ws string, prepare WorkflowConnectorPrepare) (*WorkflowConnectorWork, error) {
	var work *WorkflowConnectorWork
	err := s.Atomic(ctx, func(ctx context.Context) error {
		q := s.DB(ctx).(pgx.Tx)
		if err := s.checkExecution(ctx, q); err != nil {
			return err
		}
		c, err := queryOne[struct {
			ID, WorkspaceID, ConnectorID string
			DestinationVersion           int64
			BodyOverride                 []byte
			DeadlineAt                   time.Time
		}](ctx, q, `SELECT id,workspace_id,connector_id,destination_version,body_override,deadline_at FROM deliveries
			WHERE workspace_id=$1 AND trigger='workflow' AND status='pending' AND connector_id IS NOT NULL
			AND deadline_at>clock_timestamp() AND next_attempt_at<=clock_timestamp()
			ORDER BY next_attempt_at,id LIMIT 1 FOR NO KEY UPDATE SKIP LOCKED`, ws)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		slots, err := workspaceClaimSlots(ctx, q, ws)
		if err != nil {
			return err
		}
		if slots == 0 {
			_, err := q.Exec(ctx, `UPDATE deliveries SET next_attempt_at=clock_timestamp()+interval '1 second' WHERE id=$1`, c.ID)
			return err
		}
		claim := ClaimedDelivery{ID: c.ID, WorkspaceID: c.WorkspaceID, ConnectorID: c.ConnectorID,
			Trigger: "workflow", Attempt: 1, MaxAttempts: 1, DeadlineAt: c.DeadlineAt,
			Dest: &ClaimDestination{DispatchVersion: c.DestinationVersion, TimeoutMs: int(connectors.Timeout.Milliseconds())}}
		var input api.ConnectorInput
		err = s.Atomic(ctx, func(ctx context.Context) error {
			tx := s.DB(ctx)
			if err := decodeConnectorInput(c.BodyOverride, &input); err != nil {
				return connectors.ErrInput
			}
			binding, err := s.connectorBindingForDispatch(ctx, claim.WorkspaceID, claim.ConnectorID)
			if err != nil {
				return err
			}
			if int64(binding.Version) != c.DestinationVersion {
				return ErrConnectorBinding
			}
			cost, err := prepare(ctx, binding, input)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "SELECT set_config('wrongendpoint.effect_claim','1',true),set_config('wrongendpoint.reviewed_claim','1',true)"); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `UPDATE deliveries SET status='running',attempt_count=1,lease_owner=$2,
				lease_expires_at=clock_timestamp()+interval '20 seconds',updated_at=now(),body_override=NULL,
                workflow_result_authorized=true
				WHERE id=$1 RETURNING lease_expires_at`, c.ID, worker).Scan(&claim.LeaseExpiresAt); err != nil {
				return err
			}
			claim.SendBy = claim.LeaseExpiresAt.Add(-connectors.Timeout)
			batch := &pgx.Batch{}
			queueClaimAttempt(batch, &claim, worker)
			if err := tx.SendBatch(ctx, batch).Close(); err != nil {
				return err
			}
			ok, err := s.reserveDeliveryTransmission(ctx, &claim, worker, true, nil, "", "", cost)
			if err == nil && !ok {
				return ErrConnectorBinding
			}
			return err
		})
		switch {
		case err == nil:
			work = &WorkflowConnectorWork{Claim: claim, Input: input}
			return nil
		case errors.Is(err, ErrExecutionApproval), errors.Is(err, ErrConnectorBinding), errors.Is(err, ErrTransmissionBudget),
			errors.Is(err, ErrRootBudget), errors.Is(err, connectors.ErrInput):
			cancelled, cancelErr := workflowConnectorCancelled(ctx, q, claim.WorkspaceID, claim.ID)
			if cancelErr != nil {
				return cancelErr
			}
			kind := "action_denied"
			if cancelled {
				kind = "cancelled"
			}
			_, err = q.Exec(ctx, `UPDATE deliveries SET status='cancelled',last_error_kind=$2,completed_at=clock_timestamp(),
				updated_at=clock_timestamp(),body_override=NULL WHERE id=$1`, c.ID, kind)
		}
		return err
	})
	return work, err
}

func decodeConnectorInput(raw []byte, input *api.ConnectorInput) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) == 0 || raw[0] != '{' {
		return connectors.ErrInput
	}
	return decoder.Decode(input)
}

func (s *Store) GuardWorkflowConnector(ctx context.Context, c *ClaimedDelivery, worker string, prepare func(connectors.Binding) error) error {
	q := s.DB(ctx).(pgx.Tx)
	if err := s.checkExecution(ctx, q); err != nil {
		return err
	}
	var ready int
	err := q.QueryRow(ctx, `SELECT 1 FROM deliveries d JOIN delivery_attempts a
		ON (a.workspace_id,a.delivery_id,a.attempt)=(d.workspace_id,d.id,d.attempt_count)
		WHERE (d.workspace_id,d.id)=($1,$2) AND d.trigger='workflow' AND d.connector_id=$3
		AND d.status='running' AND d.lease_owner=$4 AND a.id=$5 AND a.transmission_reserved_at IS NOT NULL
		AND d.lease_expires_at>clock_timestamp() AND a.status='running' AND a.lease_expires_at>clock_timestamp()
		FOR NO KEY UPDATE OF d FOR SHARE OF a`, c.WorkspaceID, c.ID, c.ConnectorID, worker, c.AttemptID).Scan(&ready)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConnectorBinding
	}
	if err != nil {
		return err
	}
	if err := s.automationAuthority(ctx, q, c, false); err != nil {
		if errors.Is(err, ErrExecutionApproval) {
			cancelled, checkErr := workflowConnectorCancelled(ctx, q, c.WorkspaceID, c.ID)
			if checkErr != nil {
				return checkErr
			}
			if cancelled {
				return ErrWorkflowCancelled
			}
		}
		return err
	}
	b, err := s.connectorBindingForDispatch(ctx, c.WorkspaceID, c.ConnectorID)
	if err != nil {
		return err
	}
	if err := prepare(b); err != nil {
		return err
	}
	// Recheck the available proof and lease window after any wait on a
	// credential row. Database time is authoritative for both bounds.
	window := connectors.Timeout.String()
	if err := connectorReservationCurrent(ctx, q, c, window); err != nil {
		return err
	}
	var insideWindow bool
	if err := q.QueryRow(ctx, `SELECT clock_timestamp()+$1::interval<least($2::timestamptz,$3::timestamptz)`,
		window, c.LeaseExpiresAt, c.DeadlineAt).Scan(&insideWindow); err != nil {
		return err
	}
	if !insideWindow {
		return ErrConnectorBinding
	}
	return s.automationAuthority(ctx, q, c, false)
}

var ErrWorkflowCancelled = errors.New("workflow action cancelled")

func workflowConnectorCancelled(ctx context.Context, q DBTX, ws, delivery string) (bool, error) {
	var cancelled bool
	err := q.QueryRow(ctx, `SELECT EXISTS(
		SELECT FROM workflow_steps st JOIN workflow_runs r ON (r.workspace_id,r.id)=(st.workspace_id,st.run_id)
		JOIN workflow_runs root ON (root.workspace_id,root.id)=(r.workspace_id,r.root_id)
		WHERE st.workspace_id=$1 AND st.delivery_id=$2 AND (root.cancel_requested OR r.cancel_requested)
	)`, ws, delivery).Scan(&cancelled)
	return cancelled, err
}

// Reconciliation changes the existing attempt disposition, then lets normal
// progression recheck the run's authority before starting any successor.
func (s *Store) resumeSettledWorkflowConnector(ctx context.Context, tx pgx.Tx, ws, delivery string) error {
	var runID string
	err := tx.QueryRow(ctx, `SELECT run_id FROM workflow_steps WHERE workspace_id=$1 AND delivery_id=$2`, ws, delivery).Scan(&runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := lockWorkflowRoot(ctx, tx, ws, runID); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `WITH RECURSIVE lineage AS (
		SELECT id,parent_id FROM workflow_runs WHERE workspace_id=$1 AND id=$3
		UNION ALL
		SELECT r.id,r.parent_id FROM workflow_runs r JOIN lineage l ON r.id=l.parent_id WHERE r.workspace_id=$1
	), resume_steps AS (
		UPDATE workflow_steps st SET status='running' WHERE st.workspace_id=$1 AND st.status='held'
			AND (st.delivery_id=$2 OR st.child_id IN (SELECT id FROM lineage))
	)
	UPDATE workflow_runs r SET status='running',next_tick=clock_timestamp() FROM lineage l
	WHERE r.workspace_id=$1 AND r.id=l.id AND r.status='held'`, ws, delivery, runID)
	return err
}
