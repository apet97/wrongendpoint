package store

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/redact"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/pkg/api"
)

// Destination health has no stable link to the originating attempt and may
// outlive its event. Only closed, server-generated messages belong in either
// summary. The detail view evaluates free-form diagnostics with the attempt.
var httpDiagnostic = regexp.MustCompile(`^the destination responded with HTTP [1-5][0-9]{2}( \(the (maximum number of attempts was reached|failure is not retryable under the retry policy|next retry would be after the maximum delivery age)\))?$`)

func summaryDiagnostic(message string) string {
	switch message {
	case "", "cancelled by user", "the destination was archived", "the worker stopped before recording the outcome of the attempt":
		return message
	}
	if httpDiagnostic.MatchString(message) {
		return message
	}
	return api.SensitiveValueMask
}

const deliveryCols = `dl.id, dl.event_id, dl.destination_id, ds.name AS destination_name, dl.route_id, dl.replay_id, dl.source_delivery_id,
	dl.trigger, (dl.sequence_replay_item IS NOT NULL) AS is_sequence, CASE WHEN h.delivery_id IS NOT NULL THEN 'held' ELSE dl.status END AS status, dl.attempt_count, dl.max_attempts, dl.next_attempt_at, dl.deadline_at, CASE WHEN a.transmission_protected IS FALSE AND a.transmission_reserved_at IS NOT NULL THEN dl.last_status_code END AS last_status_code,
    CASE WHEN dl.last_status_code IS NOT NULL AND (a.transmission_protected IS DISTINCT FROM FALSE OR a.transmission_reserved_at IS NULL)
        THEN CASE WHEN dl.last_error<>'' THEN '••••••••' ELSE '' END ELSE dl.last_error END AS last_error,
	dl.last_error_kind, dl.manual_retries,dl.release_original, (dl.gateway_partition IS NOT NULL) AS gateway_ordered, dl.ordered_cancel_requested AS cancel_requested, (dl.request_override IS NOT NULL) AS modified, dl.created_at, dl.updated_at, dl.completed_at`

const deliveryFrom = ` FROM deliveries dl JOIN destinations ds ON ds.id = dl.destination_id
    LEFT JOIN delivery_upgrade_holds h ON (h.workspace_id,h.delivery_id)=(dl.workspace_id,dl.id) AND h.settled_at IS NULL
    LEFT JOIN delivery_attempts a ON (a.workspace_id,a.delivery_id,a.id)=(dl.workspace_id,dl.id,dl.settled_attempt_id)
        AND sequence_capture_visible(dl.workspace_id,dl.event_id) `

type DeliveryFilter struct {
	Status        string
	DestinationID string
	EventID       string
	RouteID       string
	ReplayID      string
	EndpointID    string
}

func (s *Store) ListDeliveries(ctx context.Context, ws string, f DeliveryFilter, p PageParams) (api.Page[api.Delivery], error) {
	limit := p.limit()
	rows, err := queryAll[api.Delivery](ctx, s.Pool, `SELECT `+deliveryCols+deliveryFrom+`
		WHERE dl.workspace_id = $1 AND dl.event_id IS NOT NULL AND ($2::uuid IS NULL OR dl.id < $2)
		AND ($3 = '' OR ($3='held' AND h.delivery_id IS NOT NULL) OR (h.delivery_id IS NULL AND dl.status=$3))
		AND ($4::uuid IS NULL OR dl.destination_id = $4)
		AND ($5::uuid IS NULL OR dl.event_id = $5)
		AND ($6::uuid IS NULL OR dl.route_id = $6)
		AND ($7::uuid IS NULL OR dl.replay_id = $7)
		AND ($8::uuid IS NULL OR EXISTS (SELECT 1 FROM events ev WHERE ev.id = dl.event_id AND ev.endpoint_id = $8))
		ORDER BY dl.id DESC LIMIT $9`,
		ws, nullable(p.Cursor), f.Status, nullable(f.DestinationID), nullable(f.EventID), nullable(f.RouteID), nullable(f.ReplayID),
		nullable(f.EndpointID), limit+1)
	if err != nil {
		return api.Page[api.Delivery]{}, err
	}
	for i := range rows {
		rows[i].LastError = summaryDiagnostic(rows[i].LastError)
	}
	return page(rows, limit, func(d api.Delivery) string { return d.ID }), nil
}

func (s *Store) GetDelivery(ctx context.Context, ws, id string) (*api.Delivery, error) {
	d, err := queryOne[api.Delivery](ctx, s.DB(ctx), `SELECT `+deliveryCols+deliveryFrom+` WHERE dl.workspace_id = $1 AND dl.id = $2 AND dl.event_id IS NOT NULL`, ws, id)
	if err == nil {
		d.LastError = summaryDiagnostic(d.LastError)
	}
	return d, err
}

func (s *Store) RecentAttemptEvidence(ctx context.Context, ws, id string, limit int, protected bool) ([]api.AttemptEvidence, error) {
	return queryAll[api.AttemptEvidence](ctx, s.DB(ctx), `SELECT attempt,status,CASE
		WHEN transmission_reserved_at IS NOT NULL AND transmission_protected IS FALSE THEN response_status
		WHEN $4 AND finished_at>clock_timestamp()-interval '24 hours' THEN coalesce(protected_response_status,response_status)
		END AS response_status, error_kind FROM delivery_attempts a
		WHERE workspace_id=$1 AND delivery_id=$2
		AND EXISTS(SELECT FROM deliveries d WHERE (d.workspace_id,d.id)=(a.workspace_id,a.delivery_id)
			AND sequence_capture_visible(d.workspace_id,d.event_id)) ORDER BY attempt DESC LIMIT $3`, ws, id, limit, protected)
}

type AttemptRow struct {
	api.Attempt
	FilteredRequest  bool
	ProtectedRequest bool
	ResponseBodyRaw  []byte `db:"response_body"`
}

func (s *Store) ListAttempts(ctx context.Context, ws, deliveryID string) ([]AttemptRow, error) {
	rows, err := queryAll[AttemptRow](ctx, s.Pool, `SELECT id, attempt, status, worker_id, started_at, finished_at, duration_ms, request_method,
		request_url, CASE WHEN jsonb_typeof(request_headers) = 'array' THEN request_headers
			ELSE coalesce(request_headers->'headers','[]'::jsonb) END AS request_headers,
		coalesce(request_headers->>'policy' = 'public-v1' OR
			request_headers->0->>'projection' IN ('public-v1','protected-v1'),false) AS filtered_request,
		CASE WHEN coalesce(transmission_protected,false)
			OR (transmission_reserved_at IS NULL AND (response_status IS NOT NULL OR response_body IS NOT NULL
				OR coalesce(response_headers,'[]'::jsonb) <> '[]'::jsonb
				OR (status='failed' AND error_kind NOT IN ('config','transform') AND error_message <> ''))) THEN true
			WHEN jsonb_typeof(request_headers) = 'object' THEN
			(request_headers->>'policy' IS DISTINCT FROM 'public-v1' OR request_headers->'protected' IS DISTINCT FROM 'false'::jsonb)
			ELSE coalesce(request_headers->0 ? 'projection' AND
				request_headers->0->>'projection' IS DISTINCT FROM 'public-v1',false) END AS protected_request, request_body_size, response_status,
		coalesce(response_headers, '[]'::jsonb) AS response_headers, response_body, response_truncated, remote_addr, error_kind,
		error_message, will_retry
		FROM delivery_attempts a WHERE workspace_id=$1 AND delivery_id=$2
		 AND EXISTS(SELECT FROM deliveries d WHERE (d.workspace_id,d.id)=(a.workspace_id,a.delivery_id)
			 AND sequence_capture_visible(d.workspace_id,d.event_id)) ORDER BY attempt`, ws, deliveryID)
	// Intermediate workers persisted the full wire request in a protected
	// object. Apply its classification before passing request fields to readers.
	for i := range rows {
		a := &rows[i]
		if a.ProtectedRequest {
			a.RequestURL, a.RequestHeaders, a.RequestBodySize = protectedAttemptRequest(deliveryID, a.RequestHeaders)
		}
	}
	return rows, err
}

