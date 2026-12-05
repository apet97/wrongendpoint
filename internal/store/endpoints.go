package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/secrets"
	"github.com/apet97/wrongendpoint/internal/signature"
	"github.com/apet97/wrongendpoint/pkg/api"
)

const endpointCols = `e.id, e.project_id, e.name, e.description, e.token, e.response_status, e.response_headers, e.response_body,
	e.response_delay_ms, e.verification, e.reject_invalid, e.request_schema, e.redaction, e.retention_days, e.max_body_bytes,
	e.rate_limit_per_sec, e.paused, e.archived_at, e.created_at, e.updated_at,
	(SELECT count(*) FROM endpoint_secrets s WHERE s.endpoint_id = e.id AND (s.expires_at IS NULL OR s.expires_at > now()))::int AS secret_count`

// EndpointFilter narrows endpoint listings.
type EndpointFilter struct {
	ProjectID       string
	IncludeArchived bool
}

func (s *Store) ListEndpoints(ctx context.Context, ws string, f EndpointFilter, p PageParams) (api.Page[api.Endpoint], error) {
	limit := p.limit()
	rows, err := queryAll[api.Endpoint](ctx, s.Pool, `SELECT `+endpointCols+` FROM endpoints e
		WHERE e.workspace_id = $1 AND ($2::uuid IS NULL OR e.id < $2) AND ($3::uuid IS NULL OR e.project_id = $3)
		AND ($4 OR e.archived_at IS NULL) ORDER BY e.id DESC LIMIT $5`, ws, nullable(p.Cursor), nullable(f.ProjectID), f.IncludeArchived, limit+1)
	if err != nil {
		return api.Page[api.Endpoint]{}, err
	}
	return page(rows, limit, func(e api.Endpoint) string { return e.ID }), nil
}

func (s *Store) GetEndpoint(ctx context.Context, ws, id string) (*api.Endpoint, error) {
	return queryOne[api.Endpoint](ctx, s.Pool, `SELECT `+endpointCols+` FROM endpoints e WHERE e.workspace_id = $1 AND e.id = $2`, ws, id)
}

