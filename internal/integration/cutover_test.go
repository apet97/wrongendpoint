package integration

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/bench/recovery"
	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/signature"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/jackc/pgx/v5"
)

func TestQuiescedMigrationRequiresRevokedBaselineAndIndependentFence(t *testing.T) {
	ctx := t.Context()
	dbURL := testutil.NewDatabase(t)
	u, err := url.Parse(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	schema := strings.Split(u.Query().Get("search_path"), ",")[0]
	migrator, baseline, runtime := "we_migrator_"+ids.Token(8), "we_baseline_"+ids.Token(8), "we_runtime_"+ids.Token(8)
	password := ids.Token(24)
	quoted := func(s string) string { return pgx.Identifier{s}.Sanitize() }
	admin := cutoverFixtureConn(t, ctx, dbURL)
	defer admin.Close(context.Background())
	for _, role := range []string{migrator, baseline, runtime} {
		_, err = admin.Exec(ctx, "CREATE ROLE "+quoted(role)+" LOGIN PASSWORD '"+password+"'")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			c := cutoverFixtureConn(t, ctx, dbURL)
			defer c.Close(ctx)
			if _, err := c.Exec(ctx, "REASSIGN OWNED BY "+quoted(role)+" TO CURRENT_USER; DROP OWNED BY "+quoted(role)); err != nil {
				t.Error(err)
			}
			if _, err := c.Exec(ctx, "DROP ROLE "+quoted(role)); err != nil {
				t.Error(err)
			}
		})
	}
	// The fixture administrator owns the role allocation. Only the dedicated
	// migrator owns the product schema and fence tables.
	if _, err := admin.Exec(ctx, "ALTER SCHEMA "+quoted(schema)+" OWNER TO "+quoted(migrator)+"; GRANT USAGE ON SCHEMA "+quoted(schema)+" TO "+quoted(runtime)); err != nil {
		t.Fatal(err)
	}
	// execution_primary is SECURITY DEFINER and calls the control functions
	// as its owner. Grant the migrator just the needed inspection functions.
	if _, err := admin.Exec(ctx, "GRANT EXECUTE ON FUNCTION pg_control_system() TO "+quoted(migrator)+"; GRANT pg_read_all_stats TO "+quoted(migrator)); err != nil {
		t.Fatal(err)
	}
	roleURL := func(role string) string {
		clone := *u
		clone.User = url.UserPassword(role, password)
		return clone.String()
	}
	move := cutoverFixtureConn(t, ctx, roleURL(migrator))
	defer move.Close(context.Background())
	migrations, err := db.Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := move.Exec(ctx, `CREATE TABLE schema_migrations(version integer PRIMARY KEY,name text NOT NULL,applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:19] {
		if _, err := move.Exec(ctx, m.SQL); err != nil {
			t.Fatal(err)
		}
		if _, err := move.Exec(ctx, `INSERT INTO schema_migrations(version,name) VALUES($1,$2)`, m.Version, m.Name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := move.Exec(ctx, "GRANT USAGE ON SCHEMA "+quoted(schema)+" TO "+quoted(baseline)+
		"; GRANT SELECT,INSERT,UPDATE,DELETE ON ALL TABLES IN SCHEMA "+quoted(schema)+" TO "+quoted(baseline)); err != nil {
		t.Fatal(err)
	}
	old := cutoverFixtureConn(t, ctx, roleURL(baseline))
	defer old.Close(context.Background())
	assertBaselineAccess := func() {
		var present int
		if err := old.QueryRow(ctx, `SELECT count(*) FROM workspaces`).Scan(&present); err != nil {
			t.Fatalf("live baseline role lacks application table access: %v", err)
		}
	}
	ws, endpoint, legacyID, captureToken := ids.New(), ids.New(), ids.New(), ids.Token(16)
	const legacyKey = "legacy-provider-fixture"
	const payload = `{"provider":"fixture"}`
	policy := signature.Policy{Provider: signature.GitHub}
	signed, err := signature.Sign(policy, legacyKey, signature.SignInput{Body: []byte(payload)})
	if err != nil {
		t.Fatal(err)
	}
	headers := http.Header{}
	for k, v := range signed {
		headers.Set(k, v)
	}
	box, err := testutil.BaseConfig(dbURL).EncryptionBox()
	if err != nil {
		t.Fatal(err)
	}
	aad := "endpoint_secret:" + ws + ":" + endpoint
	ciphertext, err := box.Seal([]byte(legacyKey), aad)
	if err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO workspaces(id,name) VALUES($1,'legacy integrator')`, []any{ws}},
		{`INSERT INTO workspace_usage(workspace_id) VALUES($1)`, []any{ws}},
		{`INSERT INTO endpoints(id,workspace_id,name,token,verification,reject_invalid) VALUES($1,$2,'legacy provider',$3,$4,true)`, []any{endpoint, ws, captureToken, policy}},
		{`INSERT INTO endpoint_secrets(id,workspace_id,endpoint_id,ciphertext) VALUES($1,$2,$3,$4)`, []any{legacyID, ws, endpoint, ciphertext}},
	} {
		if _, err := old.Exec(ctx, fixture.sql, fixture.args...); err != nil {
			t.Fatal(err)
		}
	}
	var before []byte
	if err := old.QueryRow(ctx, `SELECT ciphertext FROM endpoint_secrets WHERE endpoint_id=$1 AND id=$2`, endpoint, legacyID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	material, err := box.Open(before, aad)
	if err != nil {
		t.Fatal(err)
	}
	if result := signature.Verify(policy, []signature.Secret{{ID: legacyID, Value: string(material)}}, signature.Request{Header: headers.Get, Body: []byte(payload)}, time.Now()); result.Status != signature.StatusValid {
		t.Fatal("the baseline provider credential did not verify")
	}
	assertBaselineAccess()
	bin := filepath.Join(t.TempDir(), "wrongendpoint-server")
	if output, err := exec.CommandContext(ctx, "go", "build", "-o", bin, "../../cmd/wrongendpoint-server").CombinedOutput(); err != nil {
		t.Fatalf("build migration entry points: %v %s", err, output)
	}
	for _, command := range []string{"migrate", "serve"} {
		check, cancel := context.WithTimeout(ctx, 10*time.Second)
		cmd := exec.CommandContext(check, bin, command)
		cmd.Env = append(recovery.ServerEnv(roleURL(migrator), "http://127.0.0.1:8480", "8481", ids.Token(24)),
			"WE_ROLE=api", "WE_LISTEN_ADDR=127.0.0.1:0")
		output, err := cmd.CombinedOutput()
		cancel()
		if err == nil || !strings.Contains(string(output), db.ErrCutoverClosed.Error()) {
			t.Fatalf("%s did not refuse the live baseline: %v %s", command, err, output)
		}
		var version int
		if err := move.QueryRow(ctx, `SELECT max(version) FROM schema_migrations`).Scan(&version); err != nil || version != 19 {
			t.Fatalf("%s modified the baseline ledger: version %d, %v", command, version, err)
		}
	}
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := db.Fence{Phase: "close", Controls: db.FenceControls{AgentEgressClosed: true, IngressClosed: true, EgressClosed: true, BaselineRestartDisabled: true, OutstandingSendsClassified: true}, Schema: schema, Generation: ids.New(), Migrator: migrator,
		BaselineRoles: []string{baseline}, RuntimeRoles: []string{runtime}, ExpiresAt: time.Now().Add(5 * time.Minute)}
	if err := move.QueryRow(ctx, `SELECT p.system_identifier::text,left(pg_walfile_name(pg_current_wal_lsn()),8),d.oid FROM pg_control_system() p CROSS JOIN pg_database d WHERE d.datname=current_database()`).
		Scan(&f.ClusterID, &f.Timeline, &f.DatabaseOID); err != nil {
		t.Fatal(err)
	}
	proof := func(f db.Fence, k ed25519.PrivateKey) []byte {
		p, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(map[string][]byte{"payload": p, "signature": ed25519.Sign(k, p)})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	_, rogue, _ := ed25519.GenerateKey(nil)
	if err := db.ApplyCutover(ctx, move, proof(f, rogue), pub, testutil.BaseConfig("").SecretKey); err == nil {
		t.Fatal("accepted an untrusted fence")
	}
	if _, err := admin.Exec(ctx, "ALTER ROLE "+quoted(baseline)+" NOLOGIN PASSWORD NULL"); err != nil {
		t.Fatal(err)
	}
	admin.Close(ctx)
	if err := db.ApplyCutover(ctx, move, proof(f, key), pub, testutil.BaseConfig("").SecretKey); err == nil {
		t.Fatal("cutover proceeded with an established baseline connection")
	}
	assertBaselineAccess()
	old.Close(ctx)
	roundTripLegacyCutoverDump(t, ctx, u, schema)
	unfenced := f
	unfenced.Controls.EgressClosed = false
	if err := db.ApplyCutover(ctx, move, proof(unfenced, key), pub, testutil.BaseConfig("").SecretKey); err == nil {
		t.Fatal("cutover proceeded without confirmed egress fencing")
	}
	if err := db.ApplyCutover(ctx, move, proof(f, key), pub, testutil.BaseConfig("").SecretKey); err != nil {
		t.Fatalf("close after draining the roles: %v", err)
	}
	if _, err := db.ExecutionAccess(ctx, move, ""); !errors.Is(err, db.ErrCutoverClosed) {
		t.Fatalf("closed execution was accessible: %v", err)
	}
	bad := f
	bad.Phase, bad.Generation = "activate", ids.New()
	if err := db.ApplyCutover(ctx, move, proof(bad, key), pub, testutil.BaseConfig("").SecretKey); err == nil {
		t.Fatal("accepted another generation")
	}
	if _, err := db.ExecutionAccess(ctx, move, ""); !errors.Is(err, db.ErrCutoverClosed) {
		t.Fatal("failed reconciliation reopened execution")
	}
	f.Phase = "migrate"
	if err := db.ApplyCutover(ctx, move, proof(f, key), pub, testutil.BaseConfig("").SecretKey); err != nil {
		t.Fatal(err)
	}
	if _, err := move.Exec(ctx, "GRANT SELECT ON execution_cutover TO "+quoted(runtime)); err != nil {
		t.Fatal(err)
	}
	if _, err := move.Exec(ctx, "GRANT SELECT,INSERT,UPDATE,DELETE ON ALL TABLES IN SCHEMA "+quoted(schema)+" TO "+quoted(runtime)+
		"; GRANT USAGE,SELECT ON ALL SEQUENCES IN SCHEMA "+quoted(schema)+" TO "+quoted(runtime)+
		"; REVOKE INSERT,UPDATE,DELETE ON execution_cutover,encryption_state,encryption_key_history FROM "+quoted(runtime)); err != nil {
		t.Fatal(err)
	}
	f.Phase = "activate"
	if err := db.ApplyCutover(ctx, move, proof(f, key), pub, testutil.BaseConfig("").SecretKey); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecutionAccess(ctx, move, f.Generation); !errors.Is(err, db.ErrCutoverClosed) {
		t.Fatal("migration credential could run the data plane")
	}
	node := cutoverFixtureConn(t, ctx, roleURL(runtime))
	defer node.Close(context.Background())
	if active, err := db.ExecutionAccess(ctx, node, f.Generation); err != nil || !active {
		t.Fatalf("the approved runtime is closed: %v", err)
	}
	if _, err := db.ExecutionAccess(ctx, node, ids.New()); !errors.Is(err, db.ErrCutoverClosed) {
		t.Fatal("a stale runtime generation was admitted")
	}
	authorityPath := forwardAuthority(t, move, dbURL, f, key)
	env := testutil.Start(t, testutil.Options{DBURL: roleURL(runtime), Config: func(c *testutilConfig) {
		c.CutoverGeneration, c.PrimaryAuthorityFile, c.PrimaryAuthorityKey = f.Generation, authorityPath, pub
	}})
	client := env.Setup()
	who := client.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"]
	// Provision the fixture membership through the serving connection. A
	// migrator write after signing authority is an out-of-band change.
	if _, err := env.App.Pool.Exec(ctx, `INSERT INTO memberships(workspace_id,user_id,role) VALUES($1,$2,'owner')`, ws, who); err != nil {
		t.Fatal(err)
	}
	client.Workspace = ws
	fixture := &fixture{t: t, env: env, c: client}
	sink := newSink(t)
	dest := fixture.destination("legacy provider receiver", sink.URL, nil)
	fixture.route(endpoint, []string{dest}, nil)
	target := env.BaseURL + "/in/" + captureToken
	status, event := send(t, target, payload, signed)
	if status != 200 || event == "" {
		t.Fatalf("unchanged provider request after cutover: status %d, event ID %q", status, event)
	}
	fixture.waitDeliveries("&event_id="+event, "succeeded", 1, 10*time.Second)
	if listed := client.Get("/endpoints/" + endpoint + "/secrets").Want(200).List(); len(listed) != 1 ||
		listed[0]["id"] != legacyID || listed[0]["use_class"] != "verification_only" {
		t.Fatal("migration changed the key identity or left it test-signable")
	}
	path := "/endpoints/" + endpoint
	client.Post(path+"/send", map[string]any{"body": payload, "signing": map[string]any{"provider": "github", "use_endpoint_policy": true}}).Want(422)
	const rotated = "rotated-provider-fixture"
	next := client.Post(path+"/secrets", map[string]any{"secret": rotated, "expire_others_in_hours": 0}).Want(201)
	if next.Str("use_class") != "verification_only" {
		t.Fatal("default rotation changed the production purpose")
	}
	if status, _ := send(t, target, payload, signed); status != 401 {
		t.Fatal("the previous generation still verified after immediate rotation")
	}
	updated, err := signature.Sign(policy, rotated, signature.SignInput{Body: []byte(payload)})
	if err != nil {
		t.Fatal(err)
	}
	status, event = send(t, target, payload, updated)
	if status != 200 {
		t.Fatal("rotated provider key could not verify")
	}
	fixture.waitDeliveries("&event_id="+event, "succeeded", 1, 10*time.Second)
	if sink.Count() != 2 {
		t.Fatal("provider delivery did not continue across cutover and rotation")
	}
}

func cutoverFixtureConn(t *testing.T, ctx context.Context, raw string) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(ctx, raw)
	if err != nil {
		t.Fatal("cutover fixture connection failed")
	}
	return c
}

