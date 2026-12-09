package db

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// RecoverySelection is an independently reviewed allowlist from outside the backup.
type RecoverySelection struct {
	Identities           []RecoveryIdentity   `json:"identities,omitempty"`
	Memberships          []RecoveryMembership `json:"memberships"`
	RetainInstanceAdmins []string             `json:"retain_instance_admins"`
	Effects              []RecoveryEffect     `json:"effects"`
}

type RecoveryIdentity struct {
	UserID                string `json:"user_id"`
	CredentialFingerprint string `json:"credential_fingerprint"`
	PasswordVerifier      string `json:"password_verifier,omitempty"`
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
	if r == nil || len(r.Memberships)+len(r.RetainInstanceAdmins)+len(r.Effects)+len(r.Identities) > 100 {
		return false
	}
	validID := func(id string) bool {
		u, err := uuid.Parse(id)
		return err == nil && u != uuid.Nil && u.String() == id
	}
	seen := map[string]bool{}
	for _, identity := range r.Identities {
		key := "credential:" + identity.UserID
		decoded, err := hex.DecodeString(identity.CredentialFingerprint)
		if !validID(identity.UserID) || seen[key] || err != nil || len(decoded) != 32 ||
			identity.CredentialFingerprint != strings.ToLower(identity.CredentialFingerprint) {
			return false
		}
		if identity.PasswordVerifier != "" && !auth.IsRecoveryPasswordVerifier(identity.PasswordVerifier) {
			return false
		}
		seen[key] = true
	}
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

// RecoveryCredentialFingerprint binds a retained sign-in identity to its
// current verifier, MFA enrollment and issuer bindings. The optional verifier
// is a replacement supplied under the independently signed recovery approval.
func RecoveryCredentialFingerprint(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, user, verifier string) (string, error) {
	var fingerprint string
	err := q.QueryRow(ctx, `SELECT encode(sha256(convert_to(jsonb_build_array(
		u.id,lower(u.email),coalesce(nullif($2,''),u.password_hash),u.mfa_enabled,u.oidc_provisioned,
		encode(m.secret,'hex'),coalesce((SELECT jsonb_agg(jsonb_build_array(o.issuer,o.subject) ORDER BY o.issuer,o.subject)
			FROM oidc_identities o WHERE o.user_id=u.id),'[]'::jsonb))::text,'UTF8')),'hex')
		FROM users u LEFT JOIN user_mfa m ON m.user_id=u.id WHERE u.id=$1 AND u.disabled_at IS NULL AND NOT u.is_demo`, user, verifier).Scan(&fingerprint)
	return fingerprint, err
}

func stageRecoveryBatch(ctx context.Context, tx pgx.Tx, f Fence) error {
	tag, err := tx.Exec(ctx, `INSERT INTO recovery_review_batches(generation,sequence,selection)
		SELECT generation,$1::integer,$2::jsonb FROM execution_cutover WHERE recovery_required AND reconciled_at IS NOT NULL
		AND recovery_reconciled_at IS NULL
		AND (generation,cluster_id,timeline,database_oid,migrator,baseline_roles,runtime_roles)=($3,$4,$5,$6,$7,$8,$9)
		AND $1::integer=1+(SELECT count(*) FROM recovery_review_batches b WHERE b.generation=execution_cutover.generation)`,
		f.Batch, f.Selection, f.Generation, f.ClusterID, f.Timeline, f.DatabaseOID, f.Migrator, f.BaselineRoles, f.RuntimeRoles)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrCutoverClosed
	}
	return nil
}

func reconcileRecovery(ctx context.Context, tx pgx.Tx, f Fence) error {
	var count int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM recovery_review_batches WHERE generation=$1`, f.Generation).Scan(&count); err != nil {
		return err
	}
	if count != f.Batch {
		return errors.New("recovery batch count does not match the reviewed selection")
	}
	if f.Batch == 0 {
		if _, err := tx.Exec(ctx, `INSERT INTO recovery_review_batches(generation,sequence,selection) VALUES($1,1,$2)`,
			f.Generation, f.Selection); err != nil {
			return err
		}
	}
	if err := reconcileRecoveryIdentities(ctx, tx, f.Generation); err != nil {
		return err
	}

	for _, stmt := range []string{
		`DELETE FROM sessions`,
		`DELETE FROM mfa_recovery_codes`,
		`DELETE FROM password_reset_links`,
		`DELETE FROM oidc_logins`,
		`UPDATE user_mfa SET challenge_hash=NULL,challenge_until=NULL,enrollment_session=NULL,enrollment_until=NULL,
			last_step=greatest(last_step,floor(extract(epoch FROM clock_timestamp())/30)::bigint)`,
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
	effects, err := tx.Query(ctx, `SELECT e.workspace_id,e.delivery_id,e.attempt_id,e.disposition
		FROM recovery_review_batches b CROSS JOIN LATERAL jsonb_to_recordset(CASE WHEN jsonb_typeof(b.selection->'effects')='array' THEN b.selection->'effects' ELSE '[]'::jsonb END)
		AS e(workspace_id uuid,delivery_id uuid,attempt_id uuid,disposition text) WHERE b.generation=$1 ORDER BY b.sequence`, f.Generation)
	if err != nil {
		return err
	}
	effectRows, err := pgx.CollectRows(effects, func(row pgx.CollectableRow) (RecoveryEffect, error) {
		var e RecoveryEffect
		err := row.Scan(&e.WorkspaceID, &e.DeliveryID, &e.AttemptID, &e.Disposition)
		return e, err
	})
	if err != nil {
		return err
	}
	for _, e := range effectRows {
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
		tag, err = tx.Exec(ctx, `UPDATE deliveries SET status=CASE WHEN $4='applied' THEN 'succeeded' ELSE 'cancelled' END,
			lease_owner=NULL,lease_expires_at=NULL,completed_at=clock_timestamp(),updated_at=clock_timestamp(),settled_attempt_id=$3
			WHERE (workspace_id,id)=($1,$2)`, e.WorkspaceID, e.DeliveryID, e.AttemptID, e.Disposition)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errors.New("reviewed effect could not transition out of its hold")
		}
		if err := CloseUnobservedAttempts(ctx, tx, e.WorkspaceID, e.DeliveryID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO installation_audit(workspace_id,action,request_id,target_id,database_actor)
			VALUES($1,$2,$3,$4,session_user)`, e.WorkspaceID, "cutover.effect."+e.Disposition, f.Generation, e.DeliveryID); err != nil {
			return err
		}
	}

	_, err = tx.Exec(ctx, `DELETE FROM recovery_review_batches WHERE generation=$1`, f.Generation)
	return err
}

