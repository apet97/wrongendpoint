package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/wrongendpoint/wrongendpoint/internal/ids"
	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

const userCols = `id, email, name, is_instance_admin, is_demo, created_at`

// UserAuth is a user row with its credential hash.
type UserAuth struct {
	api.User
	PasswordHash string
	DisabledAt   *time.Time
}

func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE NOT is_demo`).Scan(&n)
	return n, err
}

func (s *Store) CreateUser(ctx context.Context, db DBTX, email, name, passwordHash string, instanceAdmin, demo bool) (*api.User, error) {
	return queryOne[api.User](ctx, db, `INSERT INTO users (id, email, name, password_hash, is_instance_admin, is_demo)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING `+userCols, ids.New(), email, name, passwordHash, instanceAdmin, demo)
}

func (s *Store) UserByEmail(ctx context.Context, email string) (*UserAuth, error) {
	return queryOne[UserAuth](ctx, s.Pool, `SELECT `+userCols+`, password_hash, disabled_at FROM users WHERE lower(email) = lower($1)`, email)
}

func (s *Store) UserByID(ctx context.Context, id string) (*UserAuth, error) {
	return queryOne[UserAuth](ctx, s.Pool, `SELECT `+userCols+`, password_hash, disabled_at FROM users WHERE id = $1`, id)
}

func (s *Store) UpdateUser(ctx context.Context, id string, name *string, passwordHash *string) error {
	return affected(s.Pool.Exec(ctx, `UPDATE users SET name = coalesce($2, name), password_hash = coalesce($3, password_hash) WHERE id = $1`, id, name, passwordHash))
}

// ---- sessions

// SessionUser is an authenticated browser session.
type SessionUser struct {
	SessionID  string
	UserID     string
	Email      string
	Name       string
	IsDemo     bool
	ExpiresAt  time.Time
	LastSeenAt time.Time
}

func (s *Store) CreateSession(ctx context.Context, db DBTX, userID string, tokenHash []byte, ip, userAgent string, ttl time.Duration) (string, error) {
	id := ids.New()
	if len(userAgent) > 400 {
		userAgent = userAgent[:400]
	}
	_, err := db.Exec(ctx, `INSERT INTO sessions (id, token_hash, user_id, ip, user_agent, expires_at) VALUES ($1, $2, $3, $4, $5, now() + $6::interval)`,
		id, tokenHash, userID, ip, userAgent, ttl.String())
	return id, err
}

// SessionByHash returns the live session for a token hash. last_seen_at is refreshed at
// most once a minute to keep the row cold.
func (s *Store) SessionByHash(ctx context.Context, tokenHash []byte) (*SessionUser, error) {
	su, err := queryOne[SessionUser](ctx, s.Pool, `SELECT s.id AS session_id, u.id AS user_id, u.email, u.name, u.is_demo, s.expires_at, s.last_seen_at
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = $1 AND s.expires_at > now() AND u.disabled_at IS NULL`, tokenHash)
	if err != nil {
		return nil, err
	}
	if time.Since(su.LastSeenAt) > time.Minute {
		_, _ = s.Pool.Exec(ctx, `UPDATE sessions SET last_seen_at = now() WHERE id = $1`, su.SessionID)
	}
	return su, nil
}

func (s *Store) ListSessions(ctx context.Context, userID string) ([]api.Session, error) {
	return queryAll[api.Session](ctx, s.Pool, `SELECT id, ip, user_agent, created_at, last_seen_at, expires_at FROM sessions
		WHERE user_id = $1 AND expires_at > now() ORDER BY last_seen_at DESC LIMIT 100`, userID)
}

func (s *Store) DeleteSession(ctx context.Context, userID, sessionID string) error {
	return affected(s.Pool.Exec(ctx, `DELETE FROM sessions WHERE id = $1 AND user_id = $2`, sessionID, userID))
}

// DeleteOtherSessions signs a user out everywhere except the given session.
func (s *Store) DeleteOtherSessions(ctx context.Context, userID, keepSessionID string) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1 AND id <> $2`, userID, keepSessionID)
	return err
}

