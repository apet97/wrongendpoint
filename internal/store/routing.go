package store

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/pkg/api"
)

type DestinationRow struct {
	api.Destination
	ConsecutiveFailures int
	CircuitState        string
	OpenUntil           *time.Time
	LastSuccessAt       *time.Time
	LastFailureAt       *time.Time
	LastError           string
	Pending             int64
	Running             int64
	Dead                int64
	PositiveProof       bool
}

const destinationCols = `destination_proven(d.verified_at,d.verification_method,d.proof_revision,d.dispatch_version,d.operator_proof_expires_at) AS positive_proof,
	d.dispatch_version,d.id, d.project_id, d.name, d.description, d.url, d.auth_type, d.auth_hint, d.timeout_ms, d.max_concurrency,
	d.rate_limit_per_sec, d.retry_policy, d.paused, d.verified_at, d.verification_method, d.verification_code, d.archived_at,
	CASE WHEN d.proof_revision=d.dispatch_version THEN CASE WHEN d.verification_method='operator_test' THEN d.operator_proof_expires_at
		ELSE d.verified_at + interval '720 hours' END END AS verification_expires_at,
	CASE WHEN br.destination_id IS NOT NULL THEN jsonb_build_object('consecutive_failures',br.threshold,'cooldown_seconds',br.cooldown) END AS circuit_breaker,
 CASE WHEN br.destination_id IS NULL THEN 'disabled' WHEN br.open_until IS NULL THEN 'closed' WHEN br.open_until>now() THEN 'open' ELSE 'half_open' END AS circuit_state,br.open_until,
 d.created_at, d.updated_at, st.consecutive_failures, st.last_success_at, st.last_failure_at, st.last_error,
	(SELECT count(*) FROM deliveries x WHERE x.destination_id = d.id AND x.status = 'pending') AS pending,
	(SELECT count(*) FROM deliveries x WHERE x.destination_id = d.id AND x.status = 'running') AS running,
	(SELECT count(*) FROM deliveries x WHERE x.destination_id = d.id AND x.status = 'dead') AS dead`

const destinationFrom = ` FROM destinations d JOIN destination_state st ON st.destination_id = d.id LEFT JOIN destination_breakers br ON br.destination_id=d.id `

func (r *DestinationRow) finish(requireVerified bool) *api.Destination {
	d := &r.Destination
	d.Verified = r.PositiveProof || (!requireVerified && d.VerificationMethod != "operator_test" && d.VerificationMethod != "local_enrollment")
	h := api.DestinationHealth{
		ConsecutiveFailures: r.ConsecutiveFailures, LastSuccessAt: r.LastSuccessAt, LastFailureAt: r.LastFailureAt,
		CircuitState: r.CircuitState, OpenUntil: r.OpenUntil, LastError: summaryDiagnostic(r.LastError), Pending: r.Pending, Running: r.Running, Dead: r.Dead,
	}
	switch {
	case d.Paused:
		h.State = "paused"
	case r.LastSuccessAt == nil && r.LastFailureAt == nil:
		h.State = "unknown"
	case r.ConsecutiveFailures == 0:
		h.State = "healthy"
	case r.ConsecutiveFailures < 5:
		h.State = "degraded"
	default:
		h.State = "failing"
	}
	d.Health = h
	return d
}

type DestinationFilter struct {
	ProjectID       string
	IncludeArchived bool
}

func (s *Store) ListDestinations(ctx context.Context, ws string, f DestinationFilter, requireVerified bool, p PageParams) (api.Page[api.Destination], error) {
	limit := p.limit()
	rows, err := queryAll[DestinationRow](ctx, s.Pool, `SELECT `+destinationCols+destinationFrom+`
		WHERE d.workspace_id = $1 AND ($2::uuid IS NULL OR d.id < $2) AND ($3::uuid IS NULL OR d.project_id = $3)
		AND ($4 OR d.archived_at IS NULL) ORDER BY d.id DESC LIMIT $5`, ws, nullable(p.Cursor), nullable(f.ProjectID), f.IncludeArchived, limit+1)
	if err != nil {
		return api.Page[api.Destination]{}, err
	}
	out := make([]api.Destination, len(rows))
	for i := range rows {
		out[i] = *rows[i].finish(requireVerified)
	}
	return page(out, limit, func(d api.Destination) string { return d.ID }), nil
}

