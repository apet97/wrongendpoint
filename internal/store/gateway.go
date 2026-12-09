package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

func (s *Store) admitGatewayWork(ctx context.Context, tx pgx.Tx, ev *EventRow, deliveries []NewDelivery) error {
	if err := s.checkExecution(ctx, tx); err != nil {
		return err
	}
	if err := gatewayLock(ctx, tx, ev.WorkspaceID); err != nil {
		return err
	}
	var at time.Time
	var full bool
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp(), EXISTS(SELECT FROM gateway_dispositions
		WHERE workspace_id=$1 ORDER BY id DESC OFFSET $2 LIMIT 1) OR EXISTS(
		SELECT FROM deliveries WHERE workspace_id=$1 AND trigger='gateway' AND status IN ('pending','running','held')
		OFFSET $3 LIMIT 1)`, ev.WorkspaceID, 32768-len(deliveries), 4096-len(deliveries)).Scan(&at, &full); err != nil {
		return err
	}
	if full {
		return ErrGatewayCapacity
	}
	for _, delivery := range deliveries {
		admitted, err := s.admitGateway(ctx, tx, ev, delivery, at)
		if err != nil {
			return err
		}
		if !admitted {
			ev.RouteCount--
		}
	}
	_, err := tx.Exec(ctx, "UPDATE events SET route_count=$3 WHERE workspace_id=$1 AND id=$2", ev.WorkspaceID, ev.ID, ev.RouteCount)
	return err
}

var ErrGatewayCapacity = errors.New("gateway capacity is exhausted")

type GatewayAdmission struct {
	Policy     api.GatewayPolicy
	Revision   int64
	Key        string
	DedupKey   string
	InvalidKey bool
}

// GatewayKey accepts bounded strings only. Store the digest instead of
// retaining a second copy of fields from the capture.
func GatewayKey(ctx context.Context, expression string, in *rules.Input) (string, bool) {
	if expression == "" {
		return "", true
	}
	compiled, err := rules.CompileExpression(expression, false)
	if err != nil {
		return "", false
	}
	value, err := compiled.Eval(ctx, in.Vars())
	key, ok := value.(string)
	if err != nil || !ok {
		return "", false
	}
	return GatewayKeyDigest(key)
}

func GatewayKeyDigest(key string) (string, bool) {
	if key == "" || len(key) > 256 {
		return "", false
	}
	digest := sha256.Sum256([]byte(key))
	return hex.EncodeToString(digest[:]), true
}

func gatewayLock(ctx context.Context, q DBTX, ws string) error {
	_, err := q.Exec(ctx, "SELECT pg_advisory_xact_lock(762453,hashtext($1))", ws)
	return err
}

func (s *Store) admitGateway(ctx context.Context, tx pgx.Tx, ev *EventRow, delivery NewDelivery, at time.Time) (bool, error) {
	g := delivery.Gateway
	id, disposition := delivery.ID, "admitted"
	if g.InvalidKey {
		id, disposition = "", "invalid_key"
	} else if g.Policy.Mode != "single" && at.Sub(ev.ReceivedAt) >= time.Duration(g.Policy.WindowSeconds)*time.Second {
		id, disposition = "", "late_after_close"
	}
	if disposition == "admitted" && g.Policy.Mode != "single" {
		window := time.Duration(g.Policy.WindowSeconds) * time.Second
		if !at.Before(ev.ReceivedAt.Truncate(window).Add(window)) {
			id, disposition = "", "late_after_close"
		}
	}
	if disposition == "admitted" && g.Policy.DedupSeconds != 0 {
		prior, err := queryOne[struct{ DeliveryID string }](ctx, tx, `SELECT delivery_id FROM gateway_dedup
			WHERE (workspace_id,route_id,destination_id,revision,key_hash)=($1,$2,$3,$4,$5) AND expires_at>$6`,
			ev.WorkspaceID, delivery.RouteID, delivery.DestinationID, g.Revision, g.DedupKey, at)
		switch {
		case err == nil:
			id, disposition = prior.DeliveryID, "duplicate"
		case !errors.Is(err, ErrNotFound):
			return false, err
		}
	}
	if disposition == "admitted" {
		if g.Policy.Mode == "single" {
			b := &pgx.Batch{}
			QueueDelivery(b, ev.WorkspaceID, delivery)
			if err := tx.SendBatch(ctx, b).Close(); err != nil {
				return false, mapErr(err)
			}
			if err := setGatewayDeliveryPolicy(ctx, tx, ev.WorkspaceID, id, *delivery.RouteID, g); err != nil {
				return false, err
			}
		} else {
			var err error
			id, disposition, err = s.joinGatewayGroup(ctx, tx, ev, delivery, at)
			if err != nil {
				return false, err
			}
		}
	}
	if disposition == "admitted" && g.Policy.DedupSeconds != 0 {
		_, err := tx.Exec(ctx, `INSERT INTO gateway_dedup(workspace_id,route_id,destination_id,revision,key_hash,delivery_id,expires_at)
			VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT(workspace_id,route_id,destination_id,revision,key_hash)
			DO UPDATE SET delivery_id=EXCLUDED.delivery_id,expires_at=EXCLUDED.expires_at`,
			ev.WorkspaceID, delivery.RouteID, delivery.DestinationID, g.Revision, g.DedupKey, id, at.Add(time.Duration(g.Policy.DedupSeconds)*time.Second))
		if err != nil {
			return false, err
		}
	}
	_, err := tx.Exec(ctx, `INSERT INTO gateway_dispositions(workspace_id,id,event_id,route_id,destination_id,revision,delivery_id,disposition,at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, ev.WorkspaceID, ids.New(), ev.ID, delivery.RouteID, delivery.DestinationID, g.Revision, nullable(id), disposition, at)
	if err == nil && disposition == "admitted" && g.Policy.Mode == "batch" {
		err = closeGatewayGroup(ctx, tx, ev.WorkspaceID, id)
	}
	return disposition == "admitted", err
}

