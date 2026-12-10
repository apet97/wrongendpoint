package store

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/jackc/pgx/v5"
)

type ciphertextOwner struct {
	table, column, identity    string
	where, workspace, resource string
	context                    func(string, string, string) string
	workspaceKey               bool
}

func ownerContext(prefix string) func(string, string, string) string {
	return func(_ string, row, _ string) string { return prefix + row }
}

func resourceContext(fn func(string, string) string) func(string, string, string) string {
	return func(ws, id, _ string) string { return fn(ws, id) }
}

var rotationOwners = []ciphertextOwner{
	{table: "publisher_signing_keys", column: "ciphertext", identity: "id", workspace: "workspace_id::text", context: resourceContext(publisherKeyContext)},
	{table: "publications", column: "payload_ciphertext", identity: "id", workspace: "workspace_id::text", context: resourceContext(publicationContext)},
	{table: "deliveries", column: "rendered_transform", identity: "id", workspace: "workspace_id::text", context: resourceContext(renderedTransformContext)},
	{table: "proxy_exchanges", column: "evidence", identity: "id", workspace: "workspace_id::text", context: resourceContext(proxyEvidenceContext)},
	{table: "client_runs", column: "result_ciphertext", identity: "id", workspace: "workspace_id::text", context: resourceContext(clientResultContext)},
	{table: "environment_secrets", column: "ciphertext", identity: "id", workspace: "workspace_id::text", context: resourceContext(environmentSecretContext)},
	{table: "endpoint_secrets", column: "ciphertext", identity: "id", workspace: "workspace_id::text", resource: "endpoint_id::text",
		context: func(ws, _, ep string) string { return secretContext(ws, ep) }},
	{table: "destinations", column: "auth_ciphertext", identity: "id", workspace: "workspace_id::text", context: resourceContext(destinationAuthContext)},
	{table: "test_cases", column: "sensitive_ciphertext", identity: "id", workspace: "workspace_id::text", context: resourceContext(testCaseSensitiveContext)},
	{table: "user_mfa", column: "secret", identity: "user_id", context: ownerContext("mfa:")},
	{table: "oidc_logins", column: "verifier_secret", identity: "state_hash", context: ownerContext("oidc-hash:")},
	{table: "events", column: "sealed_meta", identity: "id", workspace: "workspace_id::text", where: "sealed_meta IS NOT NULL", workspaceKey: true,
		context: func(ws, id, _ string) string { return eventPart(ws, id, "summary") }},
	{table: "events", column: "sealed_details", identity: "id", workspace: "workspace_id::text", where: "sealed_meta IS NOT NULL", workspaceKey: true,
		context: func(ws, id, _ string) string { return eventPart(ws, id, "details") }},
	{table: "events", column: "body", identity: "id", workspace: "workspace_id::text", where: "sealed_meta IS NOT NULL", workspaceKey: true,
		context: func(ws, id, _ string) string { return eventPart(ws, id, "body") }},
}

func sqlIdent(value string) string { return pgx.Identifier{value}.Sanitize() }

func (o ciphertextOwner) predicate() string {
	p := sqlIdent(o.column) + " IS NOT NULL"
	if o.where != "" {
		p += " AND " + o.where
	}
	return p
}

func (s *Store) CheckEncryptionKeys(ctx context.Context) error {
	var active uint32
	if err := s.Pool.QueryRow(ctx, "SELECT active_key FROM encryption_state").Scan(&active); err != nil {
		return err
	}
	if active != s.Box.ActiveKey() {
		return errors.New("encryption keyring uses a different active key from PostgreSQL")
	}
	if active == 0 {
		return nil
	}
	versions, err := s.requiredEncryptionKeys(ctx)
	if err != nil {
		return err
	}
	for _, version := range versions {
		if !s.Box.HasKey(version) {
			return fmt.Errorf("encryption keyring is missing live ciphertext key %d", version)
		}
	}
	return nil
}

