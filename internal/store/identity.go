package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
)

const userCols = `id, email, name, is_instance_admin, is_demo, created_at, mfa_enabled`

type UserAuth struct {
	api.User
	PasswordHash    string
	OIDCProvisioned bool
	DisabledAt      *time.Time
}

func SetupComplete(ctx context.Context, db DBTX) (bool, error) {
	var complete bool
	err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE is_instance_admin AND NOT is_demo)
		OR EXISTS(SELECT 1 FROM execution_cutover WHERE recovery_required)`).Scan(&complete)
	return complete, err
}

func (s *Store) CreateUser(ctx context.Context, db DBTX, email, name, passwordHash string, instanceAdmin, demo bool) (*api.User, error) {
	return queryOne[api.User](ctx, db, `INSERT INTO users (id, email, name, password_hash, is_instance_admin, is_demo)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING `+userCols, ids.New(), email, name, passwordHash, instanceAdmin, demo)
}

func (s *Store) UserByEmail(ctx context.Context, email string) (*UserAuth, error) {
	return queryOne[UserAuth](ctx, s.Pool, `SELECT `+userCols+`, password_hash, disabled_at,oidc_provisioned FROM users WHERE lower(email) = lower($1)`, email)
}

func (s *Store) UserByID(ctx context.Context, id string) (*UserAuth, error) {
	return queryOne[UserAuth](ctx, s.DB(ctx), `SELECT `+userCols+`, password_hash, disabled_at,oidc_provisioned FROM users WHERE id = $1`, id)
}

func (s *Store) UpdateUser(ctx context.Context, id string, name *string, passwordHash *string) error {
	return affected(s.Pool.Exec(ctx, `UPDATE users SET name = coalesce($2, name), password_hash = coalesce($3, password_hash) WHERE id = $1`, id, name, passwordHash))
}

type SessionUser struct {
	IsInstanceAdmin bool
	MFAVerified     bool
	SessionID       string
	UserID          string
	Email           string
	Name            string
	IsDemo          bool
	ExpiresAt       time.Time
	LastSeenAt      time.Time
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

func (s *Store) SessionByHash(ctx context.Context, tokenHash []byte, recordUse bool) (*SessionUser, error) {
	su, err := queryOne[SessionUser](ctx, s.DB(ctx), `SELECT s.id AS session_id, u.id AS user_id, u.email, u.name, u.is_demo, u.is_instance_admin, s.expires_at, s.last_seen_at,s.mfa_verified
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = $1 AND s.expires_at > clock_timestamp() AND u.disabled_at IS NULL`, tokenHash)
	if err != nil {
		return nil, err
	}
	if recordUse && time.Since(su.LastSeenAt) > time.Minute {
		_, _ = s.DB(ctx).Exec(ctx, `UPDATE sessions SET last_seen_at = now() WHERE id = $1`, su.SessionID)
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

func (s *Store) DeleteOtherSessions(ctx context.Context, userID, keepSessionID string) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1 AND id <> $2`, userID, keepSessionID)
	return err
}

const workspaceCols = `w.id, w.name, w.retention_days, w.max_events, w.max_storage_bytes, w.max_body_bytes, w.max_endpoints,
	w.max_destinations, w.max_mocks, w.ingest_rate_per_sec,w.require_mfa,w.encrypt_events, w.is_demo, w.expires_at, w.created_at, w.updated_at`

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

func (s *Store) WorkspaceForUser(ctx context.Context, workspaceID, userID string) (*api.Workspace, error) {
	return queryOne[api.Workspace](ctx, s.DB(ctx), `SELECT `+workspaceCols+`, m.role FROM workspaces w
		JOIN memberships m ON m.workspace_id = w.id WHERE w.id = $1 AND m.user_id = $2`, workspaceID, userID)
}

func (s *Store) PatchWorkspace(ctx context.Context, w *api.Workspace, fields map[string]any) error {
	var c changes
	for _, field := range []struct {
		name  string
		value any
	}{{"encrypt_events", w.EncryptEvents}, {"require_mfa", w.RequireMFA}, {"name", w.Name}, {"retention_days", w.RetentionDays}, {"max_events", w.MaxEvents}, {"max_storage_bytes", w.MaxStorageBytes}, {"max_body_bytes", w.MaxBodyBytes}, {"ingest_rate_per_sec", w.IngestRatePerSec}, {"max_endpoints", w.MaxEndpoints}, {"max_destinations", w.MaxDestinations}, {"max_mocks", w.MaxMocks}} {
		_, ok := fields[field.name]
		c.set(ok, field.name, field.value)
	}
	return c.update(ctx, s.DB(ctx), "workspaces", w.ID, w.ID)
}