func setGatewayDeliveryPolicy(ctx context.Context, q DBTX, ws, id, route string, g *GatewayAdmission) error {
	partition := ""
	if g.Policy.Ordered {
		partition = g.Key
	}
	_, err := q.Exec(ctx, `UPDATE deliveries SET gateway_route_id=$3,gateway_partition=$4,
		gateway_seq=nextval('gateway_admission_seq'),gateway_priority=$5 WHERE workspace_id=$1 AND id=$2`,
		ws, id, route, nullable(partition), g.Policy.Priority)
	return err
}

type gatewayGroup struct {
	ID, Mode, KeyHash string
	Revision          int64
	MemberCount       int
	MemberLimit       int
	WindowStart       time.Time
	WindowEnd         time.Time
	ClosedAt          *time.Time
}

func (s *Store) joinGatewayGroup(ctx context.Context, tx pgx.Tx, ev *EventRow, d NewDelivery, at time.Time) (string, string, error) {
	g := d.Gateway
	width := time.Duration(g.Policy.WindowSeconds) * time.Second
	start := ev.ReceivedAt.Truncate(width)
	current, err := queryOne[gatewayGroup](ctx, tx, `SELECT id,closed_at,member_count,member_limit
		FROM gateway_groups WHERE (workspace_id,route_id,destination_id,revision,key_hash,window_start)=($1,$2,$3,$4,$5,$6)
		AND (mode='count' OR closed_at IS NULL)`, ev.WorkspaceID, d.RouteID, d.DestinationID, g.Revision, g.Key, start)
	if errors.Is(err, ErrNotFound) {
		limit := g.Policy.BatchSize
		if g.Policy.Mode == "count" {
			limit = 4096
		}
		next := start.Add(width)
		deadline := minTime(next.Add(d.DeadlineAt.Sub(ev.ReceivedAt)), at.Add(23*time.Hour))
		if err := s.insertAutomationDelivery(ctx, tx, ev.WorkspaceID, d.ID, d.DestinationID, *d.DestinationVersion, "gateway", d.MaxAttempts, next, deadline, nil); err != nil {
			return "", "", err
		}
		if err := setGatewayDeliveryPolicy(ctx, tx, ev.WorkspaceID, d.ID, *d.RouteID, g); err != nil {
			return "", "", err
		}
		_, err = tx.Exec(ctx, `INSERT INTO gateway_groups(workspace_id,id,route_id,destination_id,revision,key_hash,mode,window_start,window_end,receiver_dedup,member_limit,member_count)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,1)`, ev.WorkspaceID, d.ID, d.RouteID, d.DestinationID, g.Revision, g.Key, g.Policy.Mode, start, next, g.Policy.ReceiverDedup, limit)
		return d.ID, "admitted", err
	}
	if err != nil {
		return "", "", err
	}
	if current.ClosedAt != nil {
		return current.ID, "late_after_close", nil
	}
	if current.MemberCount == current.MemberLimit {
		return "", "", ErrGatewayCapacity
	}
	_, err = tx.Exec(ctx, "UPDATE gateway_groups SET member_count=member_count+1 WHERE workspace_id=$1 AND id=$2", ev.WorkspaceID, current.ID)
	return current.ID, "admitted", err
}

