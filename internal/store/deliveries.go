package store

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/pkg/api"
)

const deliveryCols = `dl.id, dl.event_id, dl.destination_id, ds.name AS destination_name, dl.route_id, dl.replay_id, dl.source_delivery_id,
	dl.trigger, dl.status, dl.attempt_count, dl.max_attempts, dl.next_attempt_at, dl.deadline_at, dl.last_status_code, dl.last_error,
	dl.last_error_kind, dl.manual_retries, (dl.request_override IS NOT NULL) AS modified, dl.created_at, dl.updated_at, dl.completed_at`

const deliveryFrom = ` FROM deliveries dl JOIN destinations ds ON ds.id = dl.destination_id `

// DeliveryFilter narrows delivery listings.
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
		WHERE dl.workspace_id = $1 AND ($2::uuid IS NULL OR dl.id < $2)
		AND ($3 = '' OR dl.status = $3)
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
	return page(rows, limit, func(d api.Delivery) string { return d.ID }), nil
}

func (s *Store) GetDelivery(ctx context.Context, ws, id string) (*api.Delivery, error) {
	return queryOne[api.Delivery](ctx, s.Pool, `SELECT `+deliveryCols+deliveryFrom+` WHERE dl.workspace_id = $1 AND dl.id = $2`, ws, id)
}

// AttemptRow is an attempt with its captured response bytes.
type AttemptRow struct {
	api.Attempt
	ResponseBodyRaw []byte `db:"response_body"`
}

func (s *Store) ListAttempts(ctx context.Context, ws, deliveryID string) ([]AttemptRow, error) {
	return queryAll[AttemptRow](ctx, s.Pool, `SELECT id, attempt, status, worker_id, started_at, finished_at, duration_ms, request_method,
		request_url, coalesce(request_headers, '[]'::jsonb) AS request_headers, request_body_size, response_status,
		coalesce(response_headers, '[]'::jsonb) AS response_headers, response_body, response_truncated, remote_addr, error_kind,
		error_message, will_retry
		FROM delivery_attempts WHERE workspace_id = $1 AND delivery_id = $2 ORDER BY attempt`, ws, deliveryID)
}

// DeliverySnapshot is the stored request definition of a delivery (for replays and previews).
type DeliverySnapshot struct {
	ID            string
	EventID       string
	DestinationID string
	RouteID       *string
	Status        string
	Transform     *rules.Transform
	Override      *RequestOverride `db:"request_override"`
	BodyOverride  []byte
}

func (s *Store) DeliverySnapshots(ctx context.Context, ws string, deliveryIDs []string) ([]DeliverySnapshot, error) {
	return queryAll[DeliverySnapshot](ctx, s.Pool, `SELECT id, event_id, destination_id, route_id, status, transform, request_override, body_override
		FROM deliveries WHERE workspace_id = $1 AND id = ANY($2::uuid[]) ORDER BY id`, ws, deliveryIDs)
}

// InsertDeliveries stores replay records and deliveries in one transaction.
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

// RetryDelivery re-queues a dead or cancelled delivery with a fresh retry budget. This is
// a retry of the same delivery (same identifier), not a replay.
//
// The event row is locked FOR KEY SHARE first, as the foreign key check of a new delivery
// does. Retention and event deletion lock the event FOR UPDATE before they check for open
// deliveries (see deleteEventsWithoutOpenDeliveries), so a retry and a deletion of the same
// event are serialized: either the retry sees no event (not found), or the deletion sees
// the re-opened delivery and keeps the event.
func (s *Store) RetryDelivery(ctx context.Context, ws, id string) error {
	return s.Tx(ctx, func(tx pgx.Tx) error {
		var one int
		err := tx.QueryRow(ctx, `SELECT 1 FROM deliveries dl JOIN events ev ON ev.id = dl.event_id
			WHERE dl.workspace_id = $1 AND dl.id = $2 FOR KEY SHARE OF ev`, ws, id).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return affected(tx.Exec(ctx, `UPDATE deliveries dl SET status = 'pending', next_attempt_at = now(), completed_at = NULL,
			max_attempts = dl.attempt_count + greatest(1, coalesce((ds.retry_policy->>'max_attempts')::int, 1)),
			deadline_at = now() + make_interval(secs => coalesce((ds.retry_policy->>'max_age_seconds')::int, 86400)),
			manual_retries = dl.manual_retries + 1, updated_at = now()
			FROM destinations ds
			WHERE ds.id = dl.destination_id AND dl.workspace_id = $1 AND dl.id = $2 AND dl.status IN ('dead', 'cancelled')`, ws, id))
	})
}