func (s *Store) requiredEncryptionKeys(ctx context.Context) ([]uint32, error) {
	live, err := s.CiphertextVersions(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB(ctx).Query(ctx, `SELECT key_id FROM encryption_key_history WHERE retired_at IS NULL
		UNION SELECT active_key FROM encryption_state`)
	if err != nil {
		return nil, err
	}
	pending, err := pgx.CollectRows(rows, pgx.RowTo[uint32])
	return append(live, pending...), err
}

func (s *Store) CiphertextVersions(ctx context.Context) ([]uint32, error) {
	if err := s.checkCiphertextInventory(ctx); err != nil {
		return nil, err
	}
	var versions []uint32
	seen := make(map[uint32]bool)
	for _, o := range rotationOwners {
		rows, err := s.DB(ctx).Query(ctx, "SELECT DISTINCT ciphertext_key_id("+sqlIdent(o.column)+") FROM "+
			sqlIdent(o.table)+" WHERE "+o.predicate())
		if err != nil {
			return nil, err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[*uint32])
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			if id == nil {
				return nil, fmt.Errorf("invalid encrypted envelope in %s.%s", o.table, o.column)
			}
			if !seen[*id] {
				seen[*id] = true
				versions = append(versions, *id)
			}
		}
	}
	slices.Sort(versions)
	return versions, nil
}

func (s *Store) checkCiphertextInventory(ctx context.Context) error {
	// Discover the physical inventory independently of the rewrap queries.
	// A new binary field needs an explicit ownership review before rotation.
	known := map[string]bool{
		"sessions.token_hash": true, "invitations.token_hash": true, "api_tokens.token_hash": true,
		"capture_shares.token_hash":     true,
		"idempotency_keys.request_hash": true, "idempotency_keys.response": true,
		"deliveries.body_override": true, "delivery_attempts.response_body": true,
		"user_mfa.challenge_hash": true, "mfa_recovery_codes.code_hash": true,
		"oidc_logins.state_hash": true, "oidc_logins.browser_hash": true, "password_reset_links.token_hash": true,
	}
	for _, owner := range rotationOwners {
		known[owner.table+"."+owner.column] = true
	}
	rows, err := s.DB(ctx).Query(ctx, `SELECT c.relname||'.'||a.attname
		FROM pg_attribute a JOIN pg_class c ON c.oid=a.attrelid JOIN pg_namespace n ON n.oid=c.relnamespace
		WHERE n.nspname=current_schema() AND c.relkind IN ('r','p')
		  AND a.attnum>0 AND NOT a.attisdropped AND atttypid='bytea'::regtype`)
	if err != nil {
		return err
	}
	fields, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, field := range fields {
		if !known[field] {
			return fmt.Errorf("binary field %s requires a ciphertext ownership decision", field)
		}
	}
	return nil
}

func keyMaintenance(ctx context.Context, tx pgx.Tx, exclusive bool) error {
	lock := "pg_advisory_xact_lock_shared"
	if exclusive {
		lock = "pg_advisory_xact_lock"
	}
	if _, err := tx.Exec(ctx, "SELECT "+lock+"(917431,hashtext(current_schema()))"); err != nil {
		return err
	}
	var allowed bool
	err := tx.QueryRow(ctx, `SELECT phase='active' AND migrator=session_user AND current_user=session_user
		AND (c.cluster_id,c.timeline,c.database_oid)=(p.cluster_id,p.timeline,(SELECT oid FROM pg_database WHERE datname=current_database()))
		AND NOT EXISTS(SELECT 1 FROM pg_roles WHERE rolname=ANY(baseline_roles) AND rolcanlogin)
		FROM execution_cutover c CROSS JOIN execution_primary() p`).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return errors.New("key maintenance requires the approved cutover migrator")
	}
	return nil
}