func (s *Store) insertAutomationDelivery(ctx context.Context, q DBTX, ws, id, dest string, revision int64, owner string, attempts int, due, deadline time.Time, body []byte) error {
	generation, err := currentExecutionGeneration(ctx, q)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `INSERT INTO deliveries(workspace_id,id,destination_id,destination_version,trigger,status,max_attempts,
		next_attempt_at,deadline_at,body_override,automation_generation) VALUES($1,$2,$3,$4,$5,'pending',$6,$7,$8,$9,$10)`,
		ws, id, dest, revision, owner, attempts, due, deadline, body, generation)
	return mapErr(err)
}

func (s *Store) FlushGateway(ctx context.Context) error {
	owners, err := queryAll[struct{ WorkspaceID, ID string }](ctx, s.DB(ctx), `SELECT workspace_id,id FROM gateway_groups
		WHERE closed_at IS NULL AND coalesce(flush_after,'-infinity')<=clock_timestamp()
		  AND (window_end<=clock_timestamp() OR (mode='batch' AND member_count=member_limit))
		ORDER BY window_end,id LIMIT 64`)
	if err != nil {
		return err
	}
	var failures []error
	for _, owner := range owners {
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := s.Tx(attempt, func(tx pgx.Tx) error {
			if err := s.checkExecution(attempt, tx); err != nil {
				return err
			}
			var locked bool
			if err := tx.QueryRow(attempt, "SELECT pg_try_advisory_xact_lock(762453,hashtext($1))", owner.WorkspaceID).Scan(&locked); err != nil || !locked {
				return err
			}
			return closeGatewayGroup(attempt, tx, owner.WorkspaceID, owner.ID)
		})
		cancel()
		if err != nil {
			backoff, cancel := context.WithTimeout(ctx, time.Second)
			_, backoffErr := s.DB(backoff).Exec(backoff, `WITH due AS (
				SELECT id FROM gateway_groups WHERE workspace_id=$1 AND id=$2 AND closed_at IS NULL FOR NO KEY UPDATE SKIP LOCKED
			) UPDATE gateway_groups g SET flush_after=clock_timestamp()+interval '5 seconds' FROM due
			WHERE g.workspace_id=$1 AND g.id=due.id`, owner.WorkspaceID, owner.ID)
			cancel()
			failures = append(failures, err, backoffErr)
		}
	}
	return errors.Join(failures...)
}

func closeGatewayGroup(ctx context.Context, tx pgx.Tx, ws, id string) error {
	g, err := queryOne[gatewayGroup](ctx, tx, `SELECT id,mode,key_hash,revision,window_start,window_end,member_count,member_limit
		FROM gateway_groups WHERE workspace_id=$1 AND id=$2 AND closed_at IS NULL
		AND (window_end<=clock_timestamp() OR (mode='batch' AND member_count=member_limit)) FOR UPDATE`, ws, id)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var live bool
	err = tx.QueryRow(ctx, `SELECT status='pending' AND deadline_at>clock_timestamp()
		FROM deliveries WHERE workspace_id=$1 AND id=$2 FOR NO KEY UPDATE`, ws, id).Scan(&live)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if !live {
		return finishGatewayGroup(ctx, tx, ws, id, "delivery_expired")
	}
	wire := struct {
		ID          string    `json:"id"`
		Mode        string    `json:"mode"`
		KeyDigest   string    `json:"key_digest,omitempty"`
		Revision    int64     `json:"revision"`
		WindowStart time.Time `json:"window_start"`
		WindowEnd   time.Time `json:"window_end"`
		Count       int       `json:"count"`
		EventIDs    []string  `json:"event_ids,omitempty"`
	}{g.ID, g.Mode, g.KeyHash, g.Revision, g.WindowStart, g.WindowEnd, g.MemberCount, nil}
	if g.Mode == "batch" {
		rows, err := tx.Query(ctx, `SELECT event_id::text FROM gateway_dispositions
			WHERE workspace_id=$1 AND delivery_id=$2 AND disposition='admitted' ORDER BY id`, ws, id)
		if err != nil {
			return err
		}
		wire.EventIDs, err = pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		if len(wire.EventIDs) != g.MemberCount {
			return finishGatewayGroup(ctx, tx, ws, id, "evidence_unavailable")
		}
	}
	if g.Mode == "count" {
		var members int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM gateway_dispositions WHERE workspace_id=$1 AND delivery_id=$2
			AND disposition='admitted'`, ws, id).Scan(&members); err != nil {
			return err
		}
		if members != g.MemberCount {
			return finishGatewayGroup(ctx, tx, ws, id, "evidence_unavailable")
		}
	}

	body, err := json.Marshal(wire)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE deliveries SET body_override=$3,next_attempt_at=clock_timestamp()
		WHERE workspace_id=$1 AND id=$2 AND status='pending'`, ws, id, body); err != nil {
		return err
	}
	return finishGatewayGroup(ctx, tx, ws, id, "")
}