// supersedeAttempts closes attempt rows that are still 'running' although their delivery
// has left the running state. Callers append a condition that selects the deliveries.
// The reaper never sees such rows, because it looks only at running deliveries. If the
// worker of the attempt is still alive, its completion overwrites the row afterwards.
const supersedeAttempts = `UPDATE delivery_attempts a SET status = 'lost', finished_at = now(), error_kind = 'lost', will_retry = false,
	error_message = 'the delivery finished before this attempt reported an outcome; the destination may have received this request'
	WHERE a.status = 'running'`

// CancelDelivery stops a pending or running delivery. A request that is already in
// flight cannot be recalled; its outcome is still recorded on the attempt.
func (s *Store) CancelDelivery(ctx context.Context, ws, id string) error {
	return s.Tx(ctx, func(tx pgx.Tx) error {
		if err := affected(tx.Exec(ctx, `UPDATE deliveries SET status = 'cancelled', lease_owner = NULL, lease_expires_at = NULL,
			completed_at = now(), updated_at = now(), last_error = 'cancelled by user', last_error_kind = 'cancelled'
			WHERE workspace_id = $1 AND id = $2 AND status IN ('pending', 'running')`, ws, id)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, supersedeAttempts+` AND a.workspace_id = $1 AND a.delivery_id = $2`, ws, id)
		return err
	})
}

// CancelPendingForDestination cancels every queued delivery of a destination.
func (s *Store) CancelPendingForDestination(ctx context.Context, ws, destinationID, reason string) (cancelled int64, err error) {
	err = s.Tx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `UPDATE deliveries SET status = 'cancelled', lease_owner = NULL, lease_expires_at = NULL,
			completed_at = now(), updated_at = now(), last_error = $3, last_error_kind = 'cancelled'
			WHERE workspace_id = $1 AND destination_id = $2 AND status IN ('pending', 'running') RETURNING id::text`, ws, destinationID, reason)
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

// ---------------------------------------------------------------- queue operations
//
// These methods are used only by the delivery engine. They are not workspace-scoped
// because the engine serves every workspace; each row carries its workspace_id and the
// engine never mixes data between deliveries.

// claimLockClass namespaces the advisory locks that serialize claims per destination.
const claimLockClass = 0x5745 // "WE"

// ClaimedDelivery is a delivery leased to a worker, with the destination settings read
// under the same lock.
type ClaimedDelivery struct {
	ID           string
	WorkspaceID  string
	EventID      string
	Attempt      int `db:"attempt_count"`
	MaxAttempts  int
	DeadlineAt   time.Time
	CreatedAt    time.Time
	Transform    *rules.Transform
	Override     *RequestOverride `db:"request_override"`
	BodyOverride []byte
	AttemptID    string               `db:"-"`
	Dest         *ClaimDestination    `db:"-"`
	Auth         *api.DestinationAuth `db:"-"`
}

// ClaimDestination is the destination configuration at claim time.
type ClaimDestination struct {
	ID              string
	WorkspaceID     string
	URL             string
	AuthType        string
	AuthCiphertext  []byte
	TimeoutMs       int
	MaxConcurrency  int
	RateLimitPerSec float64
	RetryPolicy     api.RetryPolicy
	Paused          bool
	Archived        bool
	RateTat         time.Time
	Now             time.Time
}

