package store

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

type EffectOperation struct {
	ID      string `json:"id" format:"uuid"`
	Outcome string `json:"outcome" enum:"pending,protected,held,cancelled"`
}

var ErrEffectUnavailable = errors.New("non-event execution is unavailable until cutover")
var ErrEffectKeyConflict = errors.New("effect key is bound to a different request")

func (s *Store) GetProfileEffect(ctx context.Context, start StartIdentity) (*EffectOperation, error) {
	rec, err := s.LookupStart(ctx, start)
	if err != nil || rec == nil {
		return nil, err
	}
	if rec.EffectID == nil || !bytes.Equal(rec.RequestHash, start.RequestHash) {
		return nil, ErrEffectKeyConflict
	}
	return s.profileEffectByID(ctx, start.WorkspaceID, start.Actor, *rec.EffectID)
}

func (s *Store) RequireEffect(ctx context.Context, ws, id string) error {
	var exists bool
	err := s.DB(ctx).QueryRow(ctx, `SELECT EXISTS(SELECT FROM deliveries WHERE workspace_id=$1 AND id=$2 AND connector_id IS NULL AND trigger IN ('effect','synchronous')) OR EXISTS(SELECT FROM delivery_upgrade_holds WHERE workspace_id=$1 AND delivery_id=$2 AND settled_at IS NULL)`, ws, id).Scan(&exists)
	if err == nil && !exists {
		return ErrNotFound
	}
	return err
}

func (s *Store) profileEffectByID(ctx context.Context, ws, actor, id string) (*EffectOperation, error) {
	return queryOne[EffectOperation](ctx, s.DB(ctx), `SELECT d.id,CASE CASE WHEN status='pending' AND effect_retry_until IS NOT NULL
		AND (effect_retry_until<=clock_timestamp() OR deadline_at<=clock_timestamp()) THEN 'held' ELSE status END
		WHEN 'held' THEN 'held' WHEN 'succeeded' THEN 'protected' WHEN 'dead' THEN 'protected'
		WHEN 'pending' THEN 'pending' WHEN 'running' THEN 'pending' ELSE 'cancelled' END AS outcome
		FROM deliveries d,execution_cutover c WHERE workspace_id=$1 AND effect_actor=$2 AND id=$3 AND trigger='effect'
		AND effect_generation=CASE c.phase WHEN 'legacy' THEN c.bootstrap_generation WHEN 'active' THEN c.generation END`, ws, actor, id)
}

func (s *Store) CreateProfileEffect(ctx context.Context, start StartIdentity, d *api.Destination, profile string, revision int64) (*EffectOperation, bool, error) {
	tx, ok := s.DB(ctx).(pgx.Tx)
	if !ok {
		return nil, false, errors.New("effect creation requires an atomic business transaction")
	}
	gen, existing, err := s.BeginIdempotent(ctx, start)
	if err != nil {
		return nil, false, err
	}
	if existing != nil {
		op, err := s.GetProfileEffect(ctx, start)
		return op, false, err
	}
	var execution *string
	if err = tx.QueryRow(ctx, `SELECT CASE phase WHEN 'legacy' THEN bootstrap_generation WHEN 'active' THEN generation END
		FROM execution_cutover FOR SHARE`).Scan(&execution); err != nil {
		return nil, false, err
	}
	if execution == nil {
		return nil, false, ErrEffectUnavailable
	}
	id := ids.New()
	if _, err = tx.Exec(ctx, `INSERT INTO deliveries(id,workspace_id,destination_id,destination_version,trigger,status,
		max_attempts,next_attempt_at,deadline_at,effect_profile_id,effect_revision,effect_actor,effect_generation,execution_approval)
		VALUES($1,$2,$3,$4,'effect','pending',5,now(),now()+interval '1 day',$5,$6,$7,$8,$9)`,
		id, start.WorkspaceID, d.ID, d.DispatchVersion, profile, revision, start.Actor, *execution, executionApproval(ctx)); err != nil {
		return nil, false, err
	}
	if err = s.LinkEffectStart(ctx, start, gen, id); err != nil {
		return nil, false, err
	}
	return &EffectOperation{ID: id, Outcome: "pending"}, true, nil
}

