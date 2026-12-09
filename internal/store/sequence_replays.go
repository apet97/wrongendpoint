package store

import (
	"context"
	"errors"
	"time"

	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

var ErrSequenceEvidence = errors.New("The captured request has expired or its evidence is unavailable.")
var ErrSequenceChanged = errors.New("The destination, environment, or source selection changed after review.")

type SequencePlan struct {
	StartDelay          int
	EnvironmentID       string
	EnvironmentRevision int64
	ApprovalUntil       time.Time
}

type SequenceSource struct {
	ID         string
	ReceivedAt time.Time
	ExpiresAt  time.Time
	Method     string
	Projection api.Redaction
}

const sourceExpiry = `least(sequence_capture_cutoff(ev.workspace_id,ev.id),
	ev.received_at + interval '24 hours'*least(w.retention_days,coalesce(ep.retention_days,w.retention_days)))`

func (s *Store) SequenceSources(ctx context.Context, ws string, ids []string) ([]SequenceSource, error) {
	return sequenceSources(ctx, s.DB(ctx), ws, ids, false)
}

func sequenceSources(ctx context.Context, q DBTX, ws string, ids []string, lock bool) ([]SequenceSource, error) {
	sql := `SELECT ev.id,ev.received_at,ev.method,coalesce(ep.redaction,'{}') AS projection,` + sourceExpiry + ` AS expires_at
		FROM events ev JOIN workspaces w ON w.id=ev.workspace_id
		LEFT JOIN endpoints ep ON (ep.workspace_id,ep.id)=(ev.workspace_id,ev.endpoint_id)
		WHERE ev.workspace_id=$1 AND ev.id=ANY($2::uuid[]) AND ` + sourceExpiry + `>clock_timestamp()
			AND ev.source='endpoint' AND ev.accepted AND coalesce(w.expires_at,'infinity')>clock_timestamp() AND ` + sequenceEvidenceVisible + `
		ORDER BY ev.received_at,ev.id`
	if lock {
		sql += ` FOR SHARE OF ev`
	}
	return queryAll[SequenceSource](ctx, q, sql, ws, ids)
}

func (s *Store) SequenceDestination(ctx context.Context, ws, id string) (*api.Destination, error) {
	rev, err := workflowDestinationRevision(ctx, s.DB(ctx), ws, id)
	if err != nil {
		return nil, err
	}
	dst, err := s.GetDestination(ctx, ws, id, true)
	if err != nil {
		return nil, err
	}
	if dst.Paused || dst.DispatchVersion != rev || !dst.Verified {
		return nil, ErrDestinationBinding
	}
	return dst, nil
}

func (s *Store) SequenceEnvironment(ctx context.Context, ws, id, key string) (string, int64, error) {
	var destination *string
	var revision int64
	err := s.DB(ctx).QueryRow(ctx, `SELECT CASE WHEN jsonb_typeof(client_variables->$3)='string' THEN client_variables->>$3 END,
		client_variables_revision FROM environments WHERE workspace_id=$1 AND id=$2 FOR SHARE`, ws, id, key).
		Scan(&destination, &revision)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && destination == nil) {
		return "", 0, ErrNotFound
	}
	if err != nil {
		return "", 0, err
	}
	return *destination, revision, nil
}