func (s *Store) GetDestination(ctx context.Context, ws, id string, requireVerified bool) (*api.Destination, error) {
	row, err := queryOne[DestinationRow](ctx, s.DB(ctx), `SELECT `+destinationCols+destinationFrom+` WHERE d.workspace_id = $1 AND d.id = $2`, ws, id)
	if err != nil {
		return nil, err
	}
	return row.finish(requireVerified), nil
}

func (s *Store) CountDestinations(ctx context.Context, ws string) (int, error) {
	var n int
	err := s.DB(ctx).QueryRow(ctx, `SELECT count(*) FROM destinations WHERE workspace_id = $1 AND archived_at IS NULL`, ws).Scan(&n)
	return n, err
}

func destinationAuthContext(ws, id string) string { return "destination_auth:" + ws + ":" + id }

func (s *Store) sealAuth(ws, id string, auth *api.DestinationAuth) ([]byte, error) {
	if auth == nil || auth.Type == "" || auth.Type == "none" {
		return nil, nil
	}
	raw, err := json.Marshal(auth)
	if err != nil {
		return nil, err
	}
	return s.Box.Seal(raw, destinationAuthContext(ws, id))
}

func (s *Store) CreateDestination(ctx context.Context, ws string, d *api.Destination, auth *api.DestinationAuth, verified bool, method string) (string, error) {
	id := ids.New()
	ct, err := s.sealAuth(ws, id, auth)
	if err != nil {
		return "", err
	}
	err = s.Tx(ctx, func(tx pgx.Tx) error {
		var verifiedAt *time.Time
		if verified {
			now := time.Now()
			verifiedAt = &now
		}
		if _, err := tx.Exec(ctx, `INSERT INTO destinations (id, workspace_id, project_id, name, description, url, auth_type, auth_ciphertext,
			auth_hint, timeout_ms, max_concurrency, rate_limit_per_sec, retry_policy, verification_code, verified_at, verification_method)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)`,
			id, ws, d.ProjectID, d.Name, d.Description, d.URL, d.AuthType, ct, d.AuthHint, d.TimeoutMs, d.MaxConcurrency,
			d.RateLimitPerSec, d.RetryPolicy, d.VerificationCode, verifiedAt, method); err != nil {
			return mapErr(err)
		}
		_, err := tx.Exec(ctx, `INSERT INTO destination_state (destination_id, workspace_id) VALUES ($1, $2)`, id, ws)
		if err != nil {
			return err
		}
		return setBreaker(ctx, tx, id, d.CircuitBreaker)
	})
	return id, err
}

func (s *Store) UpdateDestination(ctx context.Context, ws string, d *api.Destination, b api.DestinationPatch, resetVerification bool) error {
	var c changes
	if auth := b.Auth; auth != nil {
		ct, err := s.sealAuth(ws, d.ID, auth)
		if err != nil {
			return err
		}
		c.set(true, "auth_type", d.AuthType)
		c.set(true, "auth_ciphertext", ct)
		c.set(true, "auth_hint", d.AuthHint)
	}
	c.set(b.ProjectID != nil, "project_id", d.ProjectID)
	c.set(b.Name != nil, "name", d.Name)
	c.set(b.Description != nil, "description", d.Description)
	c.set(b.URL != nil, "url", d.URL)
	c.set(b.TimeoutMs != nil, "timeout_ms", d.TimeoutMs)
	c.set(b.MaxConcurrency != nil, "max_concurrency", d.MaxConcurrency)
	c.set(b.RateLimitPerSec != nil, "rate_limit_per_sec", d.RateLimitPerSec)
	c.set(b.RetryPolicy != nil, "retry_policy", d.RetryPolicy)
	c.set(b.Paused != nil, "paused", d.Paused)
	c.set(b.Archived != nil, "archived_at", d.ArchivedAt)
	c.set(resetVerification, "verified_at", d.VerifiedAt)
	c.set(resetVerification, "verification_method", d.VerificationMethod)
	if err := c.update(ctx, s.DB(ctx), "destinations", ws, d.ID); err != nil {
		return err
	}
	return setBreaker(ctx, s.DB(ctx), d.ID, b.CircuitBreaker)
}