func (s *Store) CountEndpoints(ctx context.Context, ws string) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM endpoints WHERE workspace_id = $1 AND archived_at IS NULL`, ws).Scan(&n)
	return n, err
}

func (s *Store) CreateEndpoint(ctx context.Context, db DBTX, ws, createdBy string, e *api.Endpoint) (*api.Endpoint, error) {
	if e.ResponseHeaders == nil {
		e.ResponseHeaders = map[string]string{}
	}
	return queryOne[api.Endpoint](ctx, db, `INSERT INTO endpoints AS e (id, workspace_id, project_id, name, description, token, response_status,
		response_headers, response_body, response_delay_ms, verification, reject_invalid, request_schema, redaction, retention_days,
		max_body_bytes, rate_limit_per_sec, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18) RETURNING `+endpointCols,
		ids.New(), ws, e.ProjectID, e.Name, e.Description, e.Token, e.ResponseStatus, e.ResponseHeaders, e.ResponseBody, e.ResponseDelayMs,
		e.Verification, e.RejectInvalid, e.RequestSchema, e.Redaction, e.RetentionDays, e.MaxBodyBytes, e.RateLimitPerSec, nullable(createdBy))
}

// UpdateEndpoint writes every mutable column of e.
func (s *Store) UpdateEndpoint(ctx context.Context, ws string, e *api.Endpoint) (*api.Endpoint, error) {
	return queryOne[api.Endpoint](ctx, s.Pool, `UPDATE endpoints AS e SET project_id = $3, name = $4, description = $5, response_status = $6,
		response_headers = $7, response_body = $8, response_delay_ms = $9, verification = $10, reject_invalid = $11, request_schema = $12,
		redaction = $13, retention_days = $14, max_body_bytes = $15, rate_limit_per_sec = $16, paused = $17, archived_at = $18, updated_at = now()
		WHERE e.workspace_id = $1 AND e.id = $2 RETURNING `+endpointCols,
		ws, e.ID, e.ProjectID, e.Name, e.Description, e.ResponseStatus, e.ResponseHeaders, e.ResponseBody, e.ResponseDelayMs, e.Verification,
		e.RejectInvalid, e.RequestSchema, e.Redaction, e.RetentionDays, e.MaxBodyBytes, e.RateLimitPerSec, e.Paused, e.ArchivedAt)
}

// DeleteEndpoint removes an endpoint with its events, routes and deliveries.
func (s *Store) DeleteEndpoint(ctx context.Context, ws, id string) error {
	return affected(s.Pool.Exec(ctx, `DELETE FROM endpoints WHERE workspace_id = $1 AND id = $2`, ws, id))
}

func (s *Store) RotateEndpointToken(ctx context.Context, ws, id, token string) (*api.Endpoint, error) {
	return queryOne[api.Endpoint](ctx, s.Pool, `UPDATE endpoints AS e SET token = $3, updated_at = now() WHERE e.workspace_id = $1 AND e.id = $2 RETURNING `+endpointCols, ws, id, token)
}

// ---- signing secrets

func secretContext(ws, endpointID string) string { return "endpoint_secret:" + ws + ":" + endpointID }

func (s *Store) AddEndpointSecret(ctx context.Context, db DBTX, ws, endpointID, label, value string, expiresAt *time.Time) (*api.EndpointSecret, error) {
	ct, err := s.Box.Seal([]byte(value), secretContext(ws, endpointID))
	if err != nil {
		return nil, err
	}
	return queryOne[api.EndpointSecret](ctx, db, `INSERT INTO endpoint_secrets (id, workspace_id, endpoint_id, label, ciphertext, hint, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id, label, hint, created_at, expires_at`,
		ids.New(), ws, endpointID, label, ct, secrets.Hint(value), expiresAt)
}

func (s *Store) ListEndpointSecrets(ctx context.Context, ws, endpointID string) ([]api.EndpointSecret, error) {
	return queryAll[api.EndpointSecret](ctx, s.Pool, `SELECT id, label, hint, created_at, expires_at FROM endpoint_secrets
		WHERE workspace_id = $1 AND endpoint_id = $2 ORDER BY id DESC`, ws, endpointID)
}

func (s *Store) DeleteEndpointSecret(ctx context.Context, ws, endpointID, id string) error {
	return affected(s.Pool.Exec(ctx, `DELETE FROM endpoint_secrets WHERE workspace_id = $1 AND endpoint_id = $2 AND id = $3`, ws, endpointID, id))
}

// ExpireOtherEndpointSecrets schedules every other secret of the endpoint to expire,
// which gives senders a grace period during rotation.
func (s *Store) ExpireOtherEndpointSecrets(ctx context.Context, db DBTX, ws, endpointID, keepID string, at time.Time) error {
	_, err := db.Exec(ctx, `UPDATE endpoint_secrets SET expires_at = $4 WHERE workspace_id = $1 AND endpoint_id = $2 AND id <> $3
		AND (expires_at IS NULL OR expires_at > $4)`, ws, endpointID, keepID, at)
	return err
}

// ActiveEndpointSecrets returns the decrypted, unexpired secrets, newest first.
func (s *Store) ActiveEndpointSecrets(ctx context.Context, ws, endpointID string) ([]signature.Secret, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id, ciphertext FROM endpoint_secrets
		WHERE workspace_id = $1 AND endpoint_id = $2 AND (expires_at IS NULL OR expires_at > now()) ORDER BY id DESC`, ws, endpointID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []signature.Secret
	for rows.Next() {
		var id string
		var ct []byte
		if err := rows.Scan(&id, &ct); err != nil {
			return nil, err
		}
		plain, err := s.Box.Open(ct, secretContext(ws, endpointID))
		if err != nil {
			return nil, err
		}
		out = append(out, signature.Secret{ID: id, Value: string(plain)})
	}
	return out, rows.Err()
}

// ---- ingest configuration