func (s *Store) insertSequence(ctx context.Context, tx pgx.Tx, ws, replayID string, plan SequencePlan, deliveries []NewDelivery) error {
	if len(deliveries) == 0 {
		return ErrSequenceEvidence
	}
	if err := s.checkExecution(ctx, tx); err != nil {
		return err
	}
	if err := featureLock(ctx, tx, ws); err != nil {
		return err
	}
	var active bool
	if err := tx.QueryRow(ctx, `SELECT count(*)+$2<=500 FROM sequence_replay_items i LEFT JOIN deliveries d
		ON (d.workspace_id,d.id)=(i.workspace_id,i.delivery_id) WHERE i.workspace_id=$1 AND coalesce(i.archived_status,d.status) IN ('pending','running','held')`,
		ws, len(deliveries)).Scan(&active); err != nil {
		return err
	}
	if !active {
		return ErrFeatureBudget
	}
	if plan.EnvironmentID != "" {
		var revision int64
		err := tx.QueryRow(ctx, `SELECT client_variables_revision FROM environments
			WHERE workspace_id=$1 AND id=$2 FOR SHARE`, ws, plan.EnvironmentID).Scan(&revision)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && revision != plan.EnvironmentRevision {
			return ErrSequenceChanged
		}
		if err != nil {
			return err
		}
	}
	first := deliveries[0]
	revision, err := workflowDestinationRevision(ctx, tx, ws, first.DestinationID)
	if err != nil {
		return err
	}
	if revision != *first.DestinationVersion {
		return ErrSequenceChanged
	}
	sourceIDs := make([]string, len(deliveries))
	for i, d := range deliveries {
		sourceIDs[i] = d.EventID
	}
	// Both retention edits take this lock before pinning existing items.
	// They must either see our new items or commit before we read the policy.
	if _, err := tx.Exec(ctx, `SELECT id FROM workspaces WHERE id=$1 FOR SHARE`, ws); err != nil {
		return err
	}
	sources, err := sequenceSources(ctx, tx, ws, sourceIDs, true)
	if err != nil {
		return err
	}
	if len(sources) != len(deliveries) {
		return ErrSequenceEvidence
	}
	generation, err := currentExecutionGeneration(ctx, tx)
	if err != nil {
		return err
	}
	var now time.Time
	if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		return err
	}
	start := now.Add(time.Duration(plan.StartDelay) * time.Second)
	for i := range deliveries {
		d := &deliveries[i]
		if sources[i].ID != d.EventID {
			return ErrSequenceChanged
		}
		d.NotBefore = start.Add(d.SequenceOffset)
		d.DeadlineAt = minTime(sources[i].ExpiresAt, minTime(plan.ApprovalUntil, d.NotBefore.Add(time.Minute)))
		if !d.NotBefore.Add(5 * time.Second).Before(d.DeadlineAt) {
			return ErrSequenceEvidence
		}
		var envRevision *int64
		if plan.EnvironmentID != "" {
			envRevision = &plan.EnvironmentRevision
		}
		_, err := tx.Exec(ctx, `INSERT INTO sequence_replay_items(workspace_id,replay_id,position,delivery_id,event_id,destination_id,
			destination_revision,environment_id,environment_revision,generation,due_at,expires_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
			ws, replayID, i+1, d.ID, d.EventID, d.DestinationID, revision, nullable(plan.EnvironmentID), envRevision, generation, d.NotBefore, sources[i].ExpiresAt)
		if err != nil {
			return err
		}
	}
	return nil
}

const sequenceItemCols = `i.position,i.delivery_id,i.event_id,i.destination_id,i.destination_revision,i.environment_id,i.environment_revision,i.due_at,
	coalesce(i.archived_status, CASE WHEN d.last_error_kind='evidence_unavailable' OR d.id IS NULL OR
		(d.status='pending' AND i.expires_at<=clock_timestamp()) THEN 'evidence_unavailable' ELSE d.status END) AS status,
	coalesce(i.transmission_id,(SELECT id FROM delivery_attempts a WHERE (a.workspace_id,a.delivery_id)=(i.workspace_id,i.delivery_id)
		AND a.transmission_reserved_at IS NOT NULL ORDER BY attempt DESC LIMIT 1)) AS transmission_id,
	coalesce(i.settled_at,d.completed_at) AS settled_at`

const sequenceItemFrom = ` FROM sequence_replay_items i LEFT JOIN deliveries d ON (d.workspace_id,d.id)=(i.workspace_id,i.delivery_id)`

func (s *Store) SequenceItems(ctx context.Context, ws, id string) ([]api.SequenceReplayItem, error) {
	var exists bool
	if err := s.DB(ctx).QueryRow(ctx, `SELECT EXISTS(SELECT FROM replays WHERE workspace_id=$1 AND id=$2 AND is_sequence)`, ws, id).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrNotFound
	}
	return queryAll[api.SequenceReplayItem](ctx, s.DB(ctx), `SELECT `+sequenceItemCols+sequenceItemFrom+
		` WHERE i.workspace_id=$1 AND i.replay_id=$2 ORDER BY i.position`, ws, id)
}

func (s *Store) SettleSequenceItem(ctx context.Context, ws, replay, item, transmission, outcome string) (*api.SequenceReplayItem, error) {
	q := s.DB(ctx)
	// Source deletion archives the already-locked delivery, in this order.
	if _, err := q.Exec(ctx, `SELECT 1 FROM deliveries WHERE workspace_id=$1 AND id=$2 FOR NO KEY UPDATE`, ws, item); err != nil {
		return nil, err
	}
	if _, err := q.Exec(ctx, `SELECT 1 FROM sequence_replay_items WHERE workspace_id=$1 AND replay_id=$2 AND delivery_id=$3 FOR UPDATE`,
		ws, replay, item); err != nil {
		return nil, err
	}
	row, err := queryOne[api.SequenceReplayItem](ctx, q, `SELECT `+sequenceItemCols+sequenceItemFrom+
		` WHERE i.workspace_id=$1 AND i.replay_id=$2 AND i.delivery_id=$3`, ws, replay, item)
	if err != nil {
		return nil, err
	}
	if row.Status != "held" || row.TransmissionID == nil || *row.TransmissionID != transmission {
		return nil, ErrNotRetryable
	}
	if err := affected(q.Exec(ctx, `UPDATE sequence_replay_items SET archived_status=$4,transmission_id=$5,settled_at=clock_timestamp()
		WHERE workspace_id=$1 AND replay_id=$2 AND delivery_id=$3`, ws, replay, item, outcome, transmission)); err != nil {
		return nil, err
	}
	if _, err := q.Exec(ctx, `UPDATE deliveries SET status='cancelled',completed_at=clock_timestamp(),updated_at=clock_timestamp()
		WHERE workspace_id=$1 AND id=$2 AND status='held'`, ws, item); err != nil {
		return nil, err
	}
	return queryOne[api.SequenceReplayItem](ctx, q, `SELECT `+sequenceItemCols+sequenceItemFrom+
		` WHERE i.workspace_id=$1 AND i.replay_id=$2 AND i.delivery_id=$3`, ws, replay, item)
}

func (s *Store) ExpireSequences(ctx context.Context) error {
	_, err := s.Pool.Exec(ctx, `WITH expired AS (
		SELECT d.id, i.expires_at<=clock_timestamp() OR NOT EXISTS (
			SELECT FROM events ev JOIN workspaces w ON w.id=ev.workspace_id LEFT JOIN endpoints ep
			ON (ep.workspace_id,ep.id)=(ev.workspace_id,ev.endpoint_id)
			WHERE (ev.workspace_id,ev.id)=(i.workspace_id,i.event_id) AND `+sourceExpiry+`>clock_timestamp()
		) AS missing
		FROM sequence_replay_items i JOIN deliveries d ON (d.workspace_id,d.id)=(i.workspace_id,i.delivery_id)
		WHERE d.status='pending' AND (d.deadline_at<=clock_timestamp() OR i.expires_at<=clock_timestamp())
		ORDER BY i.expires_at,i.delivery_id LIMIT 256 FOR NO KEY UPDATE OF d SKIP LOCKED
	) UPDATE deliveries d SET status='dead',completed_at=clock_timestamp(),updated_at=clock_timestamp(),
		last_error_kind=CASE WHEN e.missing THEN 'evidence_unavailable' ELSE 'delivery_expired' END
	FROM expired e WHERE d.id=e.id`)
	return err
}

// GuardSequenceWrite returns the last authorized write time. The caller holds
// this transaction through the write boundary.
func (s *Store) GuardSequenceWrite(ctx context.Context, c *ClaimedDelivery, worker, target string) (time.Time, error) {
	q := s.DB(ctx)
	if err := s.checkExecution(ctx, q); err != nil {
		return time.Time{}, err
	}
	var actorKind, actorID string
	var environment bool
	err := q.QueryRow(ctx, `SELECT r.actor_type,r.actor_id,i.environment_id IS NOT NULL
		FROM sequence_replay_items i JOIN replays r ON (r.workspace_id,r.id)=(i.workspace_id,i.replay_id)
		WHERE (i.workspace_id,i.delivery_id)=($1,$2) AND r.actor_id IS NOT NULL`, c.WorkspaceID, c.ID).Scan(&actorKind, &actorID, &environment)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, ErrExecutionApproval
	}
	if err != nil {
		return time.Time{}, err
	}
	// Requester mutations can update the workspace approval revision. Lock
	// the requester before acquiring the workspace and approval locks.
	tokenUntil, err := lockSequenceRequester(ctx, q, c.WorkspaceID, actorKind, actorID, environment)
	if err != nil {
		return time.Time{}, err
	}
	var proofUntil time.Time
	err = q.QueryRow(ctx, `SELECT verified_at+interval '720 hours' FROM destinations
		WHERE workspace_id=$1 AND id=$2 AND dispatch_version=$3 AND url=$4
		AND NOT paused AND archived_at IS NULL AND auth_type='none' AND position('?' in url)=0
		AND verification_method IN ('challenge','well_known')
		AND destination_proven(verified_at,verification_method,proof_revision,dispatch_version,operator_proof_expires_at)
		FOR SHARE`, c.WorkspaceID, c.Dest.ID, c.Dest.DispatchVersion, target).Scan(&proofUntil)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, ErrSequenceChanged
	}
	if err != nil {
		return time.Time{}, err
	}
	// Fence endpoint retention changes and source deletion before locking the
	// delivery, in the same order as capture deletion.
	var endpoint string
	err = q.QueryRow(ctx, `SELECT ep.id FROM events e JOIN endpoints ep ON (ep.workspace_id,ep.id)=(e.workspace_id,e.endpoint_id)
		WHERE (e.workspace_id,e.id)=($1,$2) FOR SHARE OF ep`, c.WorkspaceID, c.EventID).Scan(&endpoint)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, ErrSequenceEvidence
	}
	if err != nil {
		return time.Time{}, err
	}
	sources, err := sequenceSources(ctx, q, c.WorkspaceID, []string{c.EventID}, true)
	if err != nil {
		return time.Time{}, err
	}
	if len(sources) != 1 {
		return time.Time{}, ErrSequenceEvidence
	}
	// Retention edits lock the workspace before shortening sequence items.
	if _, err := q.Exec(ctx, `SELECT id FROM workspaces WHERE id=$1 FOR SHARE`, c.WorkspaceID); err != nil {
		return time.Time{}, err
	}
	var deadline time.Time
	err = q.QueryRow(ctx, `SELECT least(d.deadline_at,d.lease_expires_at,a.lease_expires_at,ap.expires_at,w.expires_at)
		FROM sequence_replay_items i JOIN deliveries d ON (d.workspace_id,d.id)=(i.workspace_id,i.delivery_id)
		JOIN delivery_attempts a ON (a.workspace_id,a.delivery_id)=(d.workspace_id,d.id)
		JOIN execution_approvals ap ON (ap.workspace_id,ap.id)=(d.workspace_id,d.execution_approval)
		JOIN workspaces w ON w.id=ap.workspace_id JOIN memberships m ON (m.workspace_id,m.user_id)=(ap.workspace_id,ap.approver_id)
		JOIN users u ON u.id=m.user_id CROSS JOIN execution_cutover cut
		WHERE (i.workspace_id,i.delivery_id)=($1,$2) AND i.archived_status IS NULL
		  AND (i.event_id,i.destination_id,i.destination_revision)=($5,$6,$7)
		  AND i.generation=coalesce(cut.generation,cut.bootstrap_generation) AND d.status='running' AND d.lease_owner=$3
		  AND NOT d.ordered_cancel_requested
		  AND a.id=$4 AND a.status='running' AND a.attempt=d.attempt_count AND a.transmission_reserved_at IS NOT NULL
		  AND ap.revision=w.approval_revision AND m.role IN ('admin','owner') AND u.disabled_at IS NULL
		  AND (i.environment_id IS NULL OR EXISTS(SELECT FROM environments e WHERE (e.workspace_id,e.id,e.client_variables_revision)=
			 (i.workspace_id,i.environment_id,i.environment_revision) FOR SHARE))
		FOR NO KEY UPDATE OF d FOR SHARE OF i,a,ap,m,u`, c.WorkspaceID, c.ID, worker, c.AttemptID, c.EventID, c.Dest.ID, c.Dest.DispatchVersion).Scan(&deadline)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, ErrExecutionApproval
	}
	if err != nil {
		return time.Time{}, err
	}
	// Recompute against the now-locked workspace and source. The original
	// expiry pinned on the item remains a ceiling after retention changes.
	sources, err = sequenceSources(ctx, q, c.WorkspaceID, []string{c.EventID}, false)
	if err != nil {
		return time.Time{}, err
	}
	if len(sources) != 1 {
		return time.Time{}, ErrSequenceEvidence
	}
	deadline = minTime(minTime(deadline, proofUntil), sources[0].ExpiresAt)
	if tokenUntil != nil {
		deadline = minTime(deadline, *tokenUntil)
	}
	return deadline, nil
}

func lockSequenceRequester(ctx context.Context, q DBTX, ws, kind, actor string, environment bool) (*time.Time, error) {
	var expires *time.Time
	var err error
	switch kind {
	case "token":
		scopes := []string{"replays:write", "events:read", "destinations:read"}
		if environment {
			scopes = append(scopes, "http-client:read")
		}
		err = q.QueryRow(ctx, `SELECT t.expires_at FROM api_tokens t
			JOIN memberships m ON (m.workspace_id,m.user_id)=(t.workspace_id,t.user_id) JOIN users u ON u.id=t.user_id
			WHERE (t.workspace_id,t.id)=($1,$2) AND t.revoked_at IS NULL AND u.disabled_at IS NULL
			  AND (t.expires_at IS NULL OR t.expires_at>clock_timestamp()) AND m.role IN ('admin','owner','member')
			  AND ($3::text[] <@ t.scopes OR '*'=ANY(t.scopes)) FOR SHARE OF t,m,u`, ws, actor, scopes).Scan(&expires)
	case "user":
		err = q.QueryRow(ctx, `SELECT NULL::timestamptz FROM memberships m JOIN users u ON u.id=m.user_id
			WHERE (m.workspace_id,m.user_id)=($1,$2) AND u.disabled_at IS NULL
			  AND m.role IN ('admin','owner','member') FOR SHARE OF m,u`, ws, actor).Scan(&expires)
	default:
		return nil, ErrExecutionApproval
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrExecutionApproval
	}
	return expires, err
}

func (s *Store) ProtectedOutput(text string) bool {
	return s.dataCredentials.ContainsOutputCredential(text)
}

func (s *Store) ReserveSequenceTransmission(ctx context.Context, c *ClaimedDelivery, worker, target, method string, bytes int) (bool, error) {
	return s.reserveDeliveryTransmission(ctx, c, worker, true, nil, target, method, bytes)
}
