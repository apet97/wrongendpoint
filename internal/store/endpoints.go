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

var ErrActiveSecretLimit = errors.New("endpoint exceeds the active signing key limit")

const endpointFields = `e.id, e.project_id, e.name, e.description, e.token, e.response_status, e.response_headers, e.response_body,
	e.response_delay_ms, e.verification, e.reject_invalid, e.request_schema, e.redaction, e.retention_days, e.max_body_bytes,
	e.rate_limit_per_sec,e.ip_allowlist, e.paused, e.archived_at, e.created_at, e.updated_at,e.expires_at`

const endpointCols = endpointFields + `, (SELECT count(*) FROM endpoint_secrets s WHERE s.endpoint_id = e.id AND coalesce(s.expires_at,'infinity') > now())::int AS secret_count`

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
	return queryOne[api.Endpoint](ctx, s.DB(ctx), `SELECT `+endpointCols+` FROM endpoints e WHERE e.workspace_id = $1 AND e.id = $2`, ws, id)
}

func (s *Store) CountEndpoints(ctx context.Context, ws string) (int, error) {
	var n int
	err := s.DB(ctx).QueryRow(ctx, `SELECT count(*) FROM endpoints WHERE workspace_id = $1 AND archived_at IS NULL`, ws).Scan(&n)
	return n, err
}

func (s *Store) CreateEndpoint(ctx context.Context, db DBTX, ws, createdBy string, e *api.Endpoint) (*api.Endpoint, error) {
	if e.ResponseHeaders == nil {
		e.ResponseHeaders = map[string]string{}
	}
	return queryOne[api.Endpoint](ctx, db, `INSERT INTO endpoints AS e (id, workspace_id, project_id, name, description, token, response_status,
		response_headers, response_body, response_delay_ms, verification, reject_invalid, request_schema, redaction, retention_days,
		max_body_bytes, rate_limit_per_sec, created_by,ip_allowlist,expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18,coalesce($19,'{}'::text[]),$20) RETURNING `+endpointCols,
		ids.New(), ws, e.ProjectID, e.Name, e.Description, e.Token, e.ResponseStatus, e.ResponseHeaders, e.ResponseBody, e.ResponseDelayMs,
		e.Verification, e.RejectInvalid, e.RequestSchema, e.Redaction, e.RetentionDays, e.MaxBodyBytes, e.RateLimitPerSec, nullable(createdBy), e.IPAllowlist, e.ExpiresAt)
}

func (s *Store) UpdateEndpoint(ctx context.Context, ws string, e *api.Endpoint, b api.EndpointPatch) (*api.Endpoint, error) {
	var c changes
	c.set(b.ProjectID != nil, "project_id", e.ProjectID)
	c.set(b.Name != nil, "name", e.Name)
	c.set(b.Description != nil, "description", e.Description)
	c.set(b.ResponseStatus != nil, "response_status", e.ResponseStatus)
	c.set(b.ResponseHeaders != nil, "response_headers", e.ResponseHeaders)
	c.set(b.ResponseBody != nil, "response_body", e.ResponseBody)
	c.set(b.ResponseDelayMs != nil, "response_delay_ms", e.ResponseDelayMs)
	c.set(b.Verification != nil, "verification", e.Verification)
	c.set(b.RejectInvalid != nil, "reject_invalid", e.RejectInvalid)
	c.set(b.RequestSchema != nil, "request_schema", e.RequestSchema)
	c.set(b.Redaction != nil, "redaction", e.Redaction)
	c.set(b.RetentionDays != nil, "retention_days", e.RetentionDays)
	c.set(b.MaxBodyBytes != nil, "max_body_bytes", e.MaxBodyBytes)
	c.set(b.RateLimitPerSec != nil, "rate_limit_per_sec", e.RateLimitPerSec)
	c.set(b.IPAllowlist != nil, "ip_allowlist", e.IPAllowlist)
	c.set(b.Paused != nil, "paused", e.Paused)
	c.set(b.Archived != nil, "archived_at", e.ArchivedAt)
	if err := c.update(ctx, s.DB(ctx), "endpoints", ws, e.ID); err != nil {
		return nil, err
	}
	return s.GetEndpoint(ctx, ws, e.ID)
}