func finishGatewayGroup(ctx context.Context, tx pgx.Tx, ws, id, failure string) error {
	if failure != "" {
		if _, err := tx.Exec(ctx, `UPDATE deliveries SET status='dead',completed_at=clock_timestamp(),updated_at=clock_timestamp(),
			last_error_kind=$3,body_override=NULL WHERE workspace_id=$1 AND id=$2 AND status='pending'`, ws, id, failure); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, "UPDATE gateway_groups SET closed_at=clock_timestamp() WHERE workspace_id=$1 AND id=$2", ws, id)
	return err
}

func (s *Store) GatewayDispositions(ctx context.Context, ws, route, event string, p PageParams) (api.Page[api.GatewayDisposition], error) {
	rows, err := queryAll[api.GatewayDisposition](ctx, s.DB(ctx), `SELECT m.id,m.event_id,m.route_id,m.destination_id,m.revision,m.delivery_id,
		m.disposition,m.at,CASE WHEN h.delivery_id IS NOT NULL THEN 'held' ELSE coalesce(d.status,'') END AS delivery_state
		FROM gateway_dispositions m LEFT JOIN deliveries d ON (d.workspace_id,d.id)=(m.workspace_id,m.delivery_id)
		LEFT JOIN delivery_upgrade_holds h ON (h.workspace_id,h.delivery_id)=(m.workspace_id,m.delivery_id) AND h.settled_at IS NULL
			AND h.gateway_partition IS NOT NULL AND h.settled_at IS NULL
		WHERE m.workspace_id=$1 AND ($2::uuid IS NULL OR m.id<$2) AND ($3::uuid IS NULL OR m.route_id=$3)
		AND ($4::uuid IS NULL OR m.event_id=$4) ORDER BY m.id DESC LIMIT $5`, ws, nullable(p.Cursor), nullable(route), nullable(event), p.limit()+1)
	return page(rows, p.limit(), func(d api.GatewayDisposition) string { return d.ID }), err
}

func (s *Store) GatewayHolds(ctx context.Context, ws, route string, p PageParams) (api.Page[api.GatewayHold], error) {
	rows, err := queryAll[api.GatewayHold](ctx, s.DB(ctx), `SELECT id,route_id,destination_id,recorded_at,purged_at FROM (
		SELECT d.id,d.gateway_route_id AS route_id,d.destination_id,d.updated_at AS recorded_at,NULL::timestamptz AS purged_at
		FROM deliveries d WHERE d.workspace_id=$1 AND d.status='held' AND (d.trigger='gateway' OR d.gateway_partition IS NOT NULL)
		AND ($2::uuid IS NULL OR d.gateway_route_id=$2) AND ($3::uuid IS NULL OR d.id<$3)
		UNION ALL
		SELECT h.delivery_id,h.gateway_route_id,h.gateway_destination_id,h.held_at,h.purged_at
		FROM delivery_upgrade_holds h WHERE h.workspace_id=$1 AND h.gateway_partition IS NOT NULL AND h.settled_at IS NULL
		AND h.purged_at IS NOT NULL AND ($2::uuid IS NULL OR h.gateway_route_id=$2) AND ($3::uuid IS NULL OR h.delivery_id<$3)
	) holds ORDER BY id DESC LIMIT $4`, ws, nullable(route), nullable(p.Cursor), p.limit()+1)
	return page(rows, p.limit(), func(h api.GatewayHold) string { return h.ID }), err
}