// ---- workspaces

const workspaceCols = `w.id, w.name, w.retention_days, w.max_events, w.max_storage_bytes, w.max_body_bytes, w.max_endpoints,
	w.max_destinations, w.max_mocks, w.ingest_rate_per_sec, w.is_demo, w.expires_at, w.created_at, w.updated_at`

// WorkspaceDefaults are instance-level defaults applied to new workspaces.
type WorkspaceDefaults struct {
	RetentionDays    int
	MaxEvents        int64
	MaxStorageBytes  int64
	MaxBodyBytes     int
	IngestRatePerSec int
	Demo             bool
	ExpiresAt        *time.Time
}

func (s *Store) CreateWorkspace(ctx context.Context, db DBTX, name, ownerID string, d WorkspaceDefaults) (*api.Workspace, error) {
	id := ids.New()
	if _, err := db.Exec(ctx, `INSERT INTO workspaces (id, name, retention_days, max_events, max_storage_bytes, max_body_bytes, ingest_rate_per_sec, is_demo, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, id, name, d.RetentionDays, d.MaxEvents, d.MaxStorageBytes, d.MaxBodyBytes, d.IngestRatePerSec, d.Demo, d.ExpiresAt); err != nil {
		return nil, err
	}
	if _, err := db.Exec(ctx, `INSERT INTO workspace_usage (workspace_id) VALUES ($1)`, id); err != nil {
		return nil, err
	}
	if _, err := db.Exec(ctx, `INSERT INTO memberships (workspace_id, user_id, role) VALUES ($1, $2, 'owner')`, id, ownerID); err != nil {
		return nil, err
	}
	return queryOne[api.Workspace](ctx, db, `SELECT `+workspaceCols+`, 'owner' AS role FROM workspaces w WHERE w.id = $1`, id)
}

func (s *Store) WorkspacesForUser(ctx context.Context, userID string) ([]api.Workspace, error) {
	return queryAll[api.Workspace](ctx, s.Pool, `SELECT `+workspaceCols+`, m.role FROM workspaces w
		JOIN memberships m ON m.workspace_id = w.id WHERE m.user_id = $1 ORDER BY w.created_at, w.id`, userID)
}

// WorkspaceForUser returns the workspace with the user's role, or ErrNotFound when the
// user is not a member. This is the membership check behind every session request.
func (s *Store) WorkspaceForUser(ctx context.Context, workspaceID, userID string) (*api.Workspace, error) {
	return queryOne[api.Workspace](ctx, s.Pool, `SELECT `+workspaceCols+`, m.role FROM workspaces w
		JOIN memberships m ON m.workspace_id = w.id WHERE w.id = $1 AND m.user_id = $2`, workspaceID, userID)
}

func (s *Store) UpdateWorkspace(ctx context.Context, w *api.Workspace) error {
	return affected(s.Pool.Exec(ctx, `UPDATE workspaces SET name = $2, retention_days = $3, max_events = $4, max_storage_bytes = $5,
		max_body_bytes = $6, ingest_rate_per_sec = $7, max_endpoints = $8, max_destinations = $9, max_mocks = $10, updated_at = now() WHERE id = $1`,
		w.ID, w.Name, w.RetentionDays, w.MaxEvents, w.MaxStorageBytes, w.MaxBodyBytes, w.IngestRatePerSec, w.MaxEndpoints, w.MaxDestinations, w.MaxMocks))
}

func (s *Store) DeleteWorkspace(ctx context.Context, workspaceID string) error {
	return affected(s.Pool.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, workspaceID))
}

func (s *Store) WorkspaceUsage(ctx context.Context, ws string) (*api.WorkspaceUsage, error) {
	return queryOne[api.WorkspaceUsage](ctx, s.Pool, `SELECT u.event_count, u.storage_bytes, w.max_events, w.max_storage_bytes,
		(SELECT count(*) FROM endpoints WHERE workspace_id = w.id AND archived_at IS NULL)::int AS endpoint_count,
		(SELECT count(*) FROM destinations WHERE workspace_id = w.id AND archived_at IS NULL)::int AS destination_count,
		(SELECT count(*) FROM mocks WHERE workspace_id = w.id)::int AS mock_count,
		(SELECT count(*) FROM deliveries WHERE workspace_id = w.id AND status IN ('pending', 'running')) AS pending_count,
		(SELECT count(*) FROM deliveries WHERE workspace_id = w.id AND status = 'dead') AS dead_count
		FROM workspaces w JOIN workspace_usage u ON u.workspace_id = w.id WHERE w.id = $1`, ws)
}

// ---- members

func (s *Store) ListMembers(ctx context.Context, ws string) ([]api.Member, error) {
	return queryAll[api.Member](ctx, s.Pool, `SELECT m.user_id, u.email, u.name, m.role, m.created_at FROM memberships m
		JOIN users u ON u.id = m.user_id WHERE m.workspace_id = $1 ORDER BY m.created_at, m.user_id`, ws)
}

func (s *Store) MemberRole(ctx context.Context, db DBTX, ws, userID string) (string, error) {
	var role string
	err := db.QueryRow(ctx, `SELECT role FROM memberships WHERE workspace_id = $1 AND user_id = $2 FOR UPDATE`, ws, userID).Scan(&role)
	if err == pgx.ErrNoRows {
		return "", ErrNotFound
	}
	return role, err
}

func (s *Store) CountOwners(ctx context.Context, db DBTX, ws string) (int, error) {
	var n int
	err := db.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM memberships WHERE workspace_id = $1 AND role = 'owner' FOR UPDATE) o`, ws).Scan(&n)
	return n, err
}