type ReceiverEvidence struct {
	ResponseStatus    *int
	ResponseHeaders   []api.Header
	ResponseBody      []byte
	ResponseTruncated bool
	ErrorKind         string
	ErrorMessage      string
}

func (s *Store) ReceiverEvidence(ctx context.Context, ws, deliveryID, attemptID string) (*ReceiverEvidence, error) {
	return queryOne[ReceiverEvidence](ctx, s.DB(ctx), `SELECT a.response_status,coalesce(a.response_headers,'[]'::jsonb) AS response_headers,
		a.response_body,a.response_truncated,a.error_kind,a.error_message FROM delivery_attempts a
		JOIN deliveries d ON (d.workspace_id,d.id)=(a.workspace_id,a.delivery_id)
		WHERE a.workspace_id=$1 AND a.delivery_id=$2 AND a.id=$3 AND d.event_id IS NOT NULL
		  AND sequence_capture_visible(d.workspace_id,d.event_id)
		  AND a.finished_at > clock_timestamp()-interval '24 hours'
		  AND (a.response_status IS NOT NULL OR a.response_body IS NOT NULL OR coalesce(a.response_headers,'[]'::jsonb)<>'[]'::jsonb)`, ws, deliveryID, attemptID)
}

type DeliverySnapshot struct {
	IsSequence       bool
	ReplayProjection *api.Redaction
	ID               string
	EventID          string
	DestinationID    string
	RouteID          *string
	Status           string
	Transform        *rules.Transform
	Override         *RequestOverride `db:"request_override"`
	BodyOverride     []byte
}

func (s *Store) DeliverySnapshots(ctx context.Context, ws string, deliveryIDs []string) ([]DeliverySnapshot, error) {
	return queryAll[DeliverySnapshot](ctx, s.DB(ctx), `SELECT id, event_id, destination_id, route_id, status, transform, request_override, body_override,replay_projection,
		(sequence_replay_item IS NOT NULL) AS is_sequence
		FROM deliveries WHERE workspace_id = $1 AND event_id IS NOT NULL AND id = ANY($2::uuid[]) ORDER BY id`, ws, deliveryIDs)
}

func (s *Store) InsertDeliveries(ctx context.Context, tx pgx.Tx, ws string, deliveries []NewDelivery) error {
	b := &pgx.Batch{}
	for _, d := range deliveries {
		QueueDelivery(b, ws, d)
	}
	if b.Len() == 0 {
		return nil
	}
	return mapErr(tx.SendBatch(ctx, b).Close())
}

var ErrNotRetryable = errors.New("delivery is no longer dead or cancelled")
var ErrRetryRequiresReplay = errors.New("delivery requires a newly reviewed replay")

func (s *Store) RetryDelivery(ctx context.Context, ws, id string) error {
	return s.RetryReviewedDelivery(ctx, ws, id, 0, false)
}

func (s *Store) RetryReviewedDelivery(ctx context.Context, ws, id string, version int64, allowOriginal bool) error {
	return s.Tx(ctx, func(tx pgx.Tx) error {
		// Acquire the event lock before locking its delivery, in the same
		// order as retention. Recheck status after concurrent retries settle.
		var status string
		err := tx.QueryRow(ctx, `SELECT dl.status, set_config('wrongendpoint.reviewed_retry','1',true)
			FROM deliveries dl WHERE dl.workspace_id=$1 AND dl.id=$2
			  AND EXISTS (SELECT 1 FROM events ev WHERE ev.id=dl.event_id FOR KEY SHARE OF ev)
			FOR NO KEY UPDATE OF dl`, ws, id).Scan(&status, nil)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if status != "dead" && status != "cancelled" {
			return ErrNotRetryable
		}
		tag, err := tx.Exec(ctx, `UPDATE deliveries dl SET status = 'pending', next_attempt_at = now(), completed_at = NULL,
			max_attempts = dl.attempt_count + greatest(1, coalesce((ds.retry_policy->>'max_attempts')::int, 1)),
			deadline_at = now() + make_interval(secs => coalesce((ds.retry_policy->>'max_age_seconds')::int, 86400)),
			destination_version=coalesce(dl.destination_version,ds.dispatch_version), manual_retries = dl.manual_retries + 1, updated_at = now()
			FROM destinations ds
			WHERE ds.id = dl.destination_id AND dl.workspace_id = $1 AND dl.id = $2 AND ($3::bigint=0 OR ds.dispatch_version=$3)
			AND NOT dl.capture_start_expired AND dl.gateway_partition IS NULL
			AND (dl.destination_version IS NULL OR dl.destination_version=ds.dispatch_version)
			AND dl.sequence_replay_item IS NULL
			AND (dl.trigger<>'replay' OR dl.replay_projection IS NOT NULL OR ($4 AND dl.release_original AND dl.destination_version=ds.dispatch_version))`, ws, id, version, allowOriginal)
		if err == nil && tag.RowsAffected() == 0 {
			return ErrRetryRequiresReplay
		}
		return err
	})
}

const supersedeAttempts = `UPDATE delivery_attempts a SET status = 'lost', finished_at = now(), error_kind = 'lost', will_retry = false,
	error_message = 'the delivery finished before this attempt reported an outcome; the destination may have received this request'
	WHERE a.status = 'running'`

func (s *Store) CancelDelivery(ctx context.Context, ws, id string) error {
	return s.Tx(ctx, func(tx pgx.Tx) error {
		var orderedRunning bool
		err := tx.QueryRow(ctx, `SELECT (gateway_partition IS NOT NULL OR sequence_replay_item IS NOT NULL) AND status='running' FROM deliveries
			WHERE workspace_id=$1 AND id=$2 AND event_id IS NOT NULL AND status IN ('pending','running')
			AND NOT ordered_cancel_requested FOR NO KEY UPDATE`, ws, id).Scan(&orderedRunning)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if orderedRunning {
			_, err = tx.Exec(ctx, `UPDATE deliveries SET ordered_cancel_requested=true,updated_at=now()
				WHERE workspace_id=$1 AND id=$2`, ws, id)
			return err
		}
		if err := affected(tx.Exec(ctx, `UPDATE deliveries SET status='cancelled',lease_owner=NULL,lease_expires_at=NULL,
			completed_at=now(),updated_at=now(),last_error='cancelled by user',last_error_kind='cancelled'
			WHERE workspace_id=$1 AND id=$2`, ws, id)); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, supersedeAttempts+` AND a.workspace_id = $1 AND a.delivery_id = $2`, ws, id)
		return err
	})
}

