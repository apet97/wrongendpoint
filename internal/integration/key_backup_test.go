package integration

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/secrets"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/jackc/pgx/v5"
)

func TestKeyRetirementBackupRestoresMatchingKeys(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	f.c.Patch("/workspace", map[string]bool{"encrypt_events": true}).Want(200)
	_, ingest := f.endpoint(nil)
	_, event := send(t, ingest, "sealed before retirement", nil)
	dbURL, ws := f.env.DBURL, f.c.Workspace
	u, err := url.Parse(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	schema := strings.Split(u.Query().Get("search_path"), ",")[0]
	params := u.Query()
	params.Del("search_path")
	u.RawQuery = params.Encode()
	libpqURL := u.String()
	backup := filepath.Join(t.TempDir(), "historical.dump")
	run := func(binary string, args ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Env = os.Environ()
		if err := cmd.Run(); err != nil {
			t.Fatalf("%s failed on the allocated schema: %v", binary, err)
		}
	}
	run("pg_dump", "--dbname="+libpqURL, "--format=custom", "--schema="+schema, "--file="+backup)
	backupBytes, err := os.ReadFile(backup)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(backupBytes)
	generation := ids.New()
	sqlExec(f, `UPDATE execution_cutover SET phase='active',generation=$1,migrator=session_user,
		baseline_roles='{}',runtime_roles=ARRAY[session_user::text],cluster_id=p.cluster_id,timeline=p.timeline,
		database_oid=(SELECT oid FROM pg_database WHERE datname=current_database()) FROM execution_primary() p`, generation)
	newKey := bytes.Repeat([]byte{18}, 32)
	mixed, err := secrets.NewKeyring(2, map[uint32][]byte{0: f.env.Cfg.SecretKey, 2: newKey})
	if err != nil {
		t.Fatal(err)
	}
	stage := store.New(f.env.App.Pool, mixed, f.env.Cfg)
	if err := stage.ActivateEncryptionKey(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n, err := stage.RotateCiphertexts(t.Context(), 64); err != nil || n < 3 {
		t.Fatalf("rewrap before retirement: %d %v", n, err)
	}
	pub, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	proof := store.BackupKeyInventory{Generation: generation, Retiring: 0, ExpiresAt: time.Now().Add(time.Minute),
		Backups: []store.BackupKeySet{{SHA256: hex.EncodeToString(digest[:]), Required: []uint32{0}, Protected: []uint32{}}}}
	if err := stage.RetireEncryptionKey(t.Context(), signFixtureDocument(t, private, proof), pub); err == nil {
		t.Fatal("key retired when a real retained backup lacked its protected key")
	}
	proof.Backups[0].Protected = []uint32{0}
	backupEvidence := signFixtureDocument(t, private, proof)
	untrusted, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := stage.RetireEncryptionKey(t.Context(), backupEvidence, untrusted); err == nil {
		t.Fatal("untrusted backup inventory permitted key retirement")
	}
	sqlExec(f, `ALTER TABLE installation_audit ADD CONSTRAINT reject_retirement CHECK(action<>'encryption.retire') NOT VALID`)
	if err := stage.RetireEncryptionKey(t.Context(), backupEvidence, pub); err == nil {
		t.Fatal("unaudited retirement was allowed")
	}
	sqlExec(f, `ALTER TABLE installation_audit DROP CONSTRAINT reject_retirement`)
	if err := stage.RetireEncryptionKey(t.Context(), backupEvidence, pub); err != nil {
		t.Fatal(err)
	}
	withoutOld, err := secrets.NewKeyring(2, map[uint32][]byte{2: newKey})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.New(f.env.App.Pool, withoutOld, f.env.Cfg).CheckEncryptionKeys(t.Context()); err != nil {
		t.Fatalf("retiring the approved key broke live data: %v", err)
	}
	f.env.Stop()
	conn := cutoverFixtureConn(t, t.Context(), dbURL)
	defer conn.Close(context.Background())
	ident := func(value string) string { return pgx.Identifier{value}.Sanitize() }
	moved := "we_backup_" + ids.Token(8)
	if _, err := conn.Exec(t.Context(), "ALTER SCHEMA "+ident(schema)+" RENAME TO "+ident(moved)); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var restored bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_namespace WHERE nspname=$1)`, schema).Scan(&restored); err != nil {
			t.Error(err)
			return
		}
		if restored {
			if _, err := conn.Exec(ctx, "DROP SCHEMA "+ident(moved)+" CASCADE"); err != nil {
				t.Error(err)
			}
		} else if _, err := conn.Exec(ctx, "ALTER SCHEMA "+ident(moved)+" RENAME TO "+ident(schema)); err != nil {
			t.Error(err)
		}
	}()
	run("pg_restore", "--exit-on-error", "--single-transaction", "--no-owner", "--no-privileges", "--dbname="+libpqURL, backup)
	pool, err := db.Connect(t.Context(), dbURL, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	old, _ := secrets.New(f.env.Cfg.SecretKey)
	r := store.New(pool, old, f.env.Cfg)
	restored, err := r.GetEvent(t.Context(), ws, event)
	if err != nil || string(restored.Body) != "sealed before retirement" {
		t.Fatalf("historical key failed to open backup: %v", err)
	}
	r = store.New(pool, withoutOld, f.env.Cfg)
	if _, err := r.GetEvent(t.Context(), ws, event); err == nil {
		t.Fatal("historical backup opened with an unrelated key set")
	}
}