func (s *Store) SkipGatewayHold(ctx context.Context, ws, id string) error {
	tag, err := s.DB(ctx).Exec(ctx, `UPDATE deliveries SET status='cancelled',completed_at=clock_timestamp(),
		updated_at=clock_timestamp(),last_error_kind='operator_skip',body_override=NULL
		WHERE workspace_id=$1 AND id=$2 AND (trigger='gateway' OR gateway_partition IS NOT NULL) AND status='held'`, ws, id)
	if err != nil || tag.RowsAffected() != 0 {
		return err
	}
	return affected(s.DB(ctx).Exec(ctx, `UPDATE delivery_upgrade_holds SET settled_at=clock_timestamp()
		WHERE workspace_id=$1 AND delivery_id=$2 AND purged_at IS NOT NULL AND settled_at IS NULL AND gateway_partition IS NOT NULL`, ws, id))
}

var ErrOrderedWriteStopped = errors.New("the ordered delivery can no longer send")

// GuardOrderedWrite takes the same delivery lock as cancellation and reaping.
// Hold it until the transport reports its write boundary.
func (s *Store) GuardOrderedWrite(ctx context.Context, c *ClaimedDelivery, worker, target, method string, local bool) error {
	q := s.DB(ctx)
	if err := s.checkExecution(ctx, q); err != nil {
		return err
	}
	var bound, proof string
	err := q.QueryRow(ctx, `SELECT url,verification_method FROM destinations
		WHERE workspace_id=$1 AND id=$2 AND dispatch_version=$3 AND NOT paused AND archived_at IS NULL
		AND ($4=(verification_method='local_enrollment')) AND verification_method<>'operator_test'
		AND ((NOT $5 AND NOT $4 AND verification_method IN ('','not_required','built_in_sink')) OR
			destination_proven(verified_at,verification_method,proof_revision,dispatch_version,operator_proof_expires_at)) FOR SHARE`,
		c.WorkspaceID, c.Dest.ID, c.Dest.DispatchVersion, local, s.requireVerified).Scan(&bound, &proof)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrOrderedWriteStopped
	}
	if err != nil {
		return err
	}
	if !destinationResourceAllows(bound, proof, target, method) {
		return ErrOrderedWriteStopped
	}
	var ready int
	err = q.QueryRow(ctx, `SELECT 1 FROM deliveries d JOIN delivery_attempts a ON (a.workspace_id,a.delivery_id)=(d.workspace_id,d.id)
		JOIN events e ON (e.workspace_id,e.id)=(d.workspace_id,d.event_id)
		WHERE (d.workspace_id,d.id) = ($1,$2) AND d.status='running' AND NOT d.ordered_cancel_requested
		AND d.gateway_partition IS NOT NULL AND d.lease_owner=$3 AND d.attempt_count=$4 AND d.destination_version=$6
		AND capture_actor_current(e.workspace_id,e.initiating_actor_kind,e.initiating_actor_id,
			CASE coalesce(e.execution_root_origin,e.origin) WHEN 'test' THEN 'tests:write' ELSE 'events:write' END)
		AND a.id=$5 AND a.transmission_reserved_at IS NOT NULL AND a.status='running'
		AND d.lease_expires_at>clock_timestamp() AND a.lease_expires_at>clock_timestamp()
		FOR NO KEY UPDATE OF d FOR SHARE OF a`, c.WorkspaceID, c.ID, worker, c.Attempt, c.AttemptID, c.Dest.DispatchVersion).Scan(&ready)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrOrderedWriteStopped
	}
	return err
}