func (s *Store) SetMemberRole(ctx context.Context, db DBTX, ws, userID, role string) error {
	return affected(db.Exec(ctx, `UPDATE memberships SET role = $3 WHERE workspace_id = $1 AND user_id = $2`, ws, userID, role))
}

// RemoveMember deletes the membership and every API token the user created in the workspace.
func (s *Store) RemoveMember(ctx context.Context, db DBTX, ws, userID string) error {
	if err := affected(db.Exec(ctx, `DELETE FROM memberships WHERE workspace_id = $1 AND user_id = $2`, ws, userID)); err != nil {
		return err
	}
	_, err := db.Exec(ctx, `UPDATE api_tokens SET revoked_at = now() WHERE workspace_id = $1 AND user_id = $2 AND revoked_at IS NULL`, ws, userID)
	return err
}

func (s *Store) AddMember(ctx context.Context, db DBTX, ws, userID, role string) error {
	_, err := db.Exec(ctx, `INSERT INTO memberships (workspace_id, user_id, role) VALUES ($1, $2, $3)
		ON CONFLICT (workspace_id, user_id) DO NOTHING`, ws, userID, role)
	return err
}

// ---- invitations

const invitationCols = `id, email, role, created_at, expires_at, accepted_at`

func (s *Store) CreateInvitation(ctx context.Context, ws, email, role string, tokenHash []byte, invitedBy string, ttl time.Duration) (*api.Invitation, error) {
	return queryOne[api.Invitation](ctx, s.Pool, `INSERT INTO invitations (id, workspace_id, email, role, token_hash, invited_by, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, now() + $7::interval) RETURNING `+invitationCols, ids.New(), ws, email, role, tokenHash, nullable(invitedBy), ttl.String())
}

func (s *Store) ListInvitations(ctx context.Context, ws string) ([]api.Invitation, error) {
	return queryAll[api.Invitation](ctx, s.Pool, `SELECT `+invitationCols+` FROM invitations
		WHERE workspace_id = $1 AND revoked_at IS NULL AND accepted_at IS NULL AND expires_at > now() ORDER BY id DESC LIMIT 200`, ws)
}

func (s *Store) RevokeInvitation(ctx context.Context, ws, id string) error {
	return affected(s.Pool.Exec(ctx, `UPDATE invitations SET revoked_at = now() WHERE workspace_id = $1 AND id = $2 AND revoked_at IS NULL AND accepted_at IS NULL`, ws, id))
}