func (s *Store) DeleteEndpoint(ctx context.Context, ws, id string) error {
	return affected(s.DB(ctx).Exec(ctx, `DELETE FROM endpoints WHERE workspace_id = $1 AND id = $2`, ws, id))
}

func (s *Store) RotateEndpointToken(ctx context.Context, ws, id, token string) (*api.Endpoint, error) {
	return queryOne[api.Endpoint](ctx, s.DB(ctx), `UPDATE endpoints AS e SET token = $3, updated_at = now() WHERE e.workspace_id = $1 AND e.id = $2 RETURNING `+endpointCols, ws, id, token)
}

func secretContext(ws, endpointID string) string { return "endpoint_secret:" + ws + ":" + endpointID }

func (s *Store) AddEndpointSecret(ctx context.Context, db DBTX, ws, endpointID, label, value, useClass string, expiresAt *time.Time) (*api.EndpointSecret, error) {
	ct, err := s.Box.Seal([]byte(value), secretContext(ws, endpointID))
	if err != nil {
		return nil, err
	}
	return queryOne[api.EndpointSecret](ctx, db, `INSERT INTO endpoint_secrets (id, workspace_id, endpoint_id, label, ciphertext, hint, expires_at,use_class)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id, generation, label, hint, created_at, expires_at,use_class`,
		ids.New(), ws, endpointID, label, ct, secrets.Hint(value), expiresAt, useClass)
}

func (s *Store) ListEndpointSecrets(ctx context.Context, ws, endpointID string) ([]api.EndpointSecret, error) {
	return queryAll[api.EndpointSecret](ctx, s.Pool, `SELECT id, generation, label, hint, created_at, expires_at,use_class FROM endpoint_secrets
		WHERE workspace_id = $1 AND endpoint_id = $2 ORDER BY id DESC`, ws, endpointID)
}

func (s *Store) DeleteEndpointSecret(ctx context.Context, ws, endpointID, id string) error {
	return affected(s.DB(ctx).Exec(ctx, `DELETE FROM endpoint_secrets WHERE workspace_id = $1 AND endpoint_id = $2 AND id = $3`, ws, endpointID, id))
}