// IngestEndpoint is everything the ingest path needs to know about an endpoint.
type IngestEndpoint struct {
	api.Endpoint
	WorkspaceID      string
	WsMaxBodyBytes   int
	WsIngestRate     int
	WsMaxEvents      int64
	WsMaxStorage     int64
	WsRetentionDays  int
	WorkspaceExpired bool
}

// IngestEndpointByToken loads an endpoint by its public token. This is the only query
// that is not scoped by a caller-supplied workspace: the token itself is the capability.
func (s *Store) IngestEndpointByToken(ctx context.Context, token string) (*IngestEndpoint, error) {
	return queryOne[IngestEndpoint](ctx, s.Pool, `SELECT `+endpointCols+`, e.workspace_id, w.max_body_bytes AS ws_max_body_bytes,
		w.ingest_rate_per_sec AS ws_ingest_rate, w.max_events AS ws_max_events, w.max_storage_bytes AS ws_max_storage,
		w.retention_days AS ws_retention_days, (w.expires_at IS NOT NULL AND w.expires_at < now()) AS workspace_expired
		FROM endpoints e JOIN workspaces w ON w.id = e.workspace_id WHERE e.token = $1`, token)
}

// IngestRoute is an enabled route with the delivery parameters of its destinations.
type IngestRoute struct {
	api.Route
	Destinations []IngestDestination `db:"-"`
}

// IngestDestination carries what is needed to schedule a delivery.
type IngestDestination struct {
	RouteID     string
	ID          string
	Name        string
	URL         string
	RetryPolicy api.RetryPolicy
	Usable      bool // not archived and, when required, verified
}

// IngestRoutes returns the enabled routes of an endpoint in evaluation order.
func (s *Store) IngestRoutes(ctx context.Context, ws, endpointID string, requireVerified bool) ([]IngestRoute, error) {
	routes, err := queryAll[IngestRoute](ctx, s.Pool, `SELECT r.id, r.endpoint_id, r.name, r.enabled, r.position, r.filter, r.transform, r.created_at, r.updated_at
		FROM routes r WHERE r.workspace_id = $1 AND r.endpoint_id = $2 AND r.enabled ORDER BY r.position, r.id`, ws, endpointID)
	if err != nil || len(routes) == 0 {
		return routes, err
	}
	dests, err := queryAll[IngestDestination](ctx, s.Pool, `SELECT rd.route_id, d.id, d.name, d.url, d.retry_policy,
		(d.archived_at IS NULL AND (NOT $3 OR d.verified_at IS NOT NULL)) AS usable
		FROM route_destinations rd
		JOIN routes r ON r.id = rd.route_id AND r.workspace_id = rd.workspace_id
		JOIN destinations d ON d.id = rd.destination_id AND d.workspace_id = rd.workspace_id
		WHERE rd.workspace_id = $1 AND r.endpoint_id = $2 AND r.enabled ORDER BY d.id`, ws, endpointID, requireVerified)
	if err != nil {
		return nil, err
	}
	for i := range routes {
		routes[i].DestinationIDs = []string{}
		for _, d := range dests {
			if d.RouteID == routes[i].ID {
				routes[i].Destinations = append(routes[i].Destinations, d)
				routes[i].DestinationIDs = append(routes[i].DestinationIDs, d.ID)
			}
		}
	}
	return routes, nil
}

// EventRedaction returns the redaction settings of the endpoint that captured an event.
// Events recorded by a mock, and events whose endpoint is gone, have none.
func (s *Store) EventRedaction(ctx context.Context, ws, eventID string) (api.Redaction, error) {
	var r api.Redaction
	err := s.Pool.QueryRow(ctx, `SELECT e.redaction FROM events ev JOIN endpoints e ON e.id = ev.endpoint_id
		WHERE ev.workspace_id = $1 AND ev.id = $2`, ws, eventID).Scan(&r)
	if errors.Is(err, pgx.ErrNoRows) {
		return api.Redaction{}, nil
	}
	return r, err
}