func (s *Store) DeleteWorkspace(ctx context.Context, workspaceID, actor, request string) error {
	return s.Atomic(ctx, func(ctx context.Context) error {
		if _, err := s.DB(ctx).Exec(ctx, `select set_config('wrongendpoint.actor',$1,true),set_config('wrongendpoint.request',$2,true)`, actor, request); err != nil {
			return err
		}
		return affected(s.DB(ctx).Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, workspaceID))
	})
}

func (s *Store) InstallationAudit(ctx context.Context, p PageParams) (api.Page[api.InstallationAuditEntry], error) {
	limit := p.limit()
	rows, err := queryAll[api.InstallationAuditEntry](ctx, s.DB(ctx), `SELECT id, actor_id, action, workspace_id, request_id, created_at FROM installation_audit WHERE ($1::uuid IS NULL OR (created_at,id) < (SELECT created_at,id FROM installation_audit WHERE id=$1)) ORDER BY created_at DESC,id DESC LIMIT $2`, nullable(p.Cursor), limit+1)
	return page(rows, limit, func(r api.InstallationAuditEntry) string { return r.ID }), err
}

func (s *Store) WorkspaceUsage(ctx context.Context, ws string) (*api.WorkspaceUsage, error) {
	return queryOne[api.WorkspaceUsage](ctx, s.Pool, `SELECT u.event_count, u.storage_bytes, w.max_events, w.max_storage_bytes,
		(SELECT count(*) FROM endpoints WHERE workspace_id = w.id AND archived_at IS NULL)::int AS endpoint_count,
		(SELECT count(*) FROM destinations WHERE workspace_id = w.id AND archived_at IS NULL)::int AS destination_count,
		(SELECT count(*) FROM mocks WHERE workspace_id = w.id)::int AS mock_count,
		(SELECT count(*) FROM deliveries WHERE workspace_id = w.id AND connector_id IS NULL AND status IN ('pending', 'running')) AS pending_count,
		(SELECT count(*) FROM deliveries WHERE workspace_id = w.id AND connector_id IS NULL AND status = 'dead') AS dead_count
		FROM workspaces w JOIN workspace_usage u ON u.workspace_id = w.id WHERE w.id = $1`, ws)
}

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

const invitationCols = `id, email, role, created_at, expires_at, accepted_at`

func (s *Store) CreateInvitation(ctx context.Context, ws, email, role string, tokenHash []byte, invitedBy string, ttl time.Duration) (*api.Invitation, error) {
	return queryOne[api.Invitation](ctx, s.DB(ctx), `INSERT INTO invitations (id, workspace_id, email, role, token_hash, invited_by, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, now() + $7::interval) RETURNING `+invitationCols, ids.New(), ws, email, role, tokenHash, nullable(invitedBy), ttl.String())
}

func (s *Store) ListInvitations(ctx context.Context, ws string) ([]api.Invitation, error) {
	return queryAll[api.Invitation](ctx, s.DB(ctx), `SELECT `+invitationCols+` FROM invitations
		WHERE workspace_id = $1 AND revoked_at IS NULL AND accepted_at IS NULL AND expires_at > now() ORDER BY id DESC LIMIT 200`, ws)
}

func (s *Store) RevokeInvitation(ctx context.Context, ws, id string) error {
	return affected(s.DB(ctx).Exec(ctx, `UPDATE invitations SET revoked_at = now() WHERE workspace_id = $1 AND id = $2 AND revoked_at IS NULL AND accepted_at IS NULL`, ws, id))
}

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

const tokenCols = `approval_required,id, name, prefix, scopes, user_id, created_at, expires_at, revoked_at, last_used_at`

func (s *Store) CreateToken(ctx context.Context, ws, userID, name, secret string, scopes []string, expiresAt *time.Time, approvalRequired bool) (*api.APIToken, error) {
	hash := ids.Hash(secret)
	if approvalRequired {
		hash = approvalTokenHash(hash)
	}
	return queryOne[api.APIToken](ctx, s.DB(ctx), `INSERT INTO api_tokens (id, workspace_id, user_id, name, prefix, token_hash, scopes, expires_at,approval_required)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8,$9) RETURNING `+tokenCols, ids.New(), ws, userID, name, ids.Prefix(secret), hash, scopes, expiresAt, approvalRequired)
}

func (s *Store) ListTokens(ctx context.Context, ws string) ([]api.APIToken, error) {
	return queryAll[api.APIToken](ctx, s.DB(ctx), `SELECT `+tokenCols+` FROM api_tokens WHERE workspace_id = $1 AND revoked_at IS NULL ORDER BY id DESC LIMIT 500`, ws)
}

func (s *Store) GetToken(ctx context.Context, ws, id string) (*api.APIToken, error) {
	return queryOne[api.APIToken](ctx, s.DB(ctx), `SELECT `+tokenCols+` FROM api_tokens WHERE workspace_id = $1 AND id = $2`, ws, id)
}