// DueDestinations lists destinations that have at least one delivery ready to send.
func (s *Store) DueDestinations(ctx context.Context, limit int) ([]string, error) {
	rows, err := s.Pool.Query(ctx, `SELECT d.id::text FROM destinations d
		WHERE NOT d.paused AND d.archived_at IS NULL AND EXISTS (
			SELECT 1 FROM deliveries x WHERE x.destination_id = d.id AND x.status = 'pending' AND x.next_attempt_at <= now())
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// rateAllowance implements GCRA. It returns how many sends are allowed now and the
// normalized theoretical arrival time to advance from.
func rateAllowance(rate float64, tat, now time.Time) (allowed int, base time.Time, interval time.Duration) {
	interval = time.Duration(float64(time.Second) / rate)
	burst := math.Max(1, math.Ceil(rate)) // up to one second of sends may go out together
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

// ClaimForDestination leases up to max due deliveries of one destination to workerID.
//
// The whole claim runs in one short transaction under a per-destination advisory lock.
// Every transition into 'running' for the destination happens under that lock, so the
// running count read here cannot be exceeded by a concurrent claim: the per-destination
// concurrency limit holds across any number of worker processes.
//
// attempt_count is incremented at claim time, not at completion. A delivery that crashes
// its worker therefore still consumes an attempt and cannot loop forever.
func (s *Store) ClaimForDestination(ctx context.Context, destinationID, workerID string, max int, leaseMargin time.Duration) ([]ClaimedDelivery, error) {
	if max <= 0 {
		return nil, nil
	}
	var claimed []ClaimedDelivery
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1, hashtext($2))`, claimLockClass, destinationID).Scan(&locked); err != nil {
			return err
		}
		if !locked {
			return nil // another worker is claiming for this destination right now
		}
		dest, err := queryOne[ClaimDestination](ctx, tx, `SELECT d.id, d.workspace_id, d.url, d.auth_type, d.auth_ciphertext, d.timeout_ms,
			d.max_concurrency, d.rate_limit_per_sec, d.retry_policy, d.paused, (d.archived_at IS NOT NULL) AS archived, st.rate_tat, now() AS now
			FROM destinations d JOIN destination_state st ON st.destination_id = d.id WHERE d.id = $1`, destinationID)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if dest.Paused || dest.Archived {
			return nil
		}
		var running int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM deliveries WHERE destination_id = $1 AND status = 'running'`, destinationID).Scan(&running); err != nil {
			return err
		}
		capacity := min(max, dest.MaxConcurrency-running)
		var base time.Time
		var interval time.Duration
		if dest.RateLimitPerSec > 0 {
			var allowed int
			allowed, base, interval = rateAllowance(dest.RateLimitPerSec, dest.RateTat, dest.Now)
			capacity = min(capacity, allowed)
		}
		if capacity <= 0 {
			return nil
		}
		lease := time.Duration(dest.TimeoutMs)*time.Millisecond + leaseMargin
		claimed, err = queryAll[ClaimedDelivery](ctx, tx, `UPDATE deliveries d SET status = 'running', attempt_count = d.attempt_count + 1,
			lease_owner = $2, lease_expires_at = now() + $3::interval, updated_at = now()
			WHERE d.id IN (
				SELECT id FROM deliveries WHERE destination_id = $1 AND status = 'pending' AND next_attempt_at <= now()
				ORDER BY next_attempt_at, id LIMIT $4 FOR NO KEY UPDATE SKIP LOCKED)
			RETURNING d.id, d.workspace_id, d.event_id, d.attempt_count, d.max_attempts, d.deadline_at, d.created_at, d.transform,
				d.request_override, d.body_override`, destinationID, workerID, lease.String(), capacity)
		if err != nil || len(claimed) == 0 {
			return err
		}
		auth, err := s.openAuth(dest.WorkspaceID, dest.ID, dest.AuthType, dest.AuthCiphertext)
		if err != nil {
			// Undecryptable credentials are a configuration fault; deliver without auth is not an option.
			return err
		}
		b := &pgx.Batch{}
		for i := range claimed {
			claimed[i].AttemptID = ids.New()
			claimed[i].Dest = dest
			claimed[i].Auth = auth
			b.Queue(`INSERT INTO delivery_attempts (id, workspace_id, delivery_id, attempt, status, worker_id) VALUES ($1, $2, $3, $4, 'running', $5)`,
				claimed[i].AttemptID, claimed[i].WorkspaceID, claimed[i].ID, claimed[i].Attempt, workerID)
		}
		if dest.RateLimitPerSec > 0 {
			b.Queue(`UPDATE destination_state SET rate_tat = $2 WHERE destination_id = $1`, destinationID, base.Add(time.Duration(len(claimed))*interval))
		}
		return tx.SendBatch(ctx, b).Close()
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

// AttemptOutcome is the recorded result of one delivery attempt.
type AttemptOutcome struct {
	Status          string // succeeded | failed
	NextStatus      string // succeeded | pending | dead: the delivery state after this attempt
	NextAttemptAt   time.Time
	Duration        time.Duration
	RequestMethod   string
	RequestURL      string
	RequestHeaders  []api.Header
	RequestBodySize int
	ResponseStatus  *int
	ResponseHeaders []api.Header
	ResponseBody    []byte
	Truncated       bool
	RemoteAddr      string
	ErrorKind       string
	ErrorMessage    string
}

// CompleteAttempt records an attempt and advances the delivery.
//
// The delivery update is fenced on (status = running, lease_owner, attempt_count). When
// the fence does not match, the lease was lost: the delivery was reaped or cancelled in
// the meantime, and only the attempt row is updated. One exception: a late success is
// honored while the delivery is still pending or running, because a 2xx answer from the
// destination is a fact that no later attempt can change. This avoids needless duplicates
// and prevents a delivery from ending dead although the destination accepted it.
//
// It returns applied = false when the fence did not match.
func (s *Store) CompleteAttempt(ctx context.Context, c *ClaimedDelivery, workerID string, o AttemptOutcome) (applied bool, err error) {
	if o.RequestHeaders == nil {
		o.RequestHeaders = []api.Header{}
	}
	if o.ResponseHeaders == nil {
		o.ResponseHeaders = []api.Header{}
	}
	err = s.Tx(ctx, func(tx pgx.Tx) error {
		// Lock the delivery row before the attempt row. CancelDelivery, the reaper and the
		// late-success path lock in this order too; the opposite order can deadlock.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM deliveries WHERE id = $1 FOR NO KEY UPDATE`, c.ID); err != nil {
			return err
		}
		willRetry := o.NextStatus == "pending"
		if _, err := tx.Exec(ctx, `UPDATE delivery_attempts SET status = $2, finished_at = now(), duration_ms = $3, request_method = $4,
			request_url = $5, request_headers = $6, request_body_size = $7, response_status = $8, response_headers = $9, response_body = $10,
			response_truncated = $11, remote_addr = $12, error_kind = $13, error_message = $14, will_retry = $15
			WHERE id = $1 AND status IN ('running', 'lost')`,
			c.AttemptID, o.Status, int(o.Duration.Milliseconds()), o.RequestMethod, o.RequestURL, o.RequestHeaders, o.RequestBodySize,
			o.ResponseStatus, o.ResponseHeaders, o.ResponseBody, o.Truncated, o.RemoteAddr, o.ErrorKind, o.ErrorMessage, willRetry); err != nil {
			return err
		}
		nextAt := o.NextAttemptAt
		if nextAt.IsZero() {
			nextAt = time.Now()
		}
		tag, err := tx.Exec(ctx, `UPDATE deliveries SET status = $4, lease_owner = NULL, lease_expires_at = NULL, next_attempt_at = $5,
			last_status_code = $6, last_error = $7, last_error_kind = $8, updated_at = now(),
			completed_at = CASE WHEN $4 IN ('succeeded', 'dead') THEN now() END
			WHERE id = $1 AND status = 'running' AND lease_owner = $2 AND attempt_count = $3`,
			c.ID, workerID, c.Attempt, o.NextStatus, nextAt, o.ResponseStatus, o.ErrorMessage, o.ErrorKind)
		if err != nil {
			return err
		}
		applied = tag.RowsAffected() == 1
		if !applied && o.Status == "succeeded" {
			// Late success. The lease was lost, but the destination accepted this delivery.
			// That fact is final, whatever happened since: the delivery may wait for a retry
			// or a newer attempt may be in flight. Mark it succeeded and drop the lease. A
			// newer attempt then fails its own fence and records only its attempt row.
			// Dead and cancelled deliveries are left as they are; the attempt row still shows
			// the success.
			if _, err := tx.Exec(ctx, `UPDATE deliveries SET status = 'succeeded', lease_owner = NULL, lease_expires_at = NULL,
				last_status_code = $2, last_error = '', last_error_kind = '', completed_at = now(), updated_at = now()
				WHERE id = $1 AND status IN ('pending', 'running')`, c.ID, o.ResponseStatus); err != nil {
				return err
			}
			// A newer attempt may never report (its worker can be gone), and the reaper only
			// looks at running deliveries. Close its row now. If that worker is alive, its own
			// completion overwrites the row with the real outcome.
			if _, err := tx.Exec(ctx, supersedeAttempts+` AND a.delivery_id = $1 AND a.id <> $2`, c.ID, c.AttemptID); err != nil {
				return err
			}
		}
		if o.Status == "succeeded" {
			_, err = tx.Exec(ctx, `UPDATE destination_state SET consecutive_failures = 0, last_success_at = now(), last_error = '' WHERE destination_id = $1`, c.Dest.ID)
		} else {
			msg := o.ErrorMessage
			if len(msg) > 500 {
				msg = msg[:500]
			}
			_, err = tx.Exec(ctx, `UPDATE destination_state SET consecutive_failures = consecutive_failures + 1, last_failure_at = now(), last_error = $2 WHERE destination_id = $1`, c.Dest.ID, msg)
		}
		return err
	})
	return applied, err
}