// PendingInvitation is an invitation that can still be accepted.
type PendingInvitation struct {
	ID            string
	WorkspaceID   string
	WorkspaceName string
	Email         string
	Role          string
	ExpiresAt     time.Time
}

func (s *Store) InvitationByHash(ctx context.Context, db DBTX, tokenHash []byte, forUpdate bool) (*PendingInvitation, error) {
	q := `SELECT i.id, i.workspace_id, w.name AS workspace_name, i.email, i.role, i.expires_at FROM invitations i
		JOIN workspaces w ON w.id = i.workspace_id
		WHERE i.token_hash = $1 AND i.revoked_at IS NULL AND i.accepted_at IS NULL AND i.expires_at > now()`
	if forUpdate {
		q += ` FOR UPDATE OF i`
	}
	return queryOne[PendingInvitation](ctx, db, q, tokenHash)
}

func (s *Store) MarkInvitationAccepted(ctx context.Context, db DBTX, id string) error {
	return affected(db.Exec(ctx, `UPDATE invitations SET accepted_at = now() WHERE id = $1 AND accepted_at IS NULL`, id))
}

// ---- API tokens

const tokenCols = `id, name, prefix, scopes, user_id, created_at, expires_at, revoked_at, last_used_at`

func (s *Store) CreateToken(ctx context.Context, ws, userID, name, secret string, scopes []string, expiresAt *time.Time) (*api.APIToken, error) {
	return queryOne[api.APIToken](ctx, s.Pool, `INSERT INTO api_tokens (id, workspace_id, user_id, name, prefix, token_hash, scopes, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING `+tokenCols, ids.New(), ws, userID, name, ids.Prefix(secret), ids.Hash(secret), scopes, expiresAt)
}

func (s *Store) ListTokens(ctx context.Context, ws string) ([]api.APIToken, error) {
	return queryAll[api.APIToken](ctx, s.Pool, `SELECT `+tokenCols+` FROM api_tokens WHERE workspace_id = $1 AND revoked_at IS NULL ORDER BY id DESC LIMIT 500`, ws)
}

func (s *Store) GetToken(ctx context.Context, ws, id string) (*api.APIToken, error) {
	return queryOne[api.APIToken](ctx, s.Pool, `SELECT `+tokenCols+` FROM api_tokens WHERE workspace_id = $1 AND id = $2`, ws, id)
}

func (s *Store) RevokeToken(ctx context.Context, ws, id string) error {
	return affected(s.Pool.Exec(ctx, `UPDATE api_tokens SET revoked_at = now() WHERE workspace_id = $1 AND id = $2 AND revoked_at IS NULL`, ws, id))
}

// RotateToken replaces the secret of a token. The old secret stops working immediately.
func (s *Store) RotateToken(ctx context.Context, ws, id, newSecret string) (*api.APIToken, error) {
	return queryOne[api.APIToken](ctx, s.Pool, `UPDATE api_tokens SET token_hash = $3, prefix = $4, last_used_at = NULL
		WHERE workspace_id = $1 AND id = $2 AND revoked_at IS NULL RETURNING `+tokenCols, ws, id, ids.Hash(newSecret), ids.Prefix(newSecret))
}

// TokenPrincipal is the identity behind a valid API token.
type TokenPrincipal struct {
	TokenID     string
	WorkspaceID string
	UserID      string
	Name        string
	Scopes      []string
	Role        string // current role of the owning user in the workspace
	IsDemo      bool
	LastUsedAt  *time.Time
}