func (s *Store) CancelPendingForDestination(ctx context.Context, ws, destinationID, reason string) (cancelled int64, err error) {
	err = s.Tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT set_config('wrongendpoint.automation_settle','1',true)"); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `UPDATE deliveries d SET status=CASE WHEN prior.sent THEN 'held' ELSE 'cancelled' END,
            lease_owner=NULL,lease_expires_at=NULL,effect_retry_until=NULL,
            completed_at=CASE WHEN NOT prior.sent THEN now() END,
            updated_at=now(),last_error=$3,last_error_kind=CASE WHEN prior.sent THEN 'ambiguous' ELSE 'cancelled' END
            FROM (SELECT x.id, (x.trigger IN ('effect','synchronous','publish','gateway','workflow') OR
                ((x.gateway_partition IS NOT NULL OR x.sequence_replay_item IS NOT NULL) AND x.status='running')) AND EXISTS(
                SELECT FROM delivery_attempts a WHERE a.delivery_id=x.id AND a.transmission_reserved_at IS NOT NULL
                    AND (x.gateway_partition IS NULL OR x.trigger='gateway' OR a.attempt=x.attempt_count)) AS sent
                FROM deliveries x WHERE x.workspace_id=$1 AND x.destination_id=$2 AND x.status IN ('pending','running')
                ORDER BY x.id FOR NO KEY UPDATE) prior
            WHERE d.id=prior.id RETURNING d.id::text`, ws, destinationID, reason)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		cancelled = int64(len(ids))
		if cancelled == 0 {
			return nil
		}
		_, err = tx.Exec(ctx, supersedeAttempts+` AND a.workspace_id = $1 AND a.delivery_id = ANY($2::uuid[])`, ws, ids)
		return err
	})
	return cancelled, err
}

const claimLockClass = 0x5745

type ClaimedDelivery struct {
	Sequence bool

	GatewayOrdered        bool
	CancelledAtSettlement bool `db:"-"`
	GatewayManaged        bool
	ReceiverDedup         bool
	OriginalReplay        bool
	ReplayProjection      *api.Redaction
	ID                    string
	WorkspaceID           string
	EventID               string
	Trigger               string
	AmbiguousRetry        bool
	ConnectorID           string `db:"-"`
	SynchronousAction     string
	EffectProfileID       string
	EffectRevision        int64
	EffectGeneration      string
	Attempt               int `db:"attempt_count"`
	MaxAttempts           int
	DeadlineAt            time.Time
	CreatedAt             time.Time
	Transform             *rules.Transform
	Override              *RequestOverride `db:"request_override"`
	BodyOverride          []byte
	AutomationContentType string
	AttemptID             string `db:"-"`
	LeaseExpiresAt        time.Time
	SendBy                time.Time            `db:"-"`
	Dest                  *ClaimDestination    `db:"-"`
	Auth                  *api.DestinationAuth `db:"-"`
}

func (c *ClaimedDelivery) Automation() bool {
	return c.Trigger == "gateway" || c.Trigger == "workflow"
}

type ClaimDestination struct {
	DispatchVersion    int64
	Verified           bool
	HasBreaker         bool
	gate               *breakerGate
	ID                 string
	WorkspaceID        string
	URL                string
	AuthType           string
	VerificationMethod string
	AuthCiphertext     []byte
	TimeoutMs          int
	MaxConcurrency     int
	RateLimitPerSec    float64
	RetryPolicy        api.RetryPolicy
	Paused             bool
	Archived           bool
	RateTat            time.Time
	Now                time.Time
}

// ConnectorQueue is a scan candidate for the workflow-owned connector binding
// queue. It cannot be confused with a destination UUID.
const ConnectorQueue = "workflow-connectors"

func (s *Store) DueDestinations(ctx context.Context, limit int, includeConnectors bool) ([]string, error) {
	// Probe the pending index once per destination. A flattened semi-join
	// can scan the same busy queue for every idle destination on each wake.
	rows, err := s.Pool.Query(ctx, `(SELECT d.id::text FROM destinations d
		JOIN LATERAL (
			SELECT 1 FROM deliveries x WHERE x.destination_id = d.id AND x.status = 'pending' AND x.next_attempt_at <= now()
			  AND (x.event_id IS NOT NULL OR x.trigger='publish' OR (x.trigger IN ('gateway','workflow') AND x.body_override IS NOT NULL) OR (x.trigger='effect' AND x.effect_retry_until IS NULL
				AND (x.attempt_count>0 OR x.created_at<=now()-interval '2 seconds')))
			  AND NOT EXISTS (SELECT 1 FROM delivery_upgrade_holds h WHERE h.delivery_id=x.id AND h.settled_at IS NULL)
			  AND (x.gateway_partition IS NULL OR NOT EXISTS (SELECT 1 FROM deliveries prior
			      WHERE prior.destination_id=x.destination_id AND prior.gateway_route_id=x.gateway_route_id
			        AND prior.gateway_partition=x.gateway_partition AND prior.gateway_seq<x.gateway_seq
			        AND prior.status IN ('pending','running','held')) AND NOT EXISTS (SELECT FROM delivery_upgrade_holds h
					WHERE h.gateway_destination_id=x.destination_id AND h.gateway_route_id=x.gateway_route_id
					AND h.gateway_partition=x.gateway_partition AND h.gateway_seq<x.gateway_seq AND h.settled_at IS NULL))
			LIMIT 1
		) due ON true
		WHERE NOT d.paused AND d.archived_at IS NULL AND NOT EXISTS (SELECT 1 FROM destination_breakers br WHERE br.destination_id=d.id AND (br.open_until>now() OR br.probe_until>now()))
		LIMIT $1)
		UNION ALL SELECT $3::text WHERE $2 AND EXISTS(SELECT FROM deliveries
			WHERE trigger='workflow' AND connector_id IS NOT NULL AND status='pending'
			AND next_attempt_at<=now() AND deadline_at>now())`, limit, includeConnectors, ConnectorQueue)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func rateAllowance(rate float64, tat, now time.Time) (allowed int, base time.Time, interval time.Duration) {
	interval = time.Duration(float64(time.Second) / rate)
	burst := math.Max(1, math.Ceil(rate))
	earliest := now.Add(-time.Duration(burst * float64(interval)))
	base = tat
	if base.Before(earliest) {
		base = earliest
	}
	if !base.After(now) {
		allowed = int(now.Sub(base) / interval)
	}
	return allowed, base, interval
}

func (s *Store) ClaimForDestination(ctx context.Context, destinationID, workerID string, max int, leaseMargin time.Duration) ([]ClaimedDelivery, error) {
	var claimed []ClaimedDelivery
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		var err error
		claimed, err = s.claimForDestination(ctx, tx, destinationID, workerID, max, leaseMargin, "")
		return err
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

// claimForDestination is part of the caller's transaction. A caller must
// roll back that transaction if the claim fails.
func (s *Store) claimForDestination(ctx context.Context, tx pgx.Tx, destinationID, workerID string, max int, leaseMargin time.Duration, effectID string) ([]ClaimedDelivery, error) {
	if max <= 0 {
		return nil, nil
	}

	if err := s.checkExecution(ctx, tx); err != nil {
		return nil, err
	}
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1, hashtext($2)), set_config('wrongendpoint.reviewed_claim','1',true), set_config('wrongendpoint.effect_claim','1',true)`, claimLockClass, destinationID).Scan(&locked, nil, nil); err != nil {
		return nil, err
	}
	if !locked {
		return nil, nil
	}
	dest, err := queryOne[ClaimDestination](ctx, tx, `SELECT d.id, d.workspace_id, d.url, d.auth_type, d.auth_ciphertext, d.timeout_ms,d.verification_method,
		d.max_concurrency, d.rate_limit_per_sec, d.retry_policy, d.paused, (d.archived_at IS NOT NULL) AS archived, st.rate_tat,d.dispatch_version,
		(NOT $2 AND d.verification_method IN ('','not_required','built_in_sink') OR destination_proven(d.verified_at,d.verification_method,d.proof_revision,d.dispatch_version,d.operator_proof_expires_at)) AS verified,
		clock_timestamp() AS now,exists(select 1 from destination_breakers b where b.destination_id=d.id) AS has_breaker
		FROM destinations d JOIN destination_state st ON st.destination_id = d.id WHERE d.id = $1 FOR SHARE OF d`, destinationID, s.requireVerified)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if dest.Paused || dest.Archived {
		return nil, nil
	}
	if dest.HasBreaker {
		dest.gate, err = queryOne[breakerGate](ctx, tx, `select generation,open_until,probe_until,clock_timestamp() as now from destination_breakers where destination_id=$1 for update`, destinationID)
		if err != nil {
			return nil, err
		}
	}
	var inFlight int
	if err := tx.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM delivery_attempts a JOIN deliveries d ON d.id=a.delivery_id
		 WHERE a.status IN ('running','lost') AND a.lease_expires_at>now() AND d.destination_id=$1) +
		(SELECT count(*) FROM deliveries d JOIN delivery_attempts a ON a.delivery_id=d.id
		 WHERE d.destination_id=$1 AND d.status='running' AND d.lease_expires_at>now()
		 AND a.status IN ('running','lost') AND a.lease_expires_at IS NULL)`, destinationID).Scan(&inFlight); err != nil {
		return nil, err
	}
	workspaceSlots, err := workspaceClaimSlots(ctx, tx, dest.WorkspaceID)
	if err != nil {
		return nil, err
	}
	capacity := dest.gate.capacity(min(max, dest.MaxConcurrency-inFlight, workspaceSlots), inFlight)
	var base time.Time
	var interval time.Duration
	if dest.RateLimitPerSec > 0 {
		var allowed int
		allowed, base, interval = rateAllowance(dest.RateLimitPerSec, dest.RateTat, dest.Now)
		capacity = min(capacity, allowed)
	}
	if capacity <= 0 {
		return nil, nil
	}
	lease := time.Duration(dest.TimeoutMs)*time.Millisecond + leaseMargin
	// Reject stale reviewed targets in the same locked selection that claims
	// work. Only runnable rows receive attempt numbers and leases.
	claimed, err := queryAll[ClaimedDelivery](ctx, tx, `WITH candidates AS MATERIALIZED (
            SELECT id, $6 AND coalesce(destination_version=$5, trigger='route' AND manual_retries=0)
                AND (trigger IN ('route','effect','synchronous','publish','gateway','workflow') OR replay_projection IS NOT NULL OR release_original)
                AND (trigger='effect' OR (trigger='synchronous' AND synchronous_action IN ('destination.test','proxy.forward','proxy.mirror')) OR NOT $8)
                AND (trigger<>'effect' OR (capture_actor_current(workspace_id,split_part(effect_actor,':',1),split_part(effect_actor,':',2)::uuid,'auth-profiles:use')
                  AND capture_actor_current(workspace_id,split_part(effect_actor,':',1),split_part(effect_actor,':',2)::uuid,'destinations:write'))) AS allowed
            FROM deliveries WHERE destination_id=$1 AND status='pending' AND next_attempt_at<=now()
              AND (next_attempt_at AT TIME ZONE 'UTC') - make_interval(secs=>gateway_priority*5) <= (now() AT TIME ZONE 'UTC')
              AND (($7::uuid IS NULL AND (event_id IS NOT NULL OR trigger='publish' OR (trigger IN ('gateway','workflow') AND body_override IS NOT NULL) OR (trigger='effect' AND effect_retry_until IS NULL
                  AND (attempt_count>0 OR created_at<=now()-interval '2 seconds')))) OR ($7 IS NOT NULL AND id=$7 AND trigger IN ('effect','synchronous')))
              AND NOT EXISTS (SELECT 1 FROM delivery_upgrade_holds h WHERE h.delivery_id=deliveries.id AND h.settled_at IS NULL)
            AND (sequence_replay_item IS NULL OR NOT EXISTS (SELECT FROM sequence_replay_items item JOIN sequence_replay_items before
			ON (before.workspace_id,before.replay_id)=(item.workspace_id,item.replay_id) AND before.position<item.position
			LEFT JOIN deliveries prior ON (prior.workspace_id,prior.id)=(before.workspace_id,before.delivery_id)
			WHERE (item.workspace_id,item.delivery_id)=(deliveries.workspace_id,deliveries.id)
			  AND (coalesce(before.archived_status,prior.status) IN ('pending','running','held')
			    OR (before.position=item.position-1 AND
			      coalesce(before.settled_at,prior.completed_at)+(item.due_at-before.due_at)>now()))))
            AND (gateway_partition IS NULL OR NOT EXISTS (SELECT 1 FROM deliveries prior
                WHERE prior.destination_id=deliveries.destination_id AND prior.gateway_route_id=deliveries.gateway_route_id
                  AND prior.gateway_partition=deliveries.gateway_partition AND prior.gateway_seq<deliveries.gateway_seq
                  AND prior.status IN ('pending','running','held')) AND NOT EXISTS (SELECT FROM delivery_upgrade_holds h
			WHERE h.gateway_destination_id=deliveries.destination_id AND h.gateway_route_id=deliveries.gateway_route_id
			AND h.gateway_partition=deliveries.gateway_partition AND h.gateway_seq<deliveries.gateway_seq AND h.settled_at IS NULL))
            ORDER BY (next_attempt_at AT TIME ZONE 'UTC') - make_interval(secs=>gateway_priority*5),id LIMIT $4 FOR NO KEY UPDATE SKIP LOCKED
        ), rejected AS (
		UPDATE deliveries d SET status=CASE WHEN d.effect_retry_until IS NOT NULL THEN 'held' ELSE 'cancelled' END,
			completed_at=CASE WHEN d.effect_retry_until IS NULL THEN now() END,effect_retry_until=NULL,updated_at=now(),
                last_error_kind='config',last_error='the reviewed destination changed'
            FROM candidates c WHERE d.id=c.id AND NOT c.allowed
        )
        UPDATE deliveries d SET status='running',attempt_count=attempt_count+1,
            lease_owner=$2,lease_expires_at=statement_timestamp()+$3::interval,updated_at=now()
        FROM candidates c WHERE d.id=c.id AND c.allowed
        RETURNING d.id,d.workspace_id,coalesce(d.event_id::text,'') AS event_id,d.trigger,d.attempt_count,d.max_attempts,d.deadline_at,
            (d.sequence_replay_item IS NOT NULL) AS sequence,
            d.created_at,d.lease_expires_at,d.transform,d.request_override,d.body_override,coalesce(d.automation_content_type,'') AS automation_content_type,d.replay_projection, d.release_original AS original_replay,
            (d.effect_retry_until IS NOT NULL) AS ambiguous_retry,coalesce(d.synchronous_action,'') AS synchronous_action,coalesce(d.effect_profile_id::text,'') AS effect_profile_id,coalesce(d.effect_revision,0) AS effect_revision,
            coalesce(d.effect_generation::text,'') AS effect_generation,
		(d.gateway_route_id IS NOT NULL) AS gateway_managed,(d.gateway_partition IS NOT NULL AND d.event_id IS NOT NULL) AS gateway_ordered,
		coalesce((SELECT receiver_dedup FROM gateway_groups g WHERE (g.workspace_id,g.id)=(d.workspace_id,d.id)),false) AS receiver_dedup`,
		destinationID, workerID, lease.String(), capacity, dest.DispatchVersion, dest.Verified, nullable(effectID), dest.VerificationMethod == "operator_test")
	if err != nil || len(claimed) == 0 {
		return nil, err
	}
	var auth *api.DestinationAuth
	if effectID == "" {
		auth, err = s.openAuth(dest.WorkspaceID, dest.ID, dest.AuthType, dest.AuthCiphertext)
		if err != nil {
			return nil, err
		}
	}
	b := &pgx.Batch{}
	for i := range claimed {
		claimed[i].SendBy = claimed[i].LeaseExpiresAt.Add(-time.Duration(dest.TimeoutMs) * time.Millisecond)
		claimed[i].Dest = dest
		claimed[i].Auth = auth
		queueClaimAttempt(b, &claimed[i], workerID)
	}
	if dest.gate != nil && dest.gate.OpenUntil != nil && (claimed[0].EventID != "" || (claimed[0].Trigger == "publish" || claimed[0].Automation())) {
		b.Queue(`update destination_breakers set probe_id=$2,probe_until=now()+$3::interval where destination_id=$1`, destinationID, claimed[0].AttemptID, lease.String())
	}
	if dest.RateLimitPerSec > 0 {
		b.Queue(`UPDATE destination_state SET rate_tat = $2 WHERE destination_id = $1`, destinationID, base.Add(time.Duration(len(claimed))*interval))
	}
	if err := tx.SendBatch(ctx, b).Close(); err != nil {
		return nil, err
	}
	return claimed, nil
}

func queueClaimAttempt(b *pgx.Batch, claim *ClaimedDelivery, workerID string) {
	claim.AttemptID = ids.New()
	b.Queue(`INSERT INTO delivery_attempts (id, workspace_id, delivery_id, attempt, status, worker_id, lease_expires_at)
		VALUES ($1, $2, $3, $4, 'running', $5, $6)`, claim.AttemptID, claim.WorkspaceID,
		claim.ID, claim.Attempt, workerID, claim.LeaseExpiresAt)
}

// ReserveDeliveryTransmission is the last durable check before legacy
// dispatch. The attempt ID serves as the transmission ID. A failed or
// indeterminate commit aborts this send; the legacy reaper can later create
// another visible attempt under the delivery's at-least-once policy.
func (s *Store) ReserveDeliveryTransmission(ctx context.Context, c *ClaimedDelivery, workerID string, protected bool) (bool, error) {
	return s.reserveDeliveryTransmission(ctx, c, workerID, protected, nil, c.Dest.URL, http.MethodPost, 0)
}

func (s *Store) ReserveRenderedDeliveryTransmission(ctx context.Context, c *ClaimedDelivery, workerID string, protected bool, target, method string) (bool, error) {
	return s.reserveDeliveryTransmission(ctx, c, workerID, protected, nil, target, method, 0)
}

func (s *Store) reserveDeliveryTransmission(ctx context.Context, c *ClaimedDelivery, workerID string, protected bool, self *ReturnRequest, target, method string, connectorBytes int) (bool, error) {
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		return s.reserveTransmission(ctx, tx, c, workerID, protected, self, target, method, connectorBytes)
	})
	if errors.Is(err, errRejectedTransmission) {
		return false, nil
	}
	return err == nil, err
}

var errRejectedTransmission = errors.New("delivery lease no longer covers the transmission timeout")

// reserveTransmission shares the caller's commit boundary with the start.
// Rejection and all other errors require rolling back the transaction.
func (s *Store) reserveTransmission(ctx context.Context, tx pgx.Tx, c *ClaimedDelivery, workerID string,
	protected bool, self *ReturnRequest, target, method string, connectorBytes int) error {
	window := (time.Duration(c.Dest.TimeoutMs) * time.Millisecond).String()
	if err := s.checkExecution(ctx, tx); err != nil {
		return err
	}
	var approval *string
	var actorAllowed bool
	var cancelRequested bool
	if c.ConnectorID != "" {
		if err := connectorReservationCurrent(ctx, tx, c, window); err != nil {
			return err
		}
	} else {
		var boundURL, proof string
		err := tx.QueryRow(ctx, `SELECT url, verification_method FROM destinations
			WHERE workspace_id=$1 AND id=$2 AND dispatch_version=$3
			  AND NOT paused AND archived_at IS NULL
			  AND ($5=(verification_method='local_enrollment'))
			  AND (verification_method<>'operator_test' OR ($6 AND operator_proof_issuer=$7))
			  AND (NOT $8 OR (verification_method IN ('challenge','well_known') AND auth_type='none'
			      AND destination_proven(verified_at,verification_method,proof_revision,dispatch_version)))
			  AND (NOT $4 AND NOT $5 AND verification_method IN ('','not_required','built_in_sink') OR
			      destination_proven(verified_at,verification_method,proof_revision,dispatch_version,operator_proof_expires_at))
			FOR SHARE`, c.WorkspaceID, c.Dest.ID, c.Dest.DispatchVersion, s.requireVerified || c.Automation(), self != nil, (c.Trigger == "effect" || c.SynchronousAction == "destination.test" || c.SynchronousAction == "http_client.run" || c.SynchronousAction == "performance.run" || c.SynchronousAction == "contract.verify" || isProxyAction(c.SynchronousAction)), s.attestationIssuer, c.Trigger == "publish").Scan(&boundURL, &proof)
		if errors.Is(err, pgx.ErrNoRows) {
			return errRejectedTransmission
		}
		if err != nil {
			return err
		}
		if !destinationResourceAllows(boundURL, proof, target, method) || ((c.Trigger == "publish" || c.Automation()) && (target != boundURL || method != http.MethodPost)) {
			return ErrDestinationBinding
		}
	}
	err := tx.QueryRow(ctx, `SELECT coalesce(execution_approval,CASE WHEN trigger='route' THEN
            (SELECT e.execution_approval FROM events e
                WHERE (e.workspace_id,e.id)=(deliveries.workspace_id,deliveries.event_id)) END), ((trigger<>'route' OR EXISTS(SELECT FROM events e WHERE (e.workspace_id,e.id)=(deliveries.workspace_id,deliveries.event_id)
			AND capture_actor_current(e.workspace_id,e.initiating_actor_kind,e.initiating_actor_id,
				CASE coalesce(e.execution_root_origin,e.origin) WHEN 'test' THEN 'tests:write' ELSE 'events:write' END)))
              AND (trigger<>'replay' OR EXISTS(SELECT FROM replays r WHERE (r.workspace_id,r.id)=(deliveries.workspace_id,deliveries.replay_id)
                AND capture_actor_current(r.workspace_id,r.actor_type,r.actor_id,'replays:write')))), ordered_cancel_requested FROM deliveries
		WHERE workspace_id=$1 AND id=$2 AND destination_id IS NOT DISTINCT FROM $3::uuid AND event_id IS NOT DISTINCT FROM $4::uuid
		  AND connector_id IS NOT DISTINCT FROM $9::uuid
		  AND status='running' AND attempt_count=$5 AND lease_owner=$6
		  AND lease_expires_at>clock_timestamp()+$7::interval
		  AND (trigger<>'effect' OR effect_retry_until>clock_timestamp() OR NOT EXISTS(SELECT FROM delivery_attempts earlier
			WHERE earlier.delivery_id=deliveries.id AND earlier.transmission_reserved_at IS NOT NULL))
		  AND (trigger<>'effect' OR (effect_generation=$8 AND EXISTS(SELECT FROM execution_cutover c
			WHERE $8=CASE c.phase WHEN 'legacy' THEN c.bootstrap_generation WHEN 'active' THEN c.generation END)
			AND split_part(effect_actor,':',1) IN ('user','token')
			AND capture_actor_current(workspace_id,split_part(effect_actor,':',1),split_part(effect_actor,':',2)::uuid,'auth-profiles:use')
			AND capture_actor_current(workspace_id,split_part(effect_actor,':',1),split_part(effect_actor,':',2)::uuid,'destinations:write')))
		FOR NO KEY UPDATE`, c.WorkspaceID, c.ID, nullable(c.Dest.ID), nullable(c.EventID), c.Attempt, workerID,
		window, nullable(c.EffectGeneration), nullable(c.ConnectorID)).Scan(&approval, &actorAllowed, &cancelRequested)
	if errors.Is(err, pgx.ErrNoRows) {
		return errRejectedTransmission
	}
	if err != nil {
		return err
	}
	if cancelRequested {
		return ErrOrderedWriteStopped
	}
	if !actorAllowed {
		return ErrExecutionApproval
	}
	if c.Automation() {
		if err := s.automationAuthority(ctx, tx, c, true); err != nil {
			return err
		}
	}
	if c.Trigger == "publish" {
		var joined bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM workflow_steps st JOIN deliveries d
			ON (d.workspace_id,d.publication_id)=(st.workspace_id,st.publication_id)
			WHERE (d.workspace_id,d.id)=($1,$2))`, c.WorkspaceID, c.ID).Scan(&joined); err != nil {
			return err
		}
		if joined {
			if err := s.workflowDeliveryAuthority(ctx, tx, c, true); err != nil {
				return err
			}
		}
	}
	if c.Trigger == "synchronous" {
		if err := synchronousActorCurrent(ctx, tx, c); err != nil {
			return err
		}
	}
	var attempt int
	err = tx.QueryRow(ctx, `SELECT 1 FROM delivery_attempts
		WHERE workspace_id=$1 AND delivery_id=$2 AND id=$3 AND attempt=$4
		  AND worker_id=$5 AND status='running' AND transmission_reserved_at IS NULL
		  AND lease_expires_at>clock_timestamp()+$6::interval FOR NO KEY UPDATE`,
		c.WorkspaceID, c.ID, c.AttemptID, c.Attempt, workerID, window).Scan(&attempt)
	if errors.Is(err, pgx.ErrNoRows) {
		return errRejectedTransmission
	}
	if err != nil {
		return err
	}
	if err := chargeExecutionRoot(ctx, tx, c); err != nil {
		return err
	}
	charge := workspaceTransmissionCharge + ` RETURNING 1`
	if approval != nil || c.Trigger == "synchronous" || c.Sequence {
		// Recheck time-sensitive approval and session authority after waits
		// on the workspace budget as well as on resource-specific locks.
		if err := chargeWorkspaceTransmission(ctx, tx, c.WorkspaceID, connectorBytes); err != nil {
			return err
		}
		charge = `SELECT 1 WHERE $1::uuid IS NOT NULL AND $2::int IS NOT NULL`
	}
	if err := chargeExecutionApproval(ctx, tx, c, approval); err != nil {
		return err
	}
	if self != nil {
		if err := s.writeReturnEnvelope(ctx, tx, c, self); err != nil {
			return err
		}
	}
	if c.Trigger == "effect" {
		if _, err := tx.Exec(ctx, `UPDATE deliveries SET effect_retry_until=NULL WHERE id=$1 AND effect_retry_until IS NOT NULL`, c.ID); err != nil {
			return err
		}
	}
	if c.Trigger == "synchronous" {
		if err := synchronousActorCurrent(ctx, tx, c); err != nil {
			return err
		}
	}
	if c.ConnectorID != "" {
		if err := connectorReservationCurrent(ctx, tx, c, window); err != nil {
			return err
		}
	}
	// Ordinary deliveries take the workspace-wide lock in the final
	// statement. Sample DB time after the charge completes so a missed
	// dispatch window rolls back every charge with the attempt marker.
	var charged, reserved bool
	err = tx.QueryRow(ctx, `WITH charged AS (`+charge+`),
		timed AS MATERIALIZED (SELECT clock_timestamp() AS at FROM charged),
		reserved AS (UPDATE delivery_attempts a SET transmission_reserved_at=timed.at,
			transmission_revision=$5, transmission_protected=$6 FROM timed
			WHERE a.id=$3 AND a.lease_expires_at>timed.at+$4::interval RETURNING 1)
		SELECT EXISTS(SELECT FROM charged), EXISTS(SELECT FROM reserved)`,
		c.WorkspaceID, connectorBytes, c.AttemptID, window, c.Dest.DispatchVersion, protected).Scan(&charged, &reserved)
	if err != nil {
		return err
	}
	if !charged {
		return ErrTransmissionBudget
	}
	if !reserved {
		return errRejectedTransmission
	}
	return nil
}