func (s *Store) ActivateEncryptionKey(ctx context.Context) error {
	key := s.Box.ActiveKey()
	if key == 0 {
		return errors.New("rotation requires a versioned active key")
	}
	return s.Atomic(ctx, func(ctx context.Context) error {
		tx := s.DB(ctx).(pgx.Tx)
		if err := keyMaintenance(ctx, tx, true); err != nil {
			return err
		}
		versions, err := s.requiredEncryptionKeys(ctx)
		if err != nil {
			return err
		}
		for _, v := range versions {
			if !s.Box.HasKey(v) {
				return fmt.Errorf("keyring is missing live ciphertext key %d", v)
			}
		}
		tag, err := tx.Exec(ctx, `INSERT INTO encryption_key_history(key_id) SELECT active_key FROM encryption_state WHERE active_key<$1`, key)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errors.New("new key ID must exceed the current active key")
		}
		if _, err := tx.Exec(ctx, `UPDATE encryption_state SET active_key=$1`, key); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO installation_audit(workspace_id,action,request_id,database_actor)
			VALUES ('00000000-0000-0000-0000-000000000000','encryption.activate',$1,session_user)`, fmt.Sprintf("key:%d", key))
		return err
	})
}

// BackupKeyInventory is signed by the authority that maintains an independent
// inventory of all recoverable backups for this installation. Only a digest of
// the attested inventory is retained in the live database.
type BackupKeyInventory struct {
	Generation string         `json:"generation"`
	Retiring   uint32         `json:"retiring_key"`
	ExpiresAt  time.Time      `json:"expires_at"`
	Backups    []BackupKeySet `json:"backups"`
}

type BackupKeySet struct {
	SHA256    string   `json:"sha256"`
	Required  []uint32 `json:"required_keys"`
	Protected []uint32 `json:"protected_keys"`
}

func (s *Store) RetireEncryptionKey(ctx context.Context, signed []byte, trust ed25519.PublicKey) error {
	var proof BackupKeyInventory
	if err := db.VerifySignedDocument(signed, trust, &proof); err != nil {
		return err
	}
	if !ids.Valid(proof.Generation) || proof.Backups == nil || len(proof.Backups) > 100 {
		return errors.New("a complete backup key inventory is required")
	}
	seen := make(map[string]bool)
	for _, backup := range proof.Backups {
		digest, err := hex.DecodeString(backup.SHA256)
		if err != nil || len(digest) != sha256.Size || hex.EncodeToString(digest) != backup.SHA256 ||
			seen[backup.SHA256] || backup.Required == nil || backup.Protected == nil {
			return errors.New("invalid backup key inventory entry")
		}
		seen[backup.SHA256] = true
		for _, key := range backup.Required {
			if !slices.Contains(backup.Protected, key) {
				return errors.New("a retained backup is missing a required protected key")
			}
		}
	}
	raw, err := json.Marshal(proof.Backups)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(raw)
	return s.Atomic(ctx, func(ctx context.Context) error {
		tx := s.DB(ctx).(pgx.Tx)
		if err := keyMaintenance(ctx, tx, true); err != nil {
			return err
		}
		versions, err := s.CiphertextVersions(ctx)
		if err != nil {
			return err
		}
		if slices.Contains(versions, proof.Retiring) {
			return errors.New("stored ciphertext still uses the retiring key")
		}
		tag, err := tx.Exec(ctx, `UPDATE encryption_key_history SET retired_at=clock_timestamp(),inventory_digest=$2
			WHERE key_id=$1 AND retired_at IS NULL AND EXISTS(SELECT FROM execution_cutover WHERE generation=$3)
			AND clock_timestamp()<$4 AND $4<=clock_timestamp()+interval '15 minutes'`,
			proof.Retiring, hex.EncodeToString(digest[:]), proof.Generation, proof.ExpiresAt)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errors.New("key retirement does not match a superseded key and current cutover")
		}
		_, err = tx.Exec(ctx, `INSERT INTO installation_audit(workspace_id,action,request_id,database_actor)
			VALUES ('00000000-0000-0000-0000-000000000000','encryption.retire',$1,session_user)`, fmt.Sprintf("key:%d", proof.Retiring))
		return err
	})
}

// RotateCiphertexts commits at most limit ciphertexts. Rows already written
// under the active version serve as the durable progress marker.
func (s *Store) RotateCiphertexts(ctx context.Context, limit int) (int, error) {
	if limit < 1 || limit > 256 || s.Box.ActiveKey() == 0 {
		return 0, errors.New("rotation needs a versioned key and a batch limit from 1 to 256")
	}
	changed := 0
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		if err := keyMaintenance(ctx, tx, false); err != nil {
			return err
		}
		var active uint32
		if err := tx.QueryRow(ctx, "SELECT active_key FROM encryption_state").Scan(&active); err != nil {
			return err
		}
		if active != s.Box.ActiveKey() {
			return errors.New("rotation key no longer matches the active version")
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('wrongendpoint.encryption_rewrap','1',true)`); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT key_id FROM encryption_key_history WHERE retired_at IS NULL AND key_id<>$1 ORDER BY key_id`, active)
		if err != nil {
			return err
		}
		keys, err := pgx.CollectRows(rows, pgx.RowTo[uint32])
		if err != nil {
			return err
		}
		for _, o := range rotationOwners {
			if changed == limit {
				break
			}
			for _, key := range keys {
				if changed == limit {
					break
				}
				n, err := s.rotateOwner(ctx, tx, o, key, limit-changed)
				if err != nil {
					return err
				}
				changed += n
			}
		}
		if changed == 0 {
			return nil
		}
		_, err = tx.Exec(ctx, `INSERT INTO installation_audit(workspace_id,action,request_id,database_actor)
			VALUES ('00000000-0000-0000-0000-000000000000','encryption.rewrap',$1,session_user)`, ids.New())
		return err
	})
	if err != nil {
		return 0, err
	}
	return changed, nil
}

func (s *Store) rotateOwner(ctx context.Context, tx pgx.Tx, o ciphertextOwner, key uint32, limit int) (int, error) {
	table, column, identity := sqlIdent(o.table), sqlIdent(o.column), sqlIdent(o.identity)
	rowID, lookup := identity+"::text", identity+"=$1"
	filter := o.predicate()
	if o.table == "oidc_logins" {
		rowID, lookup = "encode("+identity+",'hex')", identity+"=decode($1,'hex')"
		// The old verifier uses an unpersisted state token as AAD. Keep it
		// readable until the pending login is used or reaches its expiry.
		if key == 0 {
			return 0, nil
		}
	}
	workspace, resource := o.workspace, o.resource
	if workspace == "" {
		workspace = "''::text"
	}
	if resource == "" {
		resource = "''::text"
	}
	type row struct {
		ID, Workspace, Resource string
		Ciphertext              []byte
	}
	rows, err := tx.Query(ctx, "SELECT "+rowID+","+workspace+","+resource+","+column+" FROM "+table+
		" WHERE "+filter+" AND ciphertext_key_id("+column+") = $1 ORDER BY "+identity+" LIMIT $2 FOR UPDATE SKIP LOCKED", key, limit)
	if err != nil {
		return 0, err
	}
	batch, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	if err != nil {
		return 0, err
	}
	for _, r := range batch {
		b := s.Box
		if o.workspaceKey {
			b, err = b.EventWorkspace(r.Workspace)
			if err != nil {
				return 0, err
			}
		}
		aad := o.context(r.Workspace, r.ID, r.Resource)
		ct, err := b.Rewrap(r.Ciphertext, aad)
		if err != nil {
			return 0, fmt.Errorf("rewrap %s.%s: %w", o.table, o.column, err)
		}
		if _, err = tx.Exec(ctx, "UPDATE "+table+" SET "+column+"=$2 WHERE "+lookup, r.ID, ct); err != nil {
			return 0, err
		}
	}
	return len(batch), nil
}

// VerifyRecoveryKeyring authenticates one retained envelope per owner and key.
// It runs only in the closed restore process and never returns plaintext.
func (s *Store) VerifyRecoveryKeyring(ctx context.Context) error {
	if err := s.CheckEncryptionKeys(ctx); err != nil {
		return err
	}
	if err := s.checkCiphertextInventory(ctx); err != nil {
		return err
	}
	for _, o := range rotationOwners {
		identity := sqlIdent(o.identity) + "::text"
		workspace, resource := o.workspace, o.resource
		if workspace == "" {
			workspace = "''::text"
		}
		if resource == "" {
			resource = "''::text"
		}
		predicate := o.predicate()
		key := "ciphertext_key_id(" + sqlIdent(o.column) + ")"
		if o.table == "oidc_logins" {
			// Old login exchanges depend on an unpersisted state token.
			// Recovery invalidates every exchange before runtime starts.
			predicate += " AND " + key + ">0"
			identity = "encode(" + sqlIdent(o.identity) + ",'hex')"
		}
		err := func() error {
			rows, err := s.DB(ctx).Query(ctx, "SELECT DISTINCT ON ("+key+") "+identity+","+workspace+","+resource+","+
				sqlIdent(o.column)+" FROM "+sqlIdent(o.table)+" WHERE "+predicate+" ORDER BY "+key+","+sqlIdent(o.identity))
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id, ws, resourceID string
				var ciphertext []byte
				if err := rows.Scan(&id, &ws, &resourceID, &ciphertext); err != nil {
					return err
				}
				box := s.Box
				if o.workspaceKey {
					box, err = box.EventWorkspace(ws)
					if err != nil {
						return err
					}
				}
				plain, err := box.Open(ciphertext, o.context(ws, id, resourceID))
				clear(plain)
				if err != nil {
					return fmt.Errorf("cannot authenticate a retained envelope in %s.%s", o.table, o.column)
				}
			}
			return rows.Err()
		}()
		if err != nil {
			return err
		}
	}
	return nil
}
