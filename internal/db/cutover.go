package db

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var ErrCutoverClosed = errors.New("execution is closed by the database cutover fence")

// Fence is signed by the external authority that controls ingress, egress,
// process restart and the evidence used to classify pre-upgrade work.
type Fence struct {
	Phase         string    `json:"phase"`
	Generation    string    `json:"generation"`
	ClusterID     string    `json:"cluster_id"`
	Timeline      string    `json:"timeline"`
	DatabaseOID   uint32    `json:"database_oid"`
	Schema        string    `json:"schema"`
	Migrator      string    `json:"migrator"`
	BaselineRoles []string  `json:"baseline_roles"`
	RuntimeRoles  []string  `json:"runtime_roles"`
	ExpiresAt     time.Time `json:"expires_at"`
}

// VerifyFence checks the signature over the exact bytes the operator signed.
func VerifyFence(raw []byte, key ed25519.PublicKey) (Fence, error) {
	var fence Fence
	err := VerifySignedDocument(raw, key, &fence)
	return fence, err
}

func VerifySignedDocument(raw []byte, key ed25519.PublicKey, document any) error {
	var signed struct {
		Payload   []byte `json:"payload"`
		Signature []byte `json:"signature"`
	}
	if len(raw) > 16<<10 || len(key) != ed25519.PublicKeySize || decodeFence(raw, &signed) != nil ||
		!ed25519.Verify(key, signed.Payload, signed.Signature) || decodeFence(signed.Payload, document) != nil {
		return errors.New("invalid independent signature or document")
	}
	return nil
}

func decodeFence(raw []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return errors.New("trailing cutover data")
	}
	return nil
}

func (f Fence) valid() bool {
	id, err := uuid.Parse(f.Generation)
	if err != nil || id == uuid.Nil || id.String() != f.Generation || f.DatabaseOID == 0 || f.ClusterID == "" || f.Timeline == "" ||
		f.Schema == "" || f.Migrator == "" || len(f.BaselineRoles) == 0 || len(f.RuntimeRoles) == 0 ||
		len(f.BaselineRoles)+len(f.RuntimeRoles) > 32 {
		return false
	}
	seen := map[string]bool{f.Migrator: true}
	for _, role := range slices.Concat(f.BaselineRoles, f.RuntimeRoles) {
		if role == "" || seen[role] {
			return false
		}
		seen[role] = true
	}
	return f.Phase == "close" || f.Phase == "migrate" || f.Phase == "activate"
}

// ApplyCutover requires a direct, separately credentialed connection. A close
// transaction leaves the product closed even if migration or activation fails.
func ApplyCutover(ctx context.Context, conn *pgx.Conn, raw []byte, key ed25519.PublicKey) error {
	f, err := VerifyFence(raw, key)
	if err != nil {
		return err
	}
	if !f.valid() {
		return errors.New("invalid cutover binding")
	}
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", migrationLockKey); err != nil {
			return err
		}
		var phase string
		if err := tx.QueryRow(ctx, `SELECT phase FROM execution_cutover FOR UPDATE`).Scan(&phase); err != nil {
			return err
		}
		if err := checkFenceDB(ctx, tx, f); err != nil {
			return err
		}
		switch {
		case f.Phase == "close" && phase == "legacy":
			if _, err := tx.Exec(ctx, `UPDATE execution_cutover SET phase='closed',generation=$1,cluster_id=$2,timeline=$3,
				database_oid=$4,migrator=$5,baseline_roles=$6,runtime_roles=$7`, f.Generation, f.ClusterID, f.Timeline,
				f.DatabaseOID, f.Migrator, f.BaselineRoles, f.RuntimeRoles); err != nil {
				return err
			}
		case f.Phase == "migrate" && phase == "closed":
			tag, err := tx.Exec(ctx, `UPDATE execution_cutover SET reconciled_at=clock_timestamp()
				WHERE reconciled_at IS NULL AND
				(generation,cluster_id,timeline,database_oid,migrator,baseline_roles,runtime_roles)=($1,$2,$3,$4,$5,$6,$7)`,
				f.Generation, f.ClusterID, f.Timeline, f.DatabaseOID, f.Migrator, f.BaselineRoles, f.RuntimeRoles)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return errors.New("migration does not match a closed cutover awaiting reconciliation")
			}
			// A baseline attempt has no reliable transmission boundary. Hold
			// all executable legacy work with a previous attempt.
			if _, err := tx.Exec(ctx, `INSERT INTO delivery_upgrade_holds(workspace_id,delivery_id,generation)
				SELECT workspace_id,id,$1 FROM deliveries WHERE status IN ('running','pending') AND attempt_count>0`, f.Generation); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `WITH observed AS(SELECT workspace_id,count(*) AS n,sum(body_size) AS bytes FROM events GROUP BY workspace_id)
				UPDATE workspace_usage u SET event_count=coalesce(o.n,0),storage_bytes=coalesce(o.bytes,0),reconciled_at=clock_timestamp()
				FROM workspaces w LEFT JOIN observed o ON o.workspace_id=w.id WHERE u.workspace_id=w.id`); err != nil {
				return err
			}
		case f.Phase == "activate" && phase == "closed":
			tag, err := tx.Exec(ctx, `UPDATE execution_cutover SET phase='active'
				WHERE reconciled_at IS NOT NULL AND
				(generation,cluster_id,timeline,database_oid,migrator,baseline_roles,runtime_roles)=($1,$2,$3,$4,$5,$6,$7)`,
				f.Generation, f.ClusterID, f.Timeline, f.DatabaseOID, f.Migrator, f.BaselineRoles, f.RuntimeRoles)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return errors.New("activation does not match the closed cutover")
			}
		default:
			return ErrCutoverClosed
		}
		_, err := tx.Exec(ctx, `INSERT INTO installation_audit(workspace_id,action,request_id,database_actor)
			VALUES ('00000000-0000-0000-0000-000000000000',$1,$2,session_user)`, "cutover."+f.Phase, f.Generation)
		return err
	})
}