// ReapedDelivery identifies a delivery whose lease expired.
type ReapedDelivery struct {
	ID          string
	WorkspaceID string
	Status      string
}

// ReapExpiredLeases recovers deliveries whose worker stopped without recording an
// outcome. The attempt is marked 'lost' (the destination may or may not have received the
// request) and the delivery is re-queued with backoff, or dead-lettered when no attempts
// remain. This is the step that makes delivery at-least-once across worker crashes.
func (s *Store) ReapExpiredLeases(ctx context.Context, limit int) ([]ReapedDelivery, error) {
	return queryAll[ReapedDelivery](ctx, s.Pool, `WITH expired AS (
			SELECT dl.id FROM deliveries dl WHERE dl.status = 'running' AND dl.lease_expires_at < now()
			ORDER BY dl.lease_expires_at LIMIT $1 FOR NO KEY UPDATE SKIP LOCKED),
		upd AS (
			UPDATE deliveries dl SET
				status = CASE WHEN dl.attempt_count >= dl.max_attempts THEN 'dead' ELSE 'pending' END,
				lease_owner = NULL, lease_expires_at = NULL,
				next_attempt_at = now() + make_interval(secs => least(
					coalesce((ds.retry_policy->>'max_backoff_ms')::float8, 3600000),
					coalesce((ds.retry_policy->>'initial_backoff_ms')::float8, 5000)
						* power(coalesce((ds.retry_policy->>'multiplier')::float8, 2), least(dl.attempt_count - 1, 30))) / 1000.0),
				last_error = 'the worker stopped before recording the outcome of the attempt', last_error_kind = 'lost',
				completed_at = CASE WHEN dl.attempt_count >= dl.max_attempts THEN now() END, updated_at = now()
			FROM expired, destinations ds WHERE dl.id = expired.id AND ds.id = dl.destination_id
			RETURNING dl.id, dl.workspace_id, dl.attempt_count, dl.status),
		att AS (
			UPDATE delivery_attempts a SET status = 'lost', finished_at = now(), error_kind = 'lost',
				error_message = 'the worker stopped before recording the outcome; the destination may have received this request',
				will_retry = (upd.status = 'pending')
			FROM upd WHERE a.delivery_id = upd.id AND a.attempt = upd.attempt_count AND a.status = 'running')
		SELECT id, workspace_id, status FROM upd`, limit)
}

// QueueDepth is the instance-wide queue state for metrics.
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