func roundTripLegacyCutoverDump(t *testing.T, ctx context.Context, u *url.URL, schema string) {
	t.Helper()
	restore := backupCutoverFixture(t, ctx, u, schema)
	restore()
}

func backupCutoverFixture(t *testing.T, ctx context.Context, u *url.URL, schema string) func() {
	t.Helper()
	// Keep both commands scoped to the explicitly allocated test schema in the
	// stamped database. Restore also filters the contents of the archive.
	if !strings.HasPrefix(schema, "we_test_") || u.Path != "/"+os.Getenv("WE_FIXTURE_DATABASE") {
		t.Fatal("cutover backup requires an allocated schema")
	}
	password, _ := u.User.Password()
	env := []string{"PATH=" + os.Getenv("PATH"), "PGHOST=" + u.Hostname(), "PGPORT=" + u.Port(),
		"PGDATABASE=" + strings.TrimPrefix(u.Path, "/"), "PGUSER=" + u.User.Username(), "PGPASSWORD=" + password,
		"PGSSLMODE=" + u.Query().Get("sslmode"), "LC_ALL=C"}
	dump := filepath.Join(t.TempDir(), "baseline.dump")
	dumpCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	backup := exec.CommandContext(dumpCtx, "pg_dump", "--no-password", "--format=custom", "--schema="+schema, "--file="+dump)
	backup.Env = env
	if err := backup.Run(); err != nil {
		t.Fatalf("fixture baseline dump: %v", err)
	}
	return func() {
		t.Helper()
		restoreCtx, stop := context.WithTimeout(ctx, 15*time.Second)
		defer stop()
		restore := exec.CommandContext(restoreCtx, "pg_restore", "--no-password", "--single-transaction", "--exit-on-error",
			"--clean", "--if-exists", "--schema="+schema, "--dbname="+strings.TrimPrefix(u.Path, "/"), dump)
		restore.Env = env
		if output, err := restore.CombinedOutput(); err != nil {
			message, _, _ := strings.Cut(string(output), "\n")
			t.Fatalf("fixture baseline restore: %v: %s", err, message)
		}
	}
}