// Classify the unmasked wire fields after transform and authentication.
// Correlation and delivery identity headers are generated after ingress.
func (s *Store) ProtectedDispatch(rawURL string, headers [][2]string) bool {
	var cookies []string
	for _, h := range headers {
		if http.CanonicalHeaderKey(h[0]) == "Cookie" {
			cookies = append(cookies, h[1])
		}
	}
	credentials := s.dataCredentials.WithCookies(cookies)
	target, err := url.Parse(rawURL)
	if err != nil || credentials.ProtectedTarget(target) || redact.RawQuery(target.RawQuery) != target.RawQuery {
		return true
	}
	for _, h := range headers {
		name := http.CanonicalHeaderKey(h[0])
		switch name {
		case "X-Request-Id", "X-Wrongendpoint-Event-Id", "X-Wrongendpoint-Delivery-Id", "X-Wrongendpoint-Attempt", "X-Wrongendpoint-Hops":
			name = "Value"
		}
		if v, ok := credentials.PublicHeader(name, h[1]); !ok || v != h[1] || redact.IsSensitiveHeader(name) {
			return true
		}
	}
	return false
}

type AttemptOutcome struct {
	CertificateExpiresAt *time.Time
	PublisherDispatched  bool
	FilteredRequest      bool
	ProtectedRequest     bool
	Status               string
	NextStatus           string
	NextAttemptAt        time.Time
	Duration             time.Duration // Zero means unmeasured unless DurationMeasured is set.
	DurationMeasured     bool
	RequestMethod        string
	RequestURL           string
	RequestHeaders       []api.Header
	RequestBodySize      int
	ResponseStatus       *int
	ResponseHeaders      []api.Header
	ResponseBody         []byte
	Truncated            bool
	RemoteAddr           string
	ErrorKind            string
	ErrorMessage         string
}

