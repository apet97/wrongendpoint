package db

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// RecoverySelection is an independently reviewed allowlist from outside the backup.
type RecoverySelection struct {
	Memberships          []RecoveryMembership `json:"memberships"`
	RetainInstanceAdmins []string             `json:"retain_instance_admins"`
	Effects              []RecoveryEffect     `json:"effects"`
}

type RecoveryMembership struct {
	WorkspaceID string `json:"workspace_id"`
	UserID      string `json:"user_id"`
	Role        string `json:"role"`
}

type RecoveryEffect struct {
	WorkspaceID string `json:"workspace_id"`
	DeliveryID  string `json:"delivery_id"`
	AttemptID   string `json:"attempt_id"`
	Disposition string `json:"disposition"`
}

func (r *RecoverySelection) valid() bool {
	if r == nil || len(r.Memberships)+len(r.RetainInstanceAdmins)+len(r.Effects) > 100 {
		return false
	}
	validID := func(id string) bool {
		u, err := uuid.Parse(id)
		return err == nil && u != uuid.Nil && u.String() == id
	}
	seen := map[string]bool{}
	for _, m := range r.Memberships {
		key := m.WorkspaceID + "/" + m.UserID
		if !validID(m.WorkspaceID) || !validID(m.UserID) || seen[key] ||
			(m.Role != "owner" && m.Role != "admin" && m.Role != "member" && m.Role != "viewer") {
			return false
		}
		seen[key] = true
	}
	for _, id := range r.RetainInstanceAdmins {
		if !validID(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	for _, e := range r.Effects {
		if !validID(e.WorkspaceID) || !validID(e.DeliveryID) || !validID(e.AttemptID) || seen[e.DeliveryID] ||
			(e.Disposition != "applied" && e.Disposition != "no_effect") {
			return false
		}
		seen[e.DeliveryID] = true
	}
	return true
}

func reconcileRecovery(ctx context.Context, tx pgx.Tx, f Fence) error {
	r := f.Selection
	for _, stmt := range []string{
		`DELETE FROM sessions`,
		`DELETE FROM password_reset_links`,
		`DELETE FROM oidc_logins`,
		`UPDATE user_mfa SET challenge_hash=NULL,challenge_until=NULL,enrollment_session=NULL,enrollment_until=NULL WHERE challenge_hash IS NOT NULL OR enrollment_session IS NOT NULL`,
		`DELETE FROM action_approvals`,
		`DELETE FROM execution_approvals`,
		`UPDATE api_tokens SET revoked_at=clock_timestamp() WHERE revoked_at IS NULL`,
		`UPDATE invitations SET revoked_at=clock_timestamp() WHERE revoked_at IS NULL AND accepted_at IS NULL`,
		`UPDATE connector_bindings SET revoked_at=clock_timestamp() WHERE revoked_at IS NULL`,
		`UPDATE auth_profiles SET revoked_at=clock_timestamp(),revision=revision+1 WHERE revoked_at IS NULL`,
		`UPDATE named_tunnels SET revoked_at=clock_timestamp(),session_hash=NULL,enrollment_hash=NULL
			WHERE revoked_at IS NULL`,
		`UPDATE tunnel_bindings SET revoked_at=clock_timestamp() WHERE revoked_at IS NULL`,
		`UPDATE publisher_customers SET portal_hash=NULL,portal_expires=NULL,portal_generation=NULL WHERE portal_hash IS NOT NULL`,
		`UPDATE publisher_subscriptions SET enabled=false,revoked_at=clock_timestamp() WHERE revoked_at IS NULL`,
		`UPDATE performance_grants SET enabled=false WHERE enabled`,
		`UPDATE performance_runs SET cancelled=true,completed_at=clock_timestamp() WHERE completed_at IS NULL`,
		`UPDATE performance_samples SET finished_at=clock_timestamp(),outcome='unknown' WHERE outcome IN ('queued','claimed')`,
		`UPDATE alert_rules SET enabled=false WHERE enabled`,
		`UPDATE workflow_schedules SET enabled=false WHERE enabled`,
		`UPDATE workflow_triggers SET enabled=false WHERE enabled`,
		`UPDATE workflow_runs SET status='held' WHERE status IN ('waiting','running')`,
		`DELETE FROM capture_shares`,
		`DELETE FROM status_pages`,
		`UPDATE monitors SET enabled=false WHERE enabled`,
		`UPDATE endpoints SET paused=true,token=replace(gen_random_uuid()::text,'-','')`,
		`UPDATE mocks SET enabled=false,token=replace(gen_random_uuid()::text,'-','')`,
	} {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return err
		}
	}

	if _, err := tx.Exec(ctx, `INSERT INTO delivery_upgrade_holds(workspace_id,delivery_id,generation,transmission_id)
		SELECT d.workspace_id,d.id,$1,a.id FROM deliveries d LEFT JOIN delivery_attempts a
		  ON (a.workspace_id,a.delivery_id,a.attempt)=(d.workspace_id,d.id,d.attempt_count)
		WHERE d.status IN ('running','pending','held')
		ON CONFLICT(delivery_id) DO UPDATE SET generation=excluded.generation,settled_at=NULL`, f.Generation); err != nil {
		return err
	}
	for _, e := range r.Effects {
		tag, err := tx.Exec(ctx, `UPDATE delivery_upgrade_holds h SET settled_at=clock_timestamp()
			WHERE h.workspace_id=$1 AND h.delivery_id=$2 AND h.generation=$4 AND h.settled_at IS NULL AND
			EXISTS (SELECT FROM deliveries d JOIN delivery_attempts a
			  ON (a.workspace_id,a.delivery_id,a.attempt)=(d.workspace_id,d.id,d.attempt_count)
			  WHERE (d.workspace_id,d.id,a.id)=($1,$2,$3))`, e.WorkspaceID, e.DeliveryID, e.AttemptID, f.Generation)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errors.New("independent evidence does not match the latest held attempt")
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('wrongendpoint.automation_settle','1',true)`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE deliveries SET status=CASE WHEN $4='applied' THEN 'succeeded' ELSE 'cancelled' END,
			lease_owner=NULL,lease_expires_at=NULL,completed_at=clock_timestamp(),updated_at=clock_timestamp(),settled_attempt_id=$3
			WHERE (workspace_id,id)=($1,$2)`, e.WorkspaceID, e.DeliveryID, e.AttemptID, e.Disposition); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO installation_audit(workspace_id,action,request_id,target_id,database_actor)
			VALUES($1,$2,$3,$4,session_user)`, e.WorkspaceID, "cutover.effect."+e.Disposition, f.Generation, e.DeliveryID); err != nil {
			return err
		}
	}

	if _, err := tx.Exec(ctx, `DELETE FROM memberships m WHERE NOT EXISTS (
		SELECT FROM jsonb_to_recordset($1::jsonb) AS r(workspace_id uuid,user_id uuid,role text)
		WHERE (r.workspace_id,r.user_id,r.role)=(m.workspace_id,m.user_id,m.role))`, nonNilMemberships(r.Memberships)); err != nil {
		return err
	}

	admins := append([]string{}, r.RetainInstanceAdmins...)
	if _, err := tx.Exec(ctx, `UPDATE users SET is_instance_admin=false WHERE is_instance_admin AND NOT (id=ANY($1::uuid[]))`, admins); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE users u SET disabled_at=clock_timestamp()
		WHERE NOT u.is_instance_admin AND u.disabled_at IS NULL AND NOT EXISTS(SELECT FROM memberships m WHERE m.user_id=u.id)`); err != nil {
		return err
	}
	return nil
}