// RotateEndpointSecret retires the old keys and inserts the new key in the
// same transaction. An immediate rotation therefore works even at capacity.
func (s *Store) RotateEndpointSecret(ctx context.Context, tx pgx.Tx, ws, endpointID, label, value, useClass string, hours *int) (*api.EndpointSecret, error) {
	if hours != nil {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM workspaces WHERE id=$1 FOR NO KEY UPDATE`, ws); err != nil {
			return nil, err
		}
		_, err := tx.Exec(ctx, `UPDATE endpoint_secrets SET expires_at = deadline.at
			FROM (SELECT statement_timestamp()+make_interval(hours => $3) AS at) deadline
			WHERE workspace_id=$1 AND endpoint_id=$2 AND use_class=$4 AND coalesce(expires_at,'infinity') > deadline.at`, ws, endpointID, *hours, useClass)
		if err != nil {
			return nil, mapErr(err)
		}
	}
	return s.AddEndpointSecret(ctx, tx, ws, endpointID, label, value, useClass, nil)
}

func (s *Store) ActiveEndpointSecrets(ctx context.Context, ws, endpointID string) ([]signature.Secret, error) {
	return s.activeEndpointSecrets(ctx, s.DB(ctx), ws, endpointID, false)
}

func (s *Store) TestSigningEndpointSecrets(ctx context.Context, ws, endpointID string) ([]signature.Secret, error) {
	return s.activeEndpointSecrets(ctx, s.DB(ctx), ws, endpointID, true)
}

func (s *Store) activeEndpointSecrets(ctx context.Context, db DBTX, ws, endpointID string, testSigning bool) ([]signature.Secret, error) {
	// Existing installations may have exceeded the limit before overlapping
	// rotations were bounded. Refuse admission before opening any key until
	// the operator retires keys or performs an immediate rotation.
	const maxActive = 5
	type encryptedKey struct {
		ID         string
		Generation int64
		ExpiresAt  *time.Time
		Ciphertext []byte
		UseClass   string
	}
	keys, err := queryAll[encryptedKey](ctx, db, `SELECT id, generation, expires_at, ciphertext,use_class FROM (
		SELECT id, generation, expires_at, ciphertext,use_class FROM endpoint_secrets
		WHERE workspace_id=$1 AND endpoint_id=$2 AND (NOT $4 OR use_class='test_signing') AND coalesce(expires_at,'infinity') > statement_timestamp()
		ORDER BY coalesce(expires_at,'infinity') LIMIT $3) active ORDER BY (use_class='test_signing') DESC, id DESC`, ws, endpointID, maxActive+1, testSigning)
	if err != nil {
		return nil, err
	}
	if len(keys) > maxActive {
		return nil, ErrActiveSecretLimit
	}
	out := make([]signature.Secret, 0, len(keys))
	for _, key := range keys {
		plain, err := s.Box.Open(key.Ciphertext, secretContext(ws, endpointID))
		if err != nil {
			return nil, err
		}
		out = append(out, signature.Secret{ID: key.ID, Value: string(plain), Generation: key.Generation, ExpiresAt: key.ExpiresAt, UseClass: key.UseClass})
	}
	return out, nil
}

type IngestEndpoint struct {
	api.Endpoint
	WorkspaceID      string
	WsMaxBodyBytes   int
	WsIngestRate     int
	WsMaxEvents      int64
	WsMaxStorage     int64
	WsRetentionDays  int
	WorkspaceExpired bool
	ApprovalRevision int64
}

func (s *Store) IngestEndpointByToken(ctx context.Context, token string) (*IngestEndpoint, error) {
	return queryOne[IngestEndpoint](ctx, s.DB(ctx), `SELECT `+endpointFields+`, e.workspace_id, w.approval_revision, w.max_body_bytes AS ws_max_body_bytes,
		w.ingest_rate_per_sec AS ws_ingest_rate, w.max_events AS ws_max_events, w.max_storage_bytes AS ws_max_storage,
		w.retention_days AS ws_retention_days, (w.expires_at IS NOT NULL AND w.expires_at < now()) AS workspace_expired
		FROM endpoints e JOIN workspaces w ON w.id = e.workspace_id WHERE e.token = $1`, token)
}

type IngestRoute struct {
	api.Route
	Destinations []IngestDestination `db:"-"`
}

type IngestDestination struct {
	DispatchVersion    int64
	RouteID            string
	ID                 string
	Name               string
	URL                string
	RetryPolicy        api.RetryPolicy
	Usable             bool
	VerificationMethod string
}

func (s *Store) IngestRoutes(ctx context.Context, ws, endpointID string, requireVerified bool) ([]IngestRoute, error) {
	routes, err := queryAll[IngestRoute](ctx, s.DB(ctx), `SELECT r.id, r.endpoint_id, r.name, r.enabled, r.position, r.filter, r.transform, r.cel_mode, r.gateway, r.revision, r.created_at, r.updated_at
		FROM routes r WHERE r.workspace_id = $1 AND r.endpoint_id = $2 AND r.enabled ORDER BY r.position, r.id`, ws, endpointID)
	if err != nil || len(routes) == 0 {
		return routes, err
	}
	dests, err := queryAll[IngestDestination](ctx, s.DB(ctx), `SELECT rd.route_id, d.id, d.name, d.url, d.retry_policy, d.dispatch_version,d.verification_method,
		(d.archived_at IS NULL AND d.verification_method<>'operator_test' AND (NOT $3 OR destination_proven(d.verified_at,d.verification_method,d.proof_revision,d.dispatch_version))) AS usable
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

func (s *Store) EventRedaction(ctx context.Context, ws, eventID string) (api.Redaction, error) {
	var r api.Redaction
	err := s.DB(ctx).QueryRow(ctx, `SELECT e.redaction FROM events ev JOIN endpoints e ON e.id = ev.endpoint_id
		WHERE ev.workspace_id = $1 AND ev.id = $2`, ws, eventID).Scan(&r)
	if errors.Is(err, pgx.ErrNoRows) {
		return api.Redaction{}, nil
	}
	return r, err
}