func (s *Store) ClaimProfileEffect(ctx context.Context, ws, actor, id string, d *api.Destination, profile string, revision int64, worker string) (*ClaimedDelivery, error) {
	var claimed *ClaimedDelivery
	err := s.Atomic(ctx, func(ctx context.Context) error {
		tx := s.DB(ctx)
		var allowed bool
		err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM deliveries d,execution_cutover c
			WHERE workspace_id=$1 AND effect_actor=$2 AND id=$3 AND destination_id=$4 AND effect_profile_id=$5
				AND effect_revision=$6 AND trigger='effect' AND deadline_at>clock_timestamp()
				AND effect_generation=CASE c.phase WHEN 'legacy' THEN c.bootstrap_generation WHEN 'active' THEN c.generation END)`,
			ws, actor, id, d.ID, profile, revision).Scan(&allowed)
		if err != nil {
			return err
		}
		if !allowed {
			return ErrNotFound
		}
		claims, err := s.claimForDestination(ctx, d.ID, worker, 1, 10*time.Second, id)
		if err == nil && len(claims) == 1 {
			claimed = &claims[0]
		}
		return err
	})
	return claimed, err
}

// EffectReceipt identifies evidence observed by the external, trusted receiver.
// It conveys a disposition and carries no captured receiver bytes.
type EffectReceipt struct {
	EffectID       string                 `json:"effect_id"`
	WorkspaceID    string                 `json:"workspace_id"`
	TransmissionID string                 `json:"transmission_id"`
	Generation     string                 `json:"generation"`
	Action         string                 `json:"action"`
	Disposition    string                 `json:"disposition"`
	ExpiresAt      time.Time              `json:"expires_at"`
	Deduplication  *ReceiverDeduplication `json:"deduplication,omitempty"`
}

// ReceiverDeduplication attests that the receiver applies the server effect ID
// at the bound target across both the original and authorized transmission.
type ReceiverDeduplication struct {
	DestinationID       string `json:"destination_id"`
	DestinationRevision int64  `json:"destination_revision"`
	URL                 string `json:"url"`
	EffectKey           string `json:"effect_key"`
}

func (s *Store) ReconcileProfileEffect(ctx context.Context, receipt EffectReceipt) (*EffectOperation, error) {
	tx, ok := s.DB(ctx).(pgx.Tx)
	if !ok {
		return nil, errors.New("reconciliation requires a committed audit transaction")
	}
	if err := s.checkExecution(ctx, tx); err != nil {
		return nil, err
	}
	status, outcome := "succeeded", "protected"
	var retry *ReceiverDeduplication
	switch receipt.Disposition {
	case "no_effect":
		status, outcome = "cancelled", "cancelled"
	case "applied":
	case "authorize_retry":
		retry = receipt.Deduplication
		if retry == nil || retry.EffectKey != receipt.EffectID || !ids.Valid(retry.DestinationID) || retry.DestinationRevision < 1 {
			return nil, ErrConflict
		}
		status, outcome = "pending", "pending"
	default:
		return nil, ErrConflict
	}
	if receipt.Action == "delivery.upgrade" {
		if retry != nil {
			return nil, ErrConflict
		}
		return settleUpgradeHold(ctx, tx, receipt, status, outcome)
	}
	if receipt.Action == "alert.send" && retry != nil {
		return nil, ErrConflict
	}
	var destID, target string
	var revision int64
	if retry != nil {
		destID, target, revision = retry.DestinationID, retry.URL, retry.DestinationRevision
	}
	var trigger string
	err := tx.QueryRow(ctx, `UPDATE deliveries d SET status=$5,completed_at=CASE WHEN $5<>'pending' THEN clock_timestamp() END,
		next_attempt_at=clock_timestamp(),updated_at=clock_timestamp(),effect_retry_until=CASE WHEN $5='pending' THEN $6::timestamptz END,
		last_error='',last_error_kind='' WHERE d.workspace_id=$1 AND d.id=$2 AND d.connector_id IS NULL AND ((d.effect_generation=$3 AND d.trigger='effect' AND $10='destination.test') OR
            (d.trigger='synchronous' AND d.synchronous_action=$10 AND $5<>'pending'
             AND $3=d.synchronous_generation))
		AND (d.status='held' OR (d.status='pending' AND d.effect_retry_until IS NOT NULL
			AND (d.effect_retry_until<=clock_timestamp() OR d.deadline_at<=clock_timestamp())))
		AND clock_timestamp()<$6 AND $6<=clock_timestamp()+interval '15 minutes'
		AND $4=(SELECT a.id FROM delivery_attempts a WHERE a.workspace_id=$1 AND a.delivery_id=d.id AND a.transmission_reserved_at IS NOT NULL ORDER BY a.attempt DESC LIMIT 1)
		AND ($5<>'pending' OR (d.deadline_at>clock_timestamp() AND d.attempt_count<d.max_attempts AND d.destination_id=$7
			AND d.destination_version=$8 AND EXISTS(SELECT FROM destinations dest WHERE (dest.workspace_id,dest.id)=(d.workspace_id,d.destination_id)
			AND dest.dispatch_version=$8 AND dest.url=$9 AND NOT dest.paused AND dest.archived_at IS NULL
			AND destination_proven(dest.verified_at,dest.verification_method,dest.proof_revision,dest.dispatch_version,dest.operator_proof_expires_at))))
		RETURNING d.trigger`,
		receipt.WorkspaceID, receipt.EffectID, receipt.Generation, receipt.TransmissionID, status, receipt.ExpiresAt,
		nullable(destID), revision, target, receipt.Action).Scan(&trigger)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrConflict
	}
	if err != nil {
		return nil, err
	}
	if receipt.Action == "alert.send" {
		if _, err := tx.Exec(ctx, `UPDATE alert_firings SET outcome=CASE WHEN $3='succeeded' THEN 'sent' ELSE 'blocked' END
            WHERE workspace_id=$1 AND id=$2`, receipt.WorkspaceID, receipt.EffectID, status); err != nil {
			return nil, err
		}
	} else if trigger == "synchronous" {
		if err := retireImplicitSynchronousStart(ctx, tx, receipt.WorkspaceID, receipt.EffectID); err != nil {
			return nil, err
		}
	}
	return &EffectOperation{ID: receipt.EffectID, Outcome: outcome}, nil
}

func settleUpgradeHold(ctx context.Context, tx pgx.Tx, r EffectReceipt, status, outcome string) (*EffectOperation, error) {
	var delivery string
	err := tx.QueryRow(ctx, `SELECT d.id FROM deliveries d JOIN delivery_upgrade_holds h
        ON (h.workspace_id,h.delivery_id)=(d.workspace_id,d.id)
        WHERE d.workspace_id=$1 AND d.id=$2 AND d.event_id IS NOT NULL AND h.generation=$3
          AND $4=(SELECT id FROM delivery_attempts WHERE workspace_id=$1 AND delivery_id=d.id
            AND (transmission_reserved_at IS NOT NULL OR request_method<>'' OR status='lost')
            ORDER BY attempt DESC LIMIT 1)
          AND clock_timestamp()<$5 AND $5<=clock_timestamp()+interval '15 minutes'
        FOR NO KEY UPDATE OF d FOR UPDATE OF h`, r.WorkspaceID, r.EffectID, r.Generation, r.TransmissionID, r.ExpiresAt).Scan(&delivery)
	if errors.Is(err, pgx.ErrNoRows) {
		tag, err := tx.Exec(ctx, `UPDATE delivery_upgrade_holds SET settled_at=clock_timestamp()
			WHERE workspace_id=$1 AND delivery_id=$2 AND generation=$3 AND transmission_id=$4
			  AND purged_at IS NOT NULL AND settled_at IS NULL AND clock_timestamp()<$5 AND $5<=clock_timestamp()+interval '15 minutes'`,
			r.WorkspaceID, r.EffectID, r.Generation, r.TransmissionID, r.ExpiresAt)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 0 {
			return nil, ErrConflict
		}
		return &EffectOperation{ID: r.EffectID, Outcome: outcome}, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM delivery_upgrade_holds WHERE delivery_id=$1`, delivery); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(ctx, `UPDATE deliveries SET status=$2,lease_owner=NULL,lease_expires_at=NULL,
        completed_at=clock_timestamp(),updated_at=clock_timestamp(),last_status_code=NULL,last_error='',last_error_kind=''
        WHERE id=$1`, delivery, status); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(ctx, `UPDATE delivery_attempts SET status='lost',lease_expires_at=clock_timestamp(),
        finished_at=coalesce(finished_at,clock_timestamp()),will_retry=FALSE
        WHERE workspace_id=$1 AND delivery_id=$2 AND status='running'`, r.WorkspaceID, delivery); err != nil {
		return nil, err
	}
	// A following capture purge can remove the terminal delivery. Keep the
	// start binding for the full post-settlement window without replay bytes.
	if _, err := tx.Exec(ctx, `UPDATE idempotency_keys k SET finished_at=clock_timestamp(),response=NULL
		FROM deliveries d JOIN events e ON (e.workspace_id,e.id)=(d.workspace_id,d.event_id)
		WHERE d.workspace_id=$1 AND d.id=$2 AND k.workspace_id=d.workspace_id
		AND (k.capture_event_id=coalesce(e.execution_root_id,e.id) OR k.replay_id=d.replay_id)`,
		r.WorkspaceID, delivery); err != nil {
		return nil, err
	}
	return &EffectOperation{ID: delivery, Outcome: outcome}, nil
}

// EffectDiagnostic excludes response bodies, headers and arbitrary receiver
// text. Callers must commit the disclosure audit before returning it.
type EffectDiagnostic struct {
	HTTPStatus int    `json:"http_status"`
	Result     string `json:"result" enum:"accepted,authentication_rejected,receiver_error"`
}

func (s *Store) ProfileEffectDiagnostic(ctx context.Context, ws, id string) (*EffectDiagnostic, error) {
	return queryOne[EffectDiagnostic](ctx, s.DB(ctx), `SELECT a.protected_response_status AS http_status,
        CASE WHEN a.protected_response_status BETWEEN 200 AND 299 THEN 'accepted'
             WHEN a.protected_response_status IN (401,403) THEN 'authentication_rejected'
             ELSE 'receiver_error' END AS result
        FROM deliveries d JOIN delivery_attempts a ON (a.workspace_id,a.delivery_id,a.id)=(d.workspace_id,d.id,d.settled_attempt_id)
        WHERE d.workspace_id=$1 AND d.id=$2 AND d.trigger='effect'
          AND a.transmission_reserved_at IS NOT NULL AND a.transmission_protected
          AND a.protected_response_status IS NOT NULL AND a.finished_at>clock_timestamp()-interval '24 hours'`, ws, id)
}