func (s *Store) MarkDestinationVerified(ctx context.Context, ws, id, url, method string, revision int64) (bool, error) {
	tag, err := s.Pool.Exec(ctx, `UPDATE destinations SET verified_at = statement_timestamp(), verification_method = $4,
		proof_revision=dispatch_version+1, updated_at = now()
		WHERE workspace_id=$1 AND id=$2 AND url=$3 AND dispatch_version=$5
		  AND archived_at IS NULL AND $4 IN ('challenge','well_known')`, ws, id, url, method, revision)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

var ErrVerificationBudget = errors.New("destination verification budget exhausted")

// ReserveVerification charges one probe before DNS or a connection. The
// transaction charges both scopes or neither, with a consistent lock order
// from the destination to the workspace counter and destination counter.
func (s *Store) ReserveVerification(ctx context.Context, ws, id string, revision int64) error {
	return s.Tx(ctx, func(tx pgx.Tx) error {
		var window time.Time
		err := tx.QueryRow(ctx, `SELECT date_bin('5 minutes',clock_timestamp(),'2000-01-01'::timestamptz)
			FROM destinations WHERE workspace_id=$1 AND id=$2 AND dispatch_version=$3 AND archived_at IS NULL
			FOR SHARE`, ws, id, revision).Scan(&window)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO verification_usage AS v(workspace_id,window_start,sends) VALUES ($1,$2,1)
			ON CONFLICT (workspace_id) DO UPDATE SET window_start=greatest(v.window_start,$2),
				sends=CASE WHEN v.window_start<$2 THEN 1 ELSE v.sends+1 END
			WHERE v.window_start<$2 OR v.sends<30`, ws, window)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrVerificationBudget
		}
		tag, err = tx.Exec(ctx, `UPDATE destination_state SET verification_window_start=greatest(verification_window_start,$3),
			verification_sends=CASE WHEN verification_window_start IS NULL OR verification_window_start<$3 THEN 1 ELSE verification_sends+1 END
			WHERE workspace_id=$1 AND destination_id=$2
			  AND (verification_window_start IS NULL OR verification_window_start<$3 OR verification_sends<6)`, ws, id, window)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrVerificationBudget
		}
		return nil
	})
}

func (s *Store) DeleteDestination(ctx context.Context, ws, id string) error {
	return s.Tx(ctx, func(tx pgx.Tx) error {
		var existing int
		err := tx.QueryRow(ctx, `SELECT 1 FROM destinations WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, ws, id).Scan(&existing)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		var unresolved bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM deliveries d LEFT JOIN delivery_upgrade_holds h ON h.delivery_id=d.id
            WHERE d.workspace_id=$1 AND d.destination_id=$2 AND (h.delivery_id IS NOT NULL OR
             (d.event_id IS NULL AND d.completed_at IS NULL AND (d.status='held' OR EXISTS(SELECT FROM delivery_attempts a
                WHERE a.delivery_id=d.id AND a.transmission_reserved_at IS NOT NULL)))))`, ws, id).Scan(&unresolved)
		if err != nil {
			return err
		}
		if unresolved {
			return ErrConflict
		}
		return affected(tx.Exec(ctx, `DELETE FROM destinations WHERE workspace_id=$1 AND id=$2`, ws, id))
	})
}

// DestinationForDispatch reads the receiver, verification state and sealed credential
// in the same PostgreSQL statement snapshot.
func (s *Store) DestinationForDispatch(ctx context.Context, ws, id string, requireVerified bool) (*api.Destination, *api.DestinationAuth, error) {
	type dispatchRow struct {
		DestinationRow
		AuthCiphertext []byte
	}
	row, err := queryOne[dispatchRow](ctx, s.DB(ctx), `SELECT `+destinationCols+`,d.auth_ciphertext`+destinationFrom+` WHERE d.workspace_id=$1 AND d.id=$2`, ws, id)
	if err != nil {
		return nil, nil, err
	}
	d := row.finish(requireVerified)
	if !d.Verified || d.ArchivedAt != nil {
		return d, nil, nil
	}
	auth, err := s.openAuth(ws, d.ID, d.AuthType, row.AuthCiphertext)
	return d, auth, err
}

var ErrDestinationBinding = errors.New("the actual receiver is outside the verified destination resource")
var ErrDestinationCapacity = errors.New("the destination or workspace has no eligible dispatch slots")

// A challenge at the registered destination grants that exact resource. A
// well-known proof explicitly represents origin-wide authority. An operator
// test attests to exactly one POST resource, including its raw query.
func destinationResourceAllows(bound, proof, target, method string) bool {
	registered, err := url.Parse(bound)
	if err != nil {
		return false
	}
	actual, err := url.Parse(target)
	if err != nil || actual.User != nil || actual.Fragment != "" {
		return false
	}
	if origin := outbound.OriginOf(bound); origin == "" || origin != outbound.OriginOf(target) {
		return false
	}
	switch proof {
	case "operator_test":
		if method != http.MethodPost {
			return false
		}
		fallthrough
	case "challenge", "local_enrollment", "built_in_sink":
		return registered.RequestURI() == actual.RequestURI()
	default:
		return true
	}
}

// BeginDestinationTransmission gives synchronous operations the same checked
// owner, capacity slots, rate accounting and durable attempt as workers.
func (s *Store) BeginDestinationTransmission(ctx context.Context, ws, id string, version int64, action, target, method string, protected bool) (*ClaimedDelivery, string, error) {
	owner, worker := ids.New(), "sync:"+ids.New()
	var claimed *ClaimedDelivery
	err := s.Atomic(ctx, func(ctx context.Context) error {
		tx := s.DB(ctx)
		tag, err := tx.Exec(ctx, `INSERT INTO deliveries(id,workspace_id,destination_id,destination_version,trigger,status,
            max_attempts,next_attempt_at,deadline_at,synchronous_action,execution_approval)
            SELECT $1,workspace_id,id,dispatch_version,'synchronous','pending',1,now(),now()+interval '1 minute',$5,$6
            FROM destinations WHERE workspace_id=$2 AND id=$3 AND dispatch_version=$4 AND archived_at IS NULL`,
			owner, ws, id, version, action, executionApproval(ctx))
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrDestinationBinding
		}
		claims, err := s.claimForDestination(ctx, id, worker, 1, 10*time.Second, owner)
		if err != nil {
			return err
		}
		if len(claims) != 1 {
			return ErrDestinationCapacity
		}
		claimed = &claims[0]
		ok, err := s.ReserveRenderedDeliveryTransmission(ctx, claimed, worker, protected, target, method)
		if err == nil && !ok {
			return ErrDestinationBinding
		}
		return err
	})
	return claimed, worker, err
}

func (s *Store) openAuth(ws, id, authType string, ct []byte) (*api.DestinationAuth, error) {
	if authType == "none" && len(ct) == 0 {
		return &api.DestinationAuth{Type: "none"}, nil
	}
	if len(ct) == 0 {
		return nil, errors.New("destination credentials are unavailable")
	}
	raw, err := s.Box.Open(ct, destinationAuthContext(ws, id))
	if err != nil {
		return nil, err
	}
	var auth api.DestinationAuth
	if err := json.Unmarshal(raw, &auth); err != nil {
		return nil, err
	}
	if auth.Type != authType {
		return nil, errors.New("stored destination credential type does not match its binding")
	}
	return &auth, nil
}

const routeCols = `r.id, r.endpoint_id, r.name, r.enabled, r.position, r.filter, r.transform, r.created_at, r.updated_at,
	(SELECT coalesce(array_agg(rd.destination_id::text ORDER BY rd.destination_id), '{}') FROM route_destinations rd WHERE rd.route_id = r.id) AS destination_ids`

func (s *Store) ListRoutes(ctx context.Context, ws, endpointID string, p PageParams) (api.Page[api.Route], error) {
	limit := p.limit()
	rows, err := queryAll[api.Route](ctx, s.DB(ctx), `SELECT `+routeCols+` FROM routes r
		WHERE r.workspace_id = $1 AND ($2::uuid IS NULL OR r.id < $2) AND ($3::uuid IS NULL OR r.endpoint_id = $3)
		ORDER BY r.id DESC LIMIT $4`, ws, nullable(p.Cursor), nullable(endpointID), limit+1)
	if err != nil {
		return api.Page[api.Route]{}, err
	}
	return page(rows, limit, func(r api.Route) string { return r.ID }), nil
}

func (s *Store) GetRoute(ctx context.Context, ws, id string) (*api.Route, error) {
	return queryOne[api.Route](ctx, s.DB(ctx), `SELECT `+routeCols+` FROM routes r WHERE r.workspace_id = $1 AND r.id = $2`, ws, id)
}

func (s *Store) CreateRoute(ctx context.Context, ws string, r *api.Route) (string, error) {
	id := ids.New()
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO routes (id, workspace_id, endpoint_id, name, enabled, position, filter, transform)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, id, ws, r.EndpointID, r.Name, r.Enabled, r.Position, r.Filter, r.Transform); err != nil {
			return mapErr(err)
		}
		return setRouteDestinations(ctx, tx, ws, id, r.DestinationIDs)
	})
	return id, err
}
func (s *Store) PatchRoute(ctx context.Context, ws string, r *api.Route, b api.RoutePatch) error {
	var c changes
	c.set(b.Name != nil, "name", r.Name)
	c.set(b.Enabled != nil, "enabled", r.Enabled)
	c.set(b.Position != nil, "position", r.Position)
	c.set(b.Filter != nil, "filter", r.Filter)
	c.set(b.Transform != nil, "transform", r.Transform)
	db := s.DB(ctx)
	if err := c.update(ctx, db, "routes", ws, r.ID); err != nil {
		return err
	}
	if b.DestinationIDs == nil {
		return nil
	}
	if _, err := db.Exec(ctx, `DELETE FROM route_destinations WHERE workspace_id=$1 AND route_id=$2`, ws, r.ID); err != nil {
		return err
	}
	return setRouteDestinations(ctx, db, ws, r.ID, r.DestinationIDs)
}
func setRouteDestinations(ctx context.Context, tx DBTX, ws, id string, dests []string) error {
	for _, destID := range dests {
		if _, err := tx.Exec(ctx, `INSERT INTO route_destinations (route_id, destination_id, workspace_id) VALUES ($1, $2, $3)
				ON CONFLICT DO NOTHING`, id, destID, ws); err != nil {
			return mapErr(err)
		}
	}
	return nil
}

func (s *Store) DeleteRoute(ctx context.Context, ws, id string) error {
	return affected(s.DB(ctx).Exec(ctx, `DELETE FROM routes WHERE workspace_id = $1 AND id = $2`, ws, id))
}

func (s *Store) RouteEndpointIDs(ctx context.Context, ws, destinationID string) ([]string, error) {
	rows, err := s.DB(ctx).Query(ctx, `SELECT DISTINCT r.endpoint_id::text FROM routes r JOIN route_destinations rd ON rd.route_id = r.id
		WHERE r.workspace_id = $1 AND rd.destination_id = $2`, ws, destinationID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