func nonNilMemberships(in []RecoveryMembership) []RecoveryMembership {
	if in == nil {
		return []RecoveryMembership{}
	}
	return in
}

func RequiresPrimaryAuthority(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (bool, error) {
	var required bool
	err := q.QueryRow(ctx, `SELECT coalesce((to_jsonb(c)->>'recovery_required')::bool,false) OR coalesce((to_jsonb(c)->>'primary_authority_required')::bool,false) FROM execution_cutover c`).Scan(&required)
	return required, err
}

type CutoverAuditEntry struct {
	WorkspaceID   string    `json:"workspace_id"`
	Action        string    `json:"action"`
	Generation    string    `json:"generation"`
	DatabaseActor string    `json:"database_actor,omitempty"`
	TargetID      string    `json:"target_id,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

func CutoverAudit(ctx context.Context, conn *pgx.Conn, generation string) ([]CutoverAuditEntry, error) {
	if _, err := uuid.Parse(generation); err != nil {
		return nil, errors.New("a cutover generation UUID is required")
	}
	rows, err := conn.Query(ctx, `SELECT workspace_id,action,request_id,coalesce(to_jsonb(a)->>'database_actor','') AS database_actor,coalesce(to_jsonb(a)->>'target_id','') AS target_id,created_at
		FROM installation_audit a WHERE request_id=$1 AND action LIKE 'cutover.%'
		AND session_user=current_user AND current_user=(SELECT pg_get_userbyid(nspowner)
		FROM pg_namespace WHERE nspname=current_schema()) ORDER BY created_at,id LIMIT 200`, generation)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[CutoverAuditEntry])
}
