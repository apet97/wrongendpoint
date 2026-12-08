package integration

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/secrets"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
)

func TestMixedKeyRestartRetainsSavedCredentialsProfilesAndPendingMFA(t *testing.T) {
	options := func(c *config.Config) { c.Role, c.DestinationVerification = "api", "required" }
	f := newFixture(t, testutil.Options{Config: options})
	const savedCredential, profileCredential = "Basic c2F2ZWQtdGVzdC1hdXRo", "profile-fixture-request-secret"
	var proof atomic.Value
	var savedSends, profileSends atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Wrongendpoint-Verification-Request") == "1" {
			w.Header().Set("X-Wrongendpoint-Verification", proof.Load().(string))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		switch {
		case r.Header.Get("Authorization") == savedCredential:
			savedSends.Add(1)
		case r.Header.Get("X-Environment-Auth") == profileCredential:
			profileSends.Add(1)
		default:
			t.Error("receiver did not get the expected stored credential")
		}
		_, _ = w.Write([]byte(`{"receiver":"` + savedCredential + ` ` + profileCredential + `"}`))
	}))
	defer sink.Close()
	dest := f.destination("rotation receiver", sink.URL, nil)
	destPath := "/destinations/" + dest
	proof.Store(f.c.Get(destPath).Want(200).Str("verification_code"))
	f.c.Post(destPath+"/verify", nil).Want(200)
	environment := f.c.Post("/environments", map[string]any{"name": "rotation fixture"}).Want(201).Str("id")
	secret := f.c.Post("/environment-secrets", map[string]any{"name": "profile credential", "environment_id": environment,
		"auth": map[string]any{"type": "header", "header": "X-Environment-Auth", "value": profileCredential}}).Want(201).Str("id")
	profile := f.c.Post("/auth-profiles", map[string]any{"name": "receiver", "origin": sink.URL, "environment_id": environment,
		"secret_id": secret, "secret_revision": 1}).Want(201).Str("id")
	saved := f.c.Post("/test-cases", map[string]any{"name": "stored header", "target": map[string]string{"type": "destination", "id": dest},
		"request":    map[string]any{"method": "POST", "headers": []map[string]string{{"name": "Authorization", "value": savedCredential}}},
		"assertions": []map[string]string{{"type": "status", "value": "2xx"}}}).Want(201).Str("id")
	useSecret := f.c.Post("/tokens", map[string]any{"name": "use saved credentials", "scopes": []string{"auth-profiles:use", "destinations:write", "tests:read", "tests:write"}}).Want(201).Str("secret")
	_, codes := enrollFixture(t, f.c)
	pending := f.env.NewClient().Post("/auth/login", map[string]string{"email": "owner@example.com", "password": "correct horse battery"}).Want(401).Str("challenge")
	generation := ids.New()
	sqlExec(f, `UPDATE execution_cutover SET phase='active',generation=$1,migrator=session_user,
		baseline_roles='{}',runtime_roles=ARRAY[session_user::text],cluster_id=p.cluster_id,timeline=p.timeline,
		database_oid=(SELECT oid FROM pg_database WHERE datname=current_database()) FROM execution_primary() p`, generation)
	keys := map[uint32][]byte{0: f.env.Cfg.SecretKey, 7: bytes.Repeat([]byte{73}, 32)}
	box, err := secrets.NewKeyring(7, keys)
	if err != nil {
		t.Fatal(err)
	}
	stage := store.New(f.env.App.Pool, box, f.env.Cfg)
	if err := stage.ActivateEncryptionKey(t.Context()); err != nil {
		t.Fatal(err)
	}
	if changed, err := stage.RotateCiphertexts(t.Context(), 1); err != nil || changed != 1 {
		t.Fatalf("first rotation batch %d: %v", changed, err)
	}
	keyring, err := json.Marshal(map[string]any{"active": 7, "keys": keys})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "keyring.json")
	if err := os.WriteFile(file, keyring, 0o600); err != nil {
		t.Fatal(err)
	}
	f.env.Stop()
	newRuntime := func() *testutil.Env {
		return testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *config.Config) {
			options(c)
			c.CutoverGeneration, c.KeyringFile = generation, file
		}})
	}
	mixed := newRuntime()
	use := mixed.NewClient().WithToken(useSecret)
	use.Headers = map[string]string{"Idempotency-Key": "rotating-keyring-before-rewrap"}
	profilePath := "/auth-profiles/" + profile + "/test-destination"
	input := map[string]any{"destination_id": dest, "revision": 1}
	use.Post(profilePath, input).Want(200)
	use.Post("/test-cases/"+saved+"/run", map[string]string{}).Want(200)
	for range 8 {
		if changed, err := mixed.App.Store.RotateCiphertexts(t.Context(), 1); err != nil {
			t.Fatal(err)
		} else if changed == 0 {
			break
		}
	}
	if versions, err := mixed.App.Store.CiphertextVersions(t.Context()); err != nil || !slices.Equal(versions, []uint32{7}) {
		t.Fatalf("rotation left owner versions %v: %v", versions, err)
	}
	mixed.Stop()
	resumed := newRuntime()
	use = resumed.NewClient().WithToken(useSecret)
	use.Headers = map[string]string{"Idempotency-Key": "rotating-keyring-after-rewrap"}
	use.Post(profilePath, input).Want(200)
	if r := use.Post("/test-cases/"+saved+"/run", map[string]string{}).Want(200); r.Map()["response_protected"] != true ||
		bytes.Contains(r.Raw, []byte(savedCredential)) || bytes.Contains(r.Raw, []byte(profileCredential)) || savedSends.Load() != 2 || profileSends.Load() != 2 {
		t.Fatalf("saved credentials or profile failed after restart: %s", r.Raw)
	}
	use.Get("/test-cases/" + saved + "?reveal=true").Want(403)
	owner := resumed.NewClient()
	owner.Workspace = f.c.Workspace
	mfa := map[string]any{"challenge": pending, "code": codes[0]}
	owner.Post("/auth/mfa/complete", mfa).Want(200)
	owner.Post("/auth/mfa/complete", mfa).Want(401)
	if r := owner.Get("/test-cases/" + saved + "?reveal=true").Want(200); !bytes.Contains(r.Raw, []byte(savedCredential)) || bytes.Contains(r.Raw, []byte(profileCredential)) {
		t.Fatal("audited saved-header access no longer has its exact binding")
	}
}