// CloseUnobservedAttempts records loss of the local observation. The signed
// disposition settles the effect, but supplies no fabricated response.
func CloseUnobservedAttempts(ctx context.Context, tx pgx.Tx, ws, delivery string) error {
	_, err := tx.Exec(ctx, `UPDATE delivery_attempts SET status='lost',lease_expires_at=clock_timestamp(),
		finished_at=coalesce(finished_at,clock_timestamp()),will_retry=false
		WHERE (workspace_id,delivery_id)=($1,$2) AND status='running'`, ws, delivery)
	return err
}

func reconcileRecoveryIdentities(ctx context.Context, tx pgx.Tx, generation string) error {
	rows, err := tx.Query(ctx, `SELECT p.user_id,p.credential_fingerprint,coalesce(p.password_verifier,'')
		FROM recovery_review_batches b CROSS JOIN LATERAL jsonb_to_recordset(CASE WHEN jsonb_typeof(b.selection->'identities')='array' THEN b.selection->'identities' ELSE '[]'::jsonb END)
		AS p(user_id uuid,credential_fingerprint text,password_verifier text) WHERE b.generation=$1`, generation)
	if err != nil {
		return err
	}
	identities, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (RecoveryIdentity, error) {
		var i RecoveryIdentity
		err := row.Scan(&i.UserID, &i.CredentialFingerprint, &i.PasswordVerifier)
		return i, err
	})
	if err != nil {
		return err
	}
	verified := make([]string, 0, len(identities))
	seen := make(map[string]bool)
	for _, i := range identities {
		if seen[i.UserID] {
			return errors.New("recovery sign-in evidence was supplied more than once")
		}
		seen[i.UserID] = true
		actual, err := RecoveryCredentialFingerprint(ctx, tx, i.UserID, i.PasswordVerifier)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && actual != i.CredentialFingerprint) {
			continue
		}
		if err != nil {
			return err
		}
		if i.PasswordVerifier != "" {
			if _, err := tx.Exec(ctx, `UPDATE users SET password_hash=$2 WHERE id=$1`, i.UserID, i.PasswordVerifier); err != nil {
				return err
			}
		}
		verified = append(verified, i.UserID)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM memberships m WHERE NOT EXISTS (
		SELECT FROM recovery_review_batches b CROSS JOIN LATERAL jsonb_to_recordset(CASE WHEN jsonb_typeof(b.selection->'memberships')='array' THEN b.selection->'memberships' ELSE '[]'::jsonb END)
			AS r(workspace_id uuid,user_id uuid,role text) WHERE b.generation=$1
			AND (r.workspace_id,r.user_id,r.role)=(m.workspace_id,m.user_id,m.role))`, generation); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE users u SET is_instance_admin=false WHERE is_instance_admin AND NOT EXISTS (
		SELECT FROM recovery_review_batches b CROSS JOIN LATERAL jsonb_array_elements_text(
			CASE WHEN jsonb_typeof(b.selection->'retain_instance_admins')='array' THEN b.selection->'retain_instance_admins' ELSE '[]'::jsonb END) a(id)
		WHERE b.generation=$1 AND a.id=u.id::text)`, generation); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE users u SET disabled_at=clock_timestamp() WHERE u.disabled_at IS NULL
		AND (NOT(u.id=ANY($1::uuid[])) OR (NOT u.is_instance_admin AND NOT EXISTS(SELECT FROM memberships m WHERE m.user_id=u.id)))`, verified); err != nil {
		return fmt.Errorf("close unverified sign-in: %w", err)
	}
	return nil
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

// CutoverAudit visits the full generation in one ordered PostgreSQL snapshot.
func CutoverAudit(ctx context.Context, conn *pgx.Conn, generation string, visit func(CutoverAuditEntry) error) error {
	if _, err := uuid.Parse(generation); err != nil {
		return errors.New("a cutover generation UUID is required")
	}
	rows, err := conn.Query(ctx, `SELECT workspace_id,action,request_id,coalesce(to_jsonb(a)->>'database_actor','') AS database_actor,coalesce(to_jsonb(a)->>'target_id','') AS target_id,created_at
		FROM installation_audit a WHERE request_id=$1 AND action LIKE 'cutover.%'
		AND session_user=current_user AND current_user=(SELECT pg_get_userbyid(nspowner)
		FROM pg_namespace WHERE nspname=current_schema()) ORDER BY created_at,id`, generation)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		entry, err := pgx.RowToStructByPos[CutoverAuditEntry](rows)
		if err != nil {
			return err
		}
		if err := visit(entry); err != nil {
			return err
		}
	}
	return rows.Err()
}