func (o AttemptOutcome) durationMillis() *int {
	if !o.DurationMeasured && o.Duration <= 0 {
		return nil
	}
	ms := int(o.Duration.Milliseconds())
	return &ms
}

// A protected request may contain derived values in ordinary fields. Keep
// only the delivery identity that can be verified against the owning row.
func protectedAttemptRequest(deliveryID string, headers []api.Header) (string, []api.Header, int) {
	const name = "X-Wrongendpoint-Delivery-Id"
	for _, h := range headers {
		if http.CanonicalHeaderKey(h.Name) == name && h.Value == deliveryID {
			return api.SensitiveValueMask, []api.Header{{Name: name, Value: deliveryID}}, 0
		}
	}
	return api.SensitiveValueMask, []api.Header{}, 0
}

func (s *Store) CompleteAttempt(ctx context.Context, c *ClaimedDelivery, workerID string, o AttemptOutcome) (applied bool, err error) {
	var protectedStatus *int
	if o.RequestHeaders == nil {
		o.RequestHeaders = []api.Header{}
	}
	if o.ResponseHeaders == nil {
		o.ResponseHeaders = []api.Header{}
	}
	if o.ProtectedRequest {
		// Older readers do not interpret the projection mark. Preserve the
		// generated delivery identity and keep private wire bytes out of
		// the snapshot those readers can open.
		o.RequestURL, o.RequestHeaders, o.RequestBodySize = protectedAttemptRequest(c.ID, o.RequestHeaders)
		if o.ResponseStatus != nil && *o.ResponseStatus >= 100 && *o.ResponseStatus <= 599 {
			protectedStatus = o.ResponseStatus
		}
		o.ResponseStatus = nil
		o.ResponseBody = nil
		o.ResponseHeaders = []api.Header{}
		o.Truncated = false
		if o.ErrorMessage != "" {
			o.ErrorMessage = api.SensitiveValueMask
		}
	}
	// The previous API decodes this array directly into []api.Header. Keep
	// policy as a private JSON member on a real header, separate from its
	// name and value. Every finalized dispatch has delivery identity headers.
	var projection *string
	if o.FilteredRequest && len(o.RequestHeaders) > 0 {
		mode := "public-v1"
		if o.ProtectedRequest {
			mode = "protected-v1"
		}
		projection = &mode
	}
	summary := summaryDiagnostic(o.ErrorMessage)
	err = s.Tx(ctx, func(tx pgx.Tx) error {
		if err := s.checkExecution(ctx, tx); err != nil {
			return err
		}
		if c.Automation() {
			if _, err := tx.Exec(ctx, "SELECT set_config('wrongendpoint.automation_settle','1',true)"); err != nil {
				return err
			}
		}
		var cancelled bool
		err := tx.QueryRow(ctx, `SELECT ordered_cancel_requested FROM deliveries WHERE id=$1 AND workspace_id=$2
			AND destination_id IS NOT DISTINCT FROM $3::uuid AND event_id IS NOT DISTINCT FROM $4::uuid
			AND connector_id IS NOT DISTINCT FROM $5::uuid
			AND (NOT $6 OR (status='running' AND lease_owner=$7 AND attempt_count=$8)) FOR NO KEY UPDATE`,
			c.ID, c.WorkspaceID, nullable(c.destinationID()), nullable(c.EventID), nullable(c.ConnectorID), c.Trigger == "publish" || c.Trigger == "tunnel" || c.Automation() || c.GatewayOrdered || c.Sequence, workerID, c.Attempt).Scan(&cancelled)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if cancelled && o.NextStatus != "held" && o.NextStatus != "succeeded" {
			o.NextStatus = "cancelled"
			c.CancelledAtSettlement = true
		}
		willRetry := o.NextStatus == "pending"
		nextAt := o.NextAttemptAt
		if nextAt.IsZero() {
			nextAt = time.Now()
		}
		// The locked delivery may advance only when this worker recorded an
		// outcome for its attempt. Both metric triggers share that commit.
		var recorded bool
		err = tx.QueryRow(ctx, `WITH recorded AS (
			UPDATE delivery_attempts SET status = $2, finished_at = now(), duration_ms = $3, request_method = $4,
			request_url = $5, request_headers = CASE WHEN $16::text IS NULL THEN $6::jsonb
				ELSE jsonb_set($6::jsonb,'{0,projection}',to_jsonb($16::text)) END, request_body_size = $7, response_status = $8, response_headers = $9, response_body = $10,
			response_truncated = $11, remote_addr = $12, error_kind = $13, error_message = $14, will_retry = $15,protected_response_status=$21,publisher_write_until=NULL,publisher_key_ids=NULL,certificate_expires_at=$22
			WHERE id=$1 AND status IN ('running', 'lost') AND workspace_id=$17 AND delivery_id=$18
			  AND attempt=$19 AND worker_id=$20 RETURNING id,delivery_id
		), settled AS (
			UPDATE deliveries d SET status=$23,lease_owner=NULL,lease_expires_at=NULL,next_attempt_at=$24,
				last_status_code=$8,settled_attempt_id=r.id,
				effect_retry_until=CASE WHEN $23='pending' THEN d.effect_retry_until END,
				last_error=$25,last_error_kind=$13,updated_at=now(),
				completed_at=CASE WHEN $23 IN ('succeeded','dead','cancelled') THEN now() END
			FROM recorded r WHERE d.id=r.delivery_id AND d.status='running' AND d.lease_owner=$20 AND d.attempt_count=$19 RETURNING 1
		)
		SELECT EXISTS(SELECT FROM recorded), EXISTS(SELECT FROM settled)`,
			c.AttemptID, o.Status, o.durationMillis(), o.RequestMethod, o.RequestURL, o.RequestHeaders, o.RequestBodySize,
			o.ResponseStatus, o.ResponseHeaders, o.ResponseBody, o.Truncated, o.RemoteAddr, o.ErrorKind, o.ErrorMessage, willRetry, projection,
			c.WorkspaceID, c.ID, c.Attempt, workerID, protectedStatus, o.CertificateExpiresAt, o.NextStatus, nextAt, summary).
			Scan(&recorded, &applied)
		if err != nil || !recorded {
			return err
		}
		if !applied && o.Status == "succeeded" && c.EventID != "" && !c.Sequence {
			if _, err := tx.Exec(ctx, `UPDATE deliveries SET status = 'succeeded', lease_owner = NULL, lease_expires_at = NULL,
				last_status_code = $2, settled_attempt_id=$3, last_error = '', last_error_kind = '', completed_at = now(), updated_at = now()
				WHERE id = $1 AND status IN ('pending', 'running')`, c.ID, o.ResponseStatus, c.AttemptID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, supersedeAttempts+` AND a.delivery_id = $1 AND a.id <> $2`, c.ID, c.AttemptID); err != nil {
				return err
			}
		}
		if applied && c.Trigger == "synchronous" {
			return settleSynchronousOwner(ctx, tx, c, o)
		}
		if (c.Trigger == "publish" || c.Automation()) && !o.PublisherDispatched {
			if c.Dest.gate == nil {
				return nil
			}
			_, err := tx.Exec(ctx, `UPDATE destination_breakers SET probe_id=NULL,probe_until=NULL WHERE destination_id=$1 AND probe_id=$2`, c.Dest.ID, c.AttemptID)
			return err
		}
		if c.EventID == "" && c.Trigger != "publish" && !c.Automation() {
			return nil
		}
		if applied {
			if err := recordBreakerOutcome(ctx, tx, c, o.Status == "succeeded"); err != nil {
				return err
			}
		}
		if o.Status == "succeeded" {
			_, err = tx.Exec(ctx, `UPDATE destination_state SET consecutive_failures = 0, last_success_at = now(), last_error = '' WHERE destination_id = $1`, c.Dest.ID)
		} else {
			_, err = tx.Exec(ctx, `UPDATE destination_state SET consecutive_failures = consecutive_failures + 1, last_failure_at = now(), last_error = $2 WHERE destination_id = $1`, c.Dest.ID, summary)
		}
		return err
	})
	return applied, err
}