// TokenByHash resolves a token. The join on memberships means a token dies with its
// owner's membership, and its role tracks the owner's current role.
func (s *Store) TokenByHash(ctx context.Context, hash []byte) (*TokenPrincipal, error) {
	tp, err := queryOne[TokenPrincipal](ctx, s.Pool, `SELECT t.id AS token_id, t.workspace_id, t.user_id, t.name, t.scopes, m.role, w.is_demo, t.last_used_at
		FROM api_tokens t
		JOIN memberships m ON m.workspace_id = t.workspace_id AND m.user_id = t.user_id
		JOIN users u ON u.id = t.user_id
		JOIN workspaces w ON w.id = t.workspace_id
		WHERE t.token_hash = $1 AND t.revoked_at IS NULL AND (t.expires_at IS NULL OR t.expires_at > now()) AND u.disabled_at IS NULL`, hash)
	if err != nil {
		return nil, err
	}
	if tp.LastUsedAt == nil || time.Since(*tp.LastUsedAt) > time.Minute {
		_, _ = s.Pool.Exec(ctx, `UPDATE api_tokens SET last_used_at = now() WHERE id = $1`, tp.TokenID)
	}
	return tp, nil
}

// ---- audit

// AuditRecord is one entry to append to the audit log.
type AuditRecord struct {
	WorkspaceID string
	ActorType   string
	ActorID     string
	ActorLabel  string
	Action      string
	TargetType  string
	TargetID    string
	Detail      map[string]any
	IP          string
	RequestID   string
}

func (s *Store) InsertAudit(ctx context.Context, db DBTX, r AuditRecord) error {
	if r.Detail == nil {
		r.Detail = map[string]any{}
	}
	_, err := db.Exec(ctx, `INSERT INTO audit_log (id, workspace_id, actor_type, actor_id, actor_label, action, target_type, target_id, detail, ip, request_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		ids.New(), r.WorkspaceID, r.ActorType, nullable(r.ActorID), r.ActorLabel, r.Action, r.TargetType, r.TargetID, r.Detail, r.IP, r.RequestID)
	return err
}

func (s *Store) ListAudit(ctx context.Context, ws string, action string, p PageParams) (api.Page[api.AuditEntry], error) {
	limit := p.limit()
	rows, err := queryAll[api.AuditEntry](ctx, s.Pool, `SELECT id, actor_type, actor_id, actor_label, action, target_type, target_id, detail, ip, request_id, created_at
		FROM audit_log WHERE workspace_id = $1 AND ($2::uuid IS NULL OR id < $2) AND ($3 = '' OR action LIKE $3 || '%')
		ORDER BY id DESC LIMIT $4`, ws, nullable(p.Cursor), action, limit+1)
	if err != nil {
		return api.Page[api.AuditEntry]{}, err
	}
	return page(rows, limit, func(e api.AuditEntry) string { return e.ID }), nil
}

// ---- projects

func (s *Store) ListProjects(ctx context.Context, ws string) ([]api.Project, error) {
	return queryAll[api.Project](ctx, s.Pool, `SELECT id, name, description, created_at FROM projects WHERE workspace_id = $1 ORDER BY name LIMIT 500`, ws)
}

func (s *Store) CreateProject(ctx context.Context, ws, name, description string) (*api.Project, error) {
	return queryOne[api.Project](ctx, s.Pool, `INSERT INTO projects (id, workspace_id, name, description) VALUES ($1, $2, $3, $4)
		RETURNING id, name, description, created_at`, ids.New(), ws, name, description)
}

func (s *Store) UpdateProject(ctx context.Context, ws, id string, name, description *string) (*api.Project, error) {
	return queryOne[api.Project](ctx, s.Pool, `UPDATE projects SET name = coalesce($3, name), description = coalesce($4, description)
		WHERE workspace_id = $1 AND id = $2 RETURNING id, name, description, created_at`, ws, id, name, description)
}

func (s *Store) DeleteProject(ctx context.Context, ws, id string) error {
	return affected(s.Pool.Exec(ctx, `DELETE FROM projects WHERE workspace_id = $1 AND id = $2`, ws, id))
}

// ProjectExists verifies that a project belongs to the workspace. It guards every write
// that stores a project reference.
func (s *Store) ProjectExists(ctx context.Context, ws, id string) (bool, error) {
	var ok bool
	err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM projects WHERE workspace_id = $1 AND id = $2)`, ws, id).Scan(&ok)
	return ok, err
}