func forwardAuthority(t *testing.T, conn *pgx.Conn, raw string, f db.Fence, key ed25519.PrivateKey) string {
	t.Helper()
	_, continuity, err := db.PrimaryContinuity(t.Context(), conn)
	if err != nil {
		t.Fatal(err)
	}
	var started time.Time
	if err := conn.QueryRow(t.Context(), "SELECT pg_postmaster_start_time()").Scan(&started); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "authority.json")
	authority := db.PrimaryAuthority{Phase: "active", Generation: f.Generation, ClusterID: f.ClusterID, Timeline: f.Timeline,
		DatabaseOID: f.DatabaseOID, Schema: f.Schema, Peer: mustCutoverURL(t, raw).Host, Continuity: continuity, PostmasterStarted: started, ExpiresAt: f.ExpiresAt}
	if err := os.WriteFile(path, signedM10(t, key, authority), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestQuiescedForwardUpgradeRejectsUnsignedContinuityMigration(t *testing.T) {
	ctx := t.Context()
	bin := filepath.Join(t.TempDir(), "wrongendpoint-server")
	if output, err := exec.CommandContext(ctx, "go", "build", "-o", bin, "../../cmd/wrongendpoint-server").CombinedOutput(); err != nil {
		t.Fatalf("build migrate entry point: %v %s", err, output)
	}
	migrations, err := db.Migrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []int{74, 75} {
		t.Run(migrations[version-1].Name, func(t *testing.T) {
			ctx := t.Context()
			migrator, baseline := "we_m10_m_"+ids.Token(8), "we_m10_b_"+ids.Token(8)
			roles := newCutoverRoles(t, migrator, baseline)
			move := cutoverFixtureConn(t, ctx, roles.url(migrator, ""))
			defer move.Close(ctx)
			cutoverSQL(t, move, `CREATE TABLE schema_migrations(version integer PRIMARY KEY,name text NOT NULL,applied_at timestamptz NOT NULL DEFAULT now())`)
			if err := pgx.BeginFunc(ctx, move, func(tx pgx.Tx) error {
				for _, m := range migrations[:version] {
					if _, err := tx.Exec(ctx, m.SQL); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations(version,name) VALUES($1,$2)", m.Version, m.Name); err != nil {
						return err
					}
				}
				_, err := tx.Exec(ctx, `UPDATE execution_cutover SET bootstrap_generation=gen_random_uuid();
					INSERT INTO workspaces(id,name) VALUES(gen_random_uuid(),'serving before continuity upgrade')`)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			grantCutoverRuntime(t, move, roles.schema, baseline, false)
			old := cutoverFixtureConn(t, ctx, roles.url(baseline, ""))
			defer old.Close(ctx)
			const state = `SELECT (SELECT jsonb_agg(to_jsonb(m) ORDER BY version)::text FROM schema_migrations m),
				(SELECT count(*) FROM workspaces),to_regclass('installation_continuity') IS NOT NULL,
				to_regprocedure('serving_write_authorized(execution_cutover)') IS NOT NULL`
			var before, after string
			var workspaces int
			var witness, serving bool
			if err := old.QueryRow(ctx, state).Scan(&before, &workspaces, &witness, &serving); err != nil ||
				workspaces != 1 || witness != (version == 75) || serving {
				t.Fatalf("incomplete baseline fixture: %v", err)
			}
			cmd := exec.CommandContext(ctx, bin, "migrate")
			cmd.Env = recovery.ServerEnv(roles.url(migrator, ""), "http://127.0.0.1:8480", "8481", ids.Token(20))
			output, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(output), db.ErrCutoverClosed.Error()) {
				t.Fatal("standalone migrate did not require a signed cutover")
			}
			if err := old.QueryRow(ctx, state).Scan(&after, &workspaces, &witness, &serving); err != nil ||
				before != after || workspaces != 1 || witness != (version == 75) || serving {
				t.Fatalf("unsigned migration changed the live schema, workspace, or ledger: %v", err)
			}
		})
	}
}