type ReapedDelivery struct {
	ID          string
	WorkspaceID string
	Status      string
	Connector   bool
}

func (s *Store) ReapExpiredLeases(ctx context.Context, limit int) ([]ReapedDelivery, error) {
	if s.executionGeneration != "" {
		var reaped []ReapedDelivery
		err := s.Tx(ctx, func(tx pgx.Tx) error {
			if err := s.checkExecution(ctx, tx); err != nil {
				return err
			}
			var err error
			reaped, err = s.reapExpiredLeases(ctx, tx, limit)
			return err
		})
		return reaped, err
	}
	return s.reapExpiredLeases(ctx, s.Pool, limit)
}

func (s *Store) reapExpiredLeases(ctx context.Context, q DBTX, limit int) ([]ReapedDelivery, error) {
	return queryAll[ReapedDelivery](ctx, q, `WITH fence AS MATERIALIZED (
			SELECT set_config('wrongendpoint.automation_settle','1',true),set_config('wrongendpoint.metrics_reap','1',true)
		), expired AS (
			SELECT dl.id, ds.retry_policy, (dl.trigger IN ('effect','synchronous','publish','tunnel','gateway','workflow') OR dl.gateway_partition IS NOT NULL
					OR dl.sequence_replay_item IS NOT NULL) AND (EXISTS (
                SELECT FROM delivery_attempts a WHERE a.delivery_id=dl.id AND a.attempt=dl.attempt_count
                    AND a.transmission_reserved_at IS NOT NULL) OR (dl.effect_retry_until IS NOT NULL AND
				(dl.effect_retry_until<=clock_timestamp() OR dl.deadline_at<=clock_timestamp() OR dl.attempt_count>=dl.max_attempts))) AS hold
            FROM deliveries dl LEFT JOIN destinations ds ON ds.id=dl.destination_id CROSS JOIN fence
			WHERE dl.status = 'running' AND dl.lease_expires_at < now()
			  AND NOT EXISTS (SELECT 1 FROM delivery_upgrade_holds h WHERE h.delivery_id=dl.id AND h.settled_at IS NULL)
			ORDER BY dl.lease_expires_at LIMIT $1 FOR NO KEY UPDATE OF dl SKIP LOCKED),
		upd AS (
			UPDATE deliveries dl SET
				status = CASE WHEN expired.hold THEN 'held' WHEN dl.ordered_cancel_requested THEN 'cancelled' WHEN dl.attempt_count >= dl.max_attempts AND dl.sequence_replay_item IS NULL THEN 'dead' ELSE 'pending' END,
				effect_retry_until=CASE WHEN NOT expired.hold THEN dl.effect_retry_until END,
				lease_owner = NULL, lease_expires_at = NULL,
				next_attempt_at = now() + make_interval(secs => least(
					coalesce((expired.retry_policy->>'max_backoff_ms')::float8, 3600000),
					coalesce((expired.retry_policy->>'initial_backoff_ms')::float8, 5000)
						* power(coalesce((expired.retry_policy->>'multiplier')::float8, 2), least(dl.attempt_count - 1, 30))) / 1000.0),
				last_error = 'the worker stopped before recording the outcome of the attempt', last_error_kind = 'lost',
				completed_at = CASE WHEN NOT expired.hold AND (dl.ordered_cancel_requested OR (dl.attempt_count >= dl.max_attempts
					AND dl.sequence_replay_item IS NULL)) THEN now() END, updated_at = now()
			FROM expired WHERE dl.id = expired.id
			RETURNING dl.id, dl.workspace_id, dl.attempt_count, dl.status, dl.trigger, expired.hold, dl.connector_id IS NOT NULL AS connector),
		att AS (
			UPDATE delivery_attempts a SET status = 'lost', finished_at = now(), error_kind = 'lost',
				lease_expires_at = CASE WHEN upd.trigger='effect' AND NOT upd.hold THEN now() ELSE a.lease_expires_at END,
				error_message = CASE WHEN upd.trigger='effect' AND NOT upd.hold
					THEN 'the owner stopped before reserving a transmission'
					ELSE 'the worker stopped before recording the outcome; the destination may have received this request' END,
				will_retry = (upd.status = 'pending')
			FROM upd WHERE a.delivery_id = upd.id AND a.attempt = upd.attempt_count AND a.status = 'running')
		SELECT id, workspace_id, status, connector FROM upd`, limit)
}