func (s *Store) automationAuthority(ctx context.Context, tx DBTX, c *ClaimedDelivery, charge bool) error {
	var allowed bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM deliveries d JOIN workspaces w ON w.id=d.workspace_id CROSS JOIN execution_cutover cut
		WHERE (d.workspace_id,d.id)=($1,$2) AND d.status='running' AND d.attempt_count=$3
		  AND d.automation_generation=coalesce(cut.generation,cut.bootstrap_generation)
		  AND coalesce(w.expires_at,'infinity')>clock_timestamp() AND d.deadline_at>clock_timestamp()
		  AND (d.trigger<>'gateway' OR EXISTS(SELECT FROM gateway_groups g JOIN routes r ON (g.workspace_id,g.route_id)=(r.workspace_id,r.id)
		      WHERE (g.workspace_id,g.id)=(d.workspace_id,d.id) AND g.closed_at IS NOT NULL AND r.enabled
		      AND (d.attempt_count=1 OR NOT g.receiver_dedup OR r.gateway->>'receiver_dedup'='true')
		      AND EXISTS(SELECT FROM route_destinations rd WHERE (rd.workspace_id,rd.route_id,rd.destination_id)=
		          (g.workspace_id,g.route_id,g.destination_id))
		      FOR SHARE OF r)) FOR SHARE OF w)`, c.WorkspaceID, c.ID, c.Attempt).Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		return ErrExecutionApproval
	}
	if c.Trigger == "workflow" {
		return s.workflowDeliveryAuthority(ctx, tx, c, charge)
	}
	if !charge {
		return nil
	}
	var members, charged int
	err := tx.QueryRow(ctx, `WITH group_members AS MATERIALIZED (
		SELECT event_id FROM gateway_dispositions WHERE workspace_id=$1 AND delivery_id=$2 AND disposition='admitted'
	), reserved AS (
		INSERT INTO execution_roots AS r(workspace_id,root_event_id,transmissions,allowance)
		SELECT w.id,m.event_id,1,w.outbound_root_limit FROM group_members m JOIN workspaces w ON w.id=$1 ORDER BY m.event_id
		ON CONFLICT(workspace_id,root_event_id) DO UPDATE SET transmissions=r.transmissions+1
		WHERE r.transmissions<least(r.allowance,EXCLUDED.allowance) RETURNING 1
	)
	SELECT g.member_count,(SELECT count(*) FROM reserved) FROM gateway_groups g WHERE (g.workspace_id,g.id)=($1,$2)`,
		c.WorkspaceID, c.ID).Scan(&members, &charged)
	if err != nil {
		return err
	}
	if members != charged {
		return ErrRootBudget
	}
	return s.InsertAudit(ctx, tx, AuditRecord{WorkspaceID: c.WorkspaceID, ActorType: "system",
		Action: "gateway.dispatch", TargetType: "delivery", TargetID: c.ID, Detail: map[string]any{"attempt": c.Attempt, "member_count": members}})
}

func (s *Store) GuardAutomationWrite(ctx context.Context, c *ClaimedDelivery, worker string) error {
	q := s.DB(ctx)
	if err := s.checkExecution(ctx, q); err != nil {
		return err
	}
	var ready bool
	err := q.QueryRow(ctx, `SELECT EXISTS(SELECT FROM destinations d JOIN deliveries x
		ON (x.workspace_id,x.destination_id)=(d.workspace_id,d.id)
		JOIN delivery_attempts a ON (a.workspace_id,a.delivery_id)=(x.workspace_id,x.id)
		WHERE (x.workspace_id,x.id)=($1,$2) AND x.status='running' AND x.lease_owner=$3 AND x.attempt_count=$4
		AND a.id=$5 AND a.status='running' AND a.transmission_reserved_at IS NOT NULL
		AND a.lease_expires_at>clock_timestamp() AND d.url=$6 AND NOT d.paused AND d.archived_at IS NULL
		AND d.dispatch_version=$7 AND x.destination_version=$7
		AND (x.trigger<>'workflow' OR (d.auth_type='none' AND position('?' in d.url)=0)) AND d.verification_method NOT IN ('local_enrollment','operator_test')
		AND destination_proven(d.verified_at,d.verification_method,d.proof_revision,d.dispatch_version,d.operator_proof_expires_at)
		FOR SHARE OF d,x,a)`, c.WorkspaceID, c.ID, worker, c.Attempt, c.AttemptID, c.Dest.URL, c.Dest.DispatchVersion).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return ErrDestinationBinding
	}
	return s.automationAuthority(ctx, q, c, false)
}

func (s *Store) GatewayGroups(ctx context.Context, ws, route string, p PageParams) (api.Page[api.GatewayGroup], error) {
	rows, err := queryAll[api.GatewayGroup](ctx, s.DB(ctx), `SELECT g.id,g.route_id,g.destination_id,g.revision,g.mode,g.member_count,
		g.window_start,g.window_end,g.closed_at,CASE WHEN d.status='pending' AND g.closed_at IS NULL THEN 'collecting'
			ELSE coalesce(d.status,'expired') END AS status,coalesce(d.attempt_count,0) AS attempt_count
		FROM gateway_groups g LEFT JOIN deliveries d ON (d.workspace_id,d.id)=(g.workspace_id,g.id)
		WHERE g.workspace_id=$1 AND ($2::uuid IS NULL OR g.id<$2) AND ($3::uuid IS NULL OR g.route_id=$3)
		ORDER BY g.id DESC LIMIT $4`, ws, nullable(p.Cursor), nullable(route), p.limit()+1)
	return page(rows, p.limit(), func(row api.GatewayGroup) string { return row.ID }), err
}