func checkFenceDB(ctx context.Context, tx pgx.Tx, f Fence) error {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT session_user=$1 AND current_user=session_user AND current_schema()=$2
		AND current_user=(SELECT pg_get_userbyid(nspowner) FROM pg_namespace WHERE nspname=current_schema())
		AND pg_has_role(current_user,'pg_read_all_stats','USAGE')
		AND d.oid=$3 AND p.cluster_id=$4 AND p.timeline=$5
		AND clock_timestamp() < $6 AND $6 <= clock_timestamp()+interval '15 minutes'
		AND NOT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datid=d.oid AND pid<>pg_backend_pid() AND backend_type='client backend')
		AND NOT EXISTS(SELECT 1 FROM pg_prepared_xacts WHERE database=current_database())
		AND (SELECT count(*) FROM pg_roles WHERE rolname=ANY($7) AND NOT rolcanlogin)=cardinality($7)
		AND (SELECT count(*) FROM pg_roles WHERE rolname=ANY($8) AND rolcanlogin AND NOT rolsuper)=cardinality($8)
		AND NOT EXISTS(SELECT 1 FROM unnest($8::text[]) runtime, unnest($7::text[]) baseline
			WHERE pg_has_role(runtime,baseline,'MEMBER'))
		AND NOT EXISTS(SELECT 1 FROM unnest($8::text[]) runtime WHERE pg_has_role(runtime,$1,'MEMBER'))
		AND NOT EXISTS(SELECT 1 FROM unnest($8::text[]) runtime WHERE
			has_table_privilege(runtime,'execution_cutover','INSERT') OR
			has_table_privilege(runtime,'execution_cutover','UPDATE') OR
			has_table_privilege(runtime,'execution_cutover','DELETE') OR
			has_table_privilege(runtime,'execution_cutover','TRUNCATE') OR
			has_table_privilege(runtime,'encryption_state','INSERT') OR
			has_table_privilege(runtime,'encryption_state','UPDATE') OR
			has_table_privilege(runtime,'encryption_state','DELETE') OR
			has_table_privilege(runtime,'encryption_state','TRUNCATE') OR
			has_table_privilege(runtime,'encryption_key_history','INSERT') OR
			has_table_privilege(runtime,'encryption_key_history','UPDATE') OR
			has_table_privilege(runtime,'encryption_key_history','DELETE') OR
			has_table_privilege(runtime,'encryption_key_history','TRUNCATE'))
		FROM pg_database d CROSS JOIN execution_primary() p WHERE d.datname=current_database()`,
		f.Migrator, f.Schema, f.DatabaseOID, f.ClusterID, f.Timeline, f.ExpiresAt, f.BaselineRoles, f.RuntimeRoles).Scan(&ok)
	if err != nil {
		return fmt.Errorf("inspect cutover fence: %w", err)
	}
	if !ok {
		return errors.New("cutover requires the bound migrator, exclusive primary access and disabled baseline roles")
	}
	return nil
}

// ExecutionAccess also verifies the out-of-database generation configured for
// the process on every explicit runtime boundary.
func ExecutionAccess(ctx context.Context, conn interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, generation string) (bool, error) {
	var active, allowed bool
	err := conn.QueryRow(ctx, `SELECT phase='active', CASE phase
		WHEN 'legacy' THEN $1=''
		WHEN 'closed' THEN false
		WHEN 'active' THEN c.generation::text=$1 AND session_user=ANY(runtime_roles)
			AND (c.cluster_id,c.timeline,c.database_oid)=(p.cluster_id,p.timeline,(SELECT oid FROM pg_database WHERE datname=current_database()))
			AND NOT EXISTS(SELECT 1 FROM pg_roles WHERE rolname=ANY(baseline_roles) AND rolcanlogin)
		END FROM execution_cutover c CROSS JOIN execution_primary() p`, generation).Scan(&active, &allowed)
	if err != nil {
		return false, err
	}
	if !allowed {
		return false, ErrCutoverClosed
	}
	return active, nil
}