func (s *Store) RevokeToken(ctx context.Context, ws, id string) error {
	return affected(s.DB(ctx).Exec(ctx, `UPDATE api_tokens SET revoked_at = now() WHERE workspace_id = $1 AND id = $2 AND revoked_at IS NULL`, ws, id))
}

func (s *Store) RotateToken(ctx context.Context, ws, id, newSecret string) (*api.APIToken, error) {
	return queryOne[api.APIToken](ctx, s.DB(ctx), `UPDATE api_tokens SET token_hash = CASE WHEN approval_required THEN $5::bytea ELSE $3::bytea END, prefix = $4, last_used_at = NULL
		WHERE workspace_id = $1 AND id = $2 AND revoked_at IS NULL RETURNING `+tokenCols, ws, id, ids.Hash(newSecret), ids.Prefix(newSecret), approvalTokenHash(ids.Hash(newSecret)))
}

type TokenPrincipal struct {
	ApprovalRequired bool
	TokenID          string
	WorkspaceID      string
	UserID           string
	Name             string
	Scopes           []string
	Role             string
	IsDemo           bool
	LastUsedAt       *time.Time
}

func approvalTokenHash(hash []byte) []byte { return ids.Hash("approval-only/v1\x00" + string(hash)) }

func (s *Store) TokenByHash(ctx context.Context, hash []byte, recordUse bool) (*TokenPrincipal, error) {
	tp, err := queryOne[TokenPrincipal](ctx, s.DB(ctx), `SELECT t.approval_required,t.id AS token_id, t.workspace_id, t.user_id, t.name, t.scopes, m.role, w.is_demo, t.last_used_at
		FROM api_tokens t
		JOIN memberships m ON m.workspace_id = t.workspace_id AND m.user_id = t.user_id
		JOIN users u ON u.id = t.user_id
		JOIN workspaces w ON w.id = t.workspace_id
		WHERE ((t.token_hash = $1 AND NOT t.approval_required) OR (t.token_hash=$2 AND t.approval_required)) AND t.revoked_at IS NULL AND (t.expires_at IS NULL OR t.expires_at > clock_timestamp()) AND u.disabled_at IS NULL`, hash, approvalTokenHash(hash))
	if err != nil {
		return nil, err
	}
	if recordUse && (tp.LastUsedAt == nil || time.Since(*tp.LastUsedAt) > time.Minute) {
		_, _ = s.DB(ctx).Exec(ctx, `UPDATE api_tokens SET last_used_at = now() WHERE id = $1`, tp.TokenID)
	}
	return tp, nil
}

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

func (s *Store) ListProjects(ctx context.Context, ws string) ([]api.Project, error) {
	return queryAll[api.Project](ctx, s.DB(ctx), `SELECT id, name, description, created_at FROM projects WHERE workspace_id = $1 ORDER BY name LIMIT 500`, ws)
}

func (s *Store) CountProjectsForCreate(ctx context.Context, ws string) (int, error) {
	db := s.DB(ctx)
	if _, err := db.Exec(ctx, `SELECT 1 FROM workspaces WHERE id=$1 FOR UPDATE`, ws); err != nil {
		return 0, err
	}
	var n int
	err := db.QueryRow(ctx, `SELECT count(*) FROM projects WHERE workspace_id=$1`, ws).Scan(&n)
	return n, err
}
func (s *Store) CreateProject(ctx context.Context, ws, name, description string) (*api.Project, error) {
	return queryOne[api.Project](ctx, s.DB(ctx), `INSERT INTO projects (id, workspace_id, name, description) VALUES ($1, $2, $3, $4)
		RETURNING id, name, description, created_at`, ids.New(), ws, name, description)
}

func (s *Store) GetProject(ctx context.Context, ws, id string) (*api.Project, error) {
	return queryOne[api.Project](ctx, s.DB(ctx), `SELECT id,name,description,created_at FROM projects WHERE workspace_id=$1 AND id=$2`, ws, id)
}

func (s *Store) UpdateProject(ctx context.Context, ws, id string, name, description *string) (*api.Project, error) {
	var c changes
	c.set(name != nil, "name", name)
	c.set(description != nil, "description", description)
	if len(c.fields) > 0 {
		if err := c.update(ctx, s.DB(ctx), "projects", ws, id); err != nil {
			return nil, err
		}
	}
	return s.GetProject(ctx, ws, id)
}

func (s *Store) DeleteProject(ctx context.Context, ws, id string) error {
	return affected(s.DB(ctx).Exec(ctx, `DELETE FROM projects WHERE workspace_id = $1 AND id = $2`, ws, id))
}

func (s *Store) ProjectExists(ctx context.Context, ws, id string) (bool, error) {
	var ok bool
	err := s.DB(ctx).QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM projects WHERE workspace_id = $1 AND id = $2)`, ws, id).Scan(&ok)
	return ok, err
}