func TestMixedKeyOwnerRotationAndRetirement(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	var fields []string
	for _, owned := range ciphertextOwners {
		fields = append(fields, owned...)
	}
	bindings := observedCiphertextBindings(t, f, fields)
	if err := compareCases(registeredCiphertextBindings(ciphertextOwners), bindings); err != nil {
		t.Fatal(err)
	}
	ctx, pool := t.Context(), f.env.App.Pool
	// The cutover integration test separately proves how this state is reached
	// through a dedicated credential and signed external evidence.
	sqlExec(f, `UPDATE execution_cutover SET phase='active',generation=gen_random_uuid(),migrator=session_user,
		baseline_roles='{}',runtime_roles=ARRAY[session_user::text],cluster_id=p.cluster_id,timeline=p.timeline,
		database_oid=(SELECT oid FROM pg_database WHERE datname=current_database()) FROM execution_primary() p`)
	keys := map[uint32][]byte{0: f.env.Cfg.SecretKey, 1: bytes.Repeat([]byte{11}, 32), 2: bytes.Repeat([]byte{22}, 32)}
	makeStore := func(active uint32, material map[uint32][]byte) *store.Store {
		box, err := secrets.NewKeyring(active, material)
		if err != nil {
			t.Fatal(err)
		}
		return store.New(pool, box, f.env.Cfg)
	}
	stage := makeStore(1, keys)
	if err := stage.ActivateEncryptionKey(ctx); err != nil {
		t.Fatal(err)
	}
	if err := stage.SaveOIDCLogin(ctx, "pending-v2-state", "pending-v2-browser", "nonce", "second-generation verifier"); err != nil {
		t.Fatal(err)
	}
	if err := f.env.App.Store.SaveOIDCLogin(ctx, "old-writer", "old-writer", "nonce", "obsolete"); err == nil {
		t.Fatal("an old replica wrote after the encryption key advanced")
	}
	if n, err := stage.RotateCiphertexts(ctx, 2); err != nil || n != 2 {
		t.Fatalf("first bounded batch=%d: %v", n, err)
	}
	stage = makeStore(1, keys)
	if versions, err := stage.CiphertextVersions(ctx); err != nil || !slices.Contains(versions, 0) || !slices.Contains(versions, 1) {
		t.Fatalf("interrupted rotation did not retain mixed keys: %v %v", versions, err)
	}
	final := makeStore(2, keys)
	if err := final.ActivateEncryptionKey(ctx); err != nil {
		t.Fatal(err)
	}
	var generation string
	if err := pool.QueryRow(ctx, `SELECT generation::text FROM execution_cutover`).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	pub, signing, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	retire := func(key uint32, inventory []store.BackupKeySet) error {
		return final.RetireEncryptionKey(ctx, signFixtureDocument(t, signing, store.BackupKeyInventory{
			Generation: generation, Retiring: key, ExpiresAt: time.Now().Add(time.Minute), Backups: inventory,
		}), pub)
	}
	if err := retire(0, []store.BackupKeySet{}); err == nil {
		t.Fatal("retired a live key")
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := final.SaveOIDCLogin(ctx, "new-key-state", "new-key-browser", "nonce", "current verifier"); err != nil {
			t.Error(err)
		}
	})
	for i := 0; i < 64; i++ {
		n, err := final.RotateCiphertexts(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
	}
	wg.Wait()
	if _, v, err := final.TakeOIDCLogin(ctx, "pending-v2-state", "pending-v2-browser"); err != nil || v != "second-generation verifier" {
		t.Fatalf("pending versioned OIDC login failed across rotation: %v", err)
	}
	retired := makeStore(2, map[uint32][]byte{2: keys[2]})
	sqlExec(f, `ALTER TABLE endpoints ADD COLUMN unclassified_value bytea`)
	if _, err := retired.CiphertextVersions(ctx); err == nil {
		t.Fatal("inventory allowed an unclassified binary field")
	}
	sqlExec(f, `ALTER TABLE endpoints DROP COLUMN unclassified_value`)
	if err := retired.CheckEncryptionKeys(ctx); err == nil {
		t.Fatal("retired a key while a legacy OIDC exchange needed it")
	}
	if _, v, err := final.TakeOIDCLogin(ctx, "inventory-login-state", "fixture-browser"); err != nil || v != "fixture-verifier" {
		t.Fatalf("pending legacy OIDC login failed across rotation: %v", err)
	}
	if err := retired.CheckEncryptionKeys(ctx); err == nil {
		t.Fatal("old keys disappeared before an attested retirement")
	}
	for _, id := range []uint32{0, 1} {
		if err := retire(id, []store.BackupKeySet{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := retired.CheckEncryptionKeys(ctx); err != nil {
		t.Fatal(err)
	}
	if _, v, err := retired.TakeOIDCLogin(ctx, "new-key-state", "new-key-browser"); err != nil || v != "current verifier" {
		t.Fatalf("current verifier: %v", err)
	}
	endpoint := f.c.Get("/endpoints").Want(200).Items()[0]["id"].(string)
	active, err := retired.ActiveEndpointSecrets(ctx, f.c.Workspace, endpoint)
	if err != nil || len(active) != 1 || active[0].Value != "fixture-signing-secret" {
		t.Fatalf("endpoint key unavailable: %v", err)
	}
	var id string
	if err := pool.QueryRow(ctx, `SELECT id FROM events WHERE workspace_id=$1 AND sealed_meta IS NOT NULL`, f.c.Workspace).Scan(&id); err != nil {
		t.Fatal(err)
	}
	event, err := retired.GetEvent(ctx, f.c.Workspace, id)
	if err != nil || string(event.Body) != "sealed body" {
		t.Fatalf("sealed body failed after retirement: %v", err)
	}
}

func signFixtureDocument(t *testing.T, key ed25519.PrivateKey, document any) []byte {
	t.Helper()
	payload, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string][]byte{"payload": payload, "signature": ed25519.Sign(key, payload)})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestMixedKeyRotationTailLookupUsesVersionAndOwnerIndex(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	ctx := t.Context()
	pool := f.env.App.Pool
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// Use the real table and index shape in an isolated planner fixture.
	// The two synthetic envelope headers stand in for old and rotated rows.
	if _, err := tx.Exec(ctx, `CREATE TEMP TABLE rotation_tail (LIKE environment_secrets INCLUDING ALL) ON COMMIT DROP;
		INSERT INTO rotation_tail(workspace_id,environment_id,id,name,auth_type,ciphertext)
		SELECT gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),n::text,'bearer',
		  CASE WHEN n=16000 THEN decode('01'||repeat('00',32),'hex') ELSE decode('0200000007'||repeat('00',28),'hex') END
		FROM generate_series(1,16000) n;
		ANALYZE rotation_tail`); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	err = tx.QueryRow(ctx, `EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON)
		SELECT id,workspace_id,environment_id,ciphertext FROM rotation_tail
		WHERE ciphertext IS NOT NULL AND ciphertext_key_id(ciphertext)=$1
		ORDER BY id LIMIT $2 FOR UPDATE SKIP LOCKED`, 0, 32).Scan(&raw)
	if err != nil {
		t.Fatal(err)
	}
	type node struct {
		NodeType string  `json:"Node Type"`
		Actual   float64 `json:"Actual Rows"`
		Hits     int     `json:"Local Hit Blocks"`
		Reads    int     `json:"Local Read Blocks"`
		Plans    []node
	}
	var plan []struct{ Plan node }
	if err := json.Unmarshal(raw, &plan); err != nil || len(plan) != 1 || plan[0].Plan.Actual != 1 || plan[0].Plan.Hits+plan[0].Plan.Reads > 16 {
		t.Fatalf("old-version batch did not remain bounded near the tail: %s (%v)", raw, err)
	}
	var indexed func(node) bool
	indexed = func(p node) bool {
		if p.NodeType == "Index Scan" {
			return true
		}
		return slices.ContainsFunc(p.Plans, indexed)
	}
	if !indexed(plan[0].Plan) {
		t.Fatalf("retiring key lookup did not use the version-and-owner index: %s", raw)
	}
}