type QueueDepth struct {
	Pending          int64
	Due              int64
	Running          int64
	Dead             int64
	OldestDueSeconds float64
}

func (s *Store) QueueDepth(ctx context.Context) (*QueueDepth, error) {
	return queryOne[QueueDepth](ctx, s.Pool, `SELECT
		(SELECT count(*) FROM deliveries WHERE status = 'pending') AS pending,
		(SELECT count(*) FROM deliveries WHERE status = 'pending' AND next_attempt_at <= now()) AS due,
		(SELECT count(*) FROM deliveries WHERE status = 'running') AS running,
		(SELECT count(*) FROM deliveries WHERE status = 'dead') AS dead,
		coalesce((SELECT extract(epoch FROM now() - min(next_attempt_at)) FROM deliveries WHERE status = 'pending' AND next_attempt_at <= now()), 0)::float8 AS oldest_due_seconds`)
}

// BulkRecoverDeliveries is called inside an audited mutation transaction.
func (s *Store) BulkRecoverDeliveries(ctx context.Context, ws string, requested []string) ([]api.Delivery, error) {
	if len(requested) == 0 || len(requested) > 50 {
		return nil, ErrNotRetryable
	}
	ordered := make([]string, 0, len(requested))
	seen := make(map[string]bool, len(requested))
	for _, text := range requested {
		id := strings.ToLower(text)
		if !ids.Valid(id) || seen[id] {
			return nil, ErrNotRetryable
		}
		seen[id] = true
		ordered = append(ordered, id)
	}
	slices.Sort(ordered)
	q := s.DB(ctx)
	if err := featureLock(ctx, q, ws); err != nil {
		return nil, err
	}
	// Match the lock order of dispatch and destination archival.
	type binding struct {
		ID              string
		DispatchVersion int64
	}
	bindings, err := queryAll[binding](ctx, q, `SELECT dst.id,dst.dispatch_version FROM destinations dst WHERE dst.workspace_id=$1
		AND dst.archived_at IS NULL AND dst.verification_method NOT IN ('operator_test','local_enrollment')
		AND destination_proven(dst.verified_at,dst.verification_method,dst.proof_revision,dst.dispatch_version,dst.operator_proof_expires_at)
		AND EXISTS(SELECT FROM deliveries d WHERE (d.workspace_id,d.destination_id)=(dst.workspace_id,dst.id) AND d.id=ANY($2::uuid[]))
		ORDER BY dst.id FOR SHARE OF dst`, ws, ordered)
	if err != nil {
		return nil, err
	}
	revisions := make(map[string]int64, len(bindings))
	for _, dst := range bindings {
		revisions[dst.ID] = dst.DispatchVersion
	}
	// Lock every source before any delivery to serialize with bulk deletion.
	if _, err := q.Exec(ctx, `SELECT ev.id FROM events ev WHERE ev.workspace_id=$1 AND EXISTS(SELECT FROM deliveries d
		WHERE d.workspace_id=$1 AND d.id=ANY($2::uuid[]) AND d.event_id=ev.id) ORDER BY ev.id FOR KEY SHARE OF ev`, ws, ordered); err != nil {
		return nil, err
	}
	result := make([]api.Delivery, 0, len(ordered))
	for _, id := range ordered {
		var dest string
		var allowed bool
		err := q.QueryRow(ctx, `SELECT d.destination_id,d.status IN ('dead','cancelled') AND d.trigger IN ('route','replay')
			AND NOT d.release_original AND d.sequence_replay_item IS NULL
			AND NOT EXISTS(SELECT FROM delivery_attempts a WHERE (a.workspace_id,a.delivery_id)=(d.workspace_id,d.id))
			AND NOT EXISTS(SELECT FROM delivery_upgrade_holds h WHERE (h.workspace_id,h.delivery_id)=(d.workspace_id,d.id) AND h.settled_at IS NULL)
			FROM deliveries d WHERE workspace_id=$1 AND id=$2 AND event_id IS NOT NULL FOR NO KEY UPDATE OF d`, ws, id).Scan(&dest, &allowed)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, ErrNotRetryable
		}
		revision, ok := revisions[dest]
		if !ok {
			return nil, ErrDestinationBinding
		}
		if err := s.RetryReviewedDelivery(ctx, ws, id, revision, false); err != nil {
			return nil, err
		}
		row, err := s.GetDelivery(ctx, ws, id)
		if err != nil {
			return nil, err
		}
		result = append(result, *row)
	}
	return result, nil
}
