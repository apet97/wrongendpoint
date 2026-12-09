package integration

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/app"
	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/apet97/wrongendpoint/pkg/client"
	"github.com/jackc/pgx/v5"
)

func signedM10(t *testing.T, key ed25519.PrivateKey, document any) []byte {
	t.Helper()
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := json.Marshal(map[string][]byte{"payload": raw, "signature": ed25519.Sign(key, raw)})
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func TestRecoveryStartupAndSelectiveCutover(t *testing.T) {
	ctx := t.Context()
	target := testutil.NewDatabase(t)
	location, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	peer := location.Host
	schema := strings.Split(location.Query().Get("search_path"), ",")[0]
	migrator, baseline, candidate := "we_m10_m_"+ids.Token(8), "we_m10_b_"+ids.Token(8), "we_m10_r_"+ids.Token(8)
	password := ids.Token(24)
	q := func(s string) string { return pgx.Identifier{s}.Sanitize() }
	roleURL := func(role string) string {
		v := *location
		v.User = url.UserPassword(role, password)
		return v.String()
	}
	admin := cutoverFixtureConn(t, ctx, target)
	defer admin.Close(context.Background())
	for _, role := range []string{migrator, baseline, candidate} {
		if _, err := admin.Exec(ctx, "CREATE ROLE "+q(role)+" LOGIN PASSWORD '"+password+"'"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			c := cutoverFixtureConn(t, context.Background(), target)
			defer c.Close(context.Background())
			if _, err := c.Exec(context.Background(), "REASSIGN OWNED BY "+q(role)+" TO CURRENT_USER; DROP OWNED BY "+q(role)+"; DROP ROLE "+q(role)); err != nil {
				t.Error(err)
			}
		})
	}
	if _, err := admin.Exec(ctx, "ALTER SCHEMA "+q(schema)+" OWNER TO "+q(migrator)+
		"; GRANT USAGE ON SCHEMA "+q(schema)+" TO "+q(baseline)+","+q(candidate)+
		"; GRANT pg_read_all_stats TO "+q(migrator)+
		"; GRANT EXECUTE ON FUNCTION pg_control_system() TO "+q(migrator)); err != nil {
		t.Fatal(err)
	}
	move := cutoverFixtureConn(t, ctx, roleURL(migrator))
	defer move.Close(context.Background())
	pool, err := db.Connect(ctx, roleURL(migrator), 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Migrate(ctx, pool); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	pool.Close()
	for _, role := range []string{baseline, candidate} {
		if _, err := move.Exec(ctx, "GRANT SELECT,INSERT,UPDATE,DELETE ON ALL TABLES IN SCHEMA "+q(schema)+" TO "+q(role)+
			"; GRANT USAGE,SELECT ON ALL SEQUENCES IN SCHEMA "+q(schema)+" TO "+q(role)+
			"; REVOKE INSERT,UPDATE,DELETE ON execution_cutover,encryption_state,encryption_key_history FROM "+q(role)); err != nil {
			t.Fatal(err)
		}
	}

	connector := connectorTestWithOptions(t, testutil.Options{DBURL: roleURL(baseline), Config: func(c *testutilConfig) { c.Role = "api" }})
	f := connector.fixture
	ws := f.c.Workspace
	createConfigEnvironment(f, "restored secret evidence")
	owner := f.c.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"].(string)
	oldToken := f.c.Post("/tokens", map[string]any{"name": "surviving grant", "scopes": []string{"*"}}).Want(201).Str("secret")
	sink := newSink(t)
	d := f.destination("restored receiver", sink.URL, nil)
	ep, endpointURL := f.endpoint(nil)
	f.route(ep, []string{d}, nil)
	_, event := send(t, endpointURL, `{"private":"restored-canary"}`, nil)
	f.c.Get("/events/" + event).Want(200)
	member := invite(t, f.env, f.c, "retired@example.com", "viewer")
	memberID := member.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"].(string)
	member.Get("/events/" + event).Want(200)
	invitation := f.c.Post("/workspace/invitations", map[string]string{"email": "pending@example.com", "role": "viewer"}).Want(201)
	inviteToken := invitation.Str("token")
	f.env.NewClient().Get("/invitations/" + inviteToken).Want(200)
	_, second := send(t, endpointURL, `{"private":"unknown-send"}`, nil)
	if second == "" {
		t.Fatal("cannot create second effect fixture")
	}
	claims, err := f.env.App.Store.ClaimForDestination(ctx, d, "stale-worker", 2, time.Minute)
	if err != nil || len(claims) != 2 {
		t.Fatalf("prepare stale claim: %v", err)
	}
	var automatedTraffic atomic.Int32
	controlledDestination, controlled := verifiedFixtureReceiver(t, f, "/recovery", map[string]any{"timeout_ms": 1000}, func(w http.ResponseWriter, _ *http.Request) {
		automatedTraffic.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	binding := connector.binding("http.post", controlled.URL+"/connector")
	connector.c.Post("/connectors", connector.proof(binding)).Want(201)
	monitor := createSynthetic(t, f, "Recovery stale schedule", []string{controlledDestination}, "once", time.Now().Add(-time.Second), 0)
	grantPerformance(f, controlledDestination, http.MethodPost, 4, 2)
	profile := profileFrom(f, performanceInput(controlledDestination, api.PerformanceStage{Kind: "steady", Rate: 2, Seconds: 2, Concurrency: 2}))
	run := startPerformance(f, profile, "prior-generation-permit")
	tunnel := f.c.Post("/tunnels", map[string]string{"name": "Recovery stale agent"}).Want(201).Str("id")
	consent := tunnelBinding(f, tunnel, "Review capture", "mirror", ep, controlled.URL+"/local")
	enroll := f.c.Post("/tunnels/"+tunnel+"/enrollment", nil).Want(200).Str("token")
	lease, err := client.New(f.env.BaseURL, "").ConnectTunnel(ctx, tunnel, enroll, []api.TunnelConsent{consent})
	if err != nil {
		t.Fatal("unable to establish the baseline agent session")
	}
	restoreSnapshot := backupCutoverFixture(t, ctx, location, schema)
	f.c.Delete("/workspace/members/" + memberID).Want(204)
	f.c.Delete("/workspace/invitations/" + invitation.Str("id")).Want(204)
	first := &claims[0]
	if reserved, err := f.env.App.Store.ReserveDeliveryTransmission(ctx, first, "stale-worker", false); err != nil || !reserved {
		t.Fatalf("prepare externally observed send: %v", err)
	}
	response, err := f.env.App.Outbound.Do(ctx, outbound.Request{Method: http.MethodPost, URL: sink.URL, Body: []byte("one observed effect")})
	if err != nil || response.Status != 200 || sink.Count() != 1 {
		t.Fatalf("failed to establish the receiver observation: %v", err)
	}
	sqlExec(f, `UPDATE api_tokens SET revoked_at=clock_timestamp() WHERE workspace_id=$1`, ws)
	f.c.WithToken(oldToken).Get("/events/" + event).Want(401)
	baselinePool := f.env.App.Pool
	baselineConn, err := baselinePool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer baselineConn.Release()
	before := f.env.App.Store
	cookies := f.c.HTTP.Jar.Cookies(&url.URL{Scheme: "http", Host: "127.0.0.1"})
	old := cutoverFixtureConn(t, ctx, roleURL(baseline))
	defer old.Close(context.Background())

	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	fence := db.Fence{Phase: "close", Controls: db.FenceControls{IngressClosed: true, EgressClosed: true, BaselineRestartDisabled: true, OutstandingSendsClassified: true}, Recovery: true, Generation: ids.New(), Schema: schema, Migrator: migrator,
		BaselineRoles: []string{baseline}, RuntimeRoles: []string{candidate}, ExpiresAt: time.Now().Add(5 * time.Minute)}
	var started time.Time
	if err := move.QueryRow(ctx, `SELECT p.cluster_id,p.timeline,d.oid,pg_postmaster_start_time()
		FROM execution_primary() p CROSS JOIN pg_database d WHERE d.datname=current_database()`).Scan(&fence.ClusterID, &fence.Timeline, &fence.DatabaseOID, &started); err != nil {
		t.Fatal(err)
	}
	step := func() error { return db.ApplyCutover(ctx, move, signedM10(t, key, fence), pub) }
	if err := step(); err == nil {
		t.Fatal("closed with a live baseline API and worker claim")
	}
	if _, err := admin.Exec(ctx, "ALTER ROLE "+q(baseline)+" NOLOGIN PASSWORD NULL"); err != nil {
		t.Fatal(err)
	}
	admin.Close(ctx)
	if err := step(); err == nil {
		t.Fatal("closed with baseline database sessions still alive")
	}
	admin = cutoverFixtureConn(t, ctx, target)
	if _, err := admin.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
		WHERE datname=current_database() AND usename=$1 AND pid<>pg_backend_pid()`, baseline); err != nil {
		t.Fatal(err)
	}
	admin.Close(ctx)
	baselineConn.Release()
	restoreSnapshot()
	var forgotten bool
	if err := move.QueryRow(ctx, `SELECT (SELECT revoked_at IS NULL FROM api_tokens WHERE workspace_id=$2 LIMIT 1)
		AND (SELECT transmission_reserved_at IS NULL FROM delivery_attempts WHERE id=$1)`, first.AttemptID, ws).Scan(&forgotten); err != nil || !forgotten {
		t.Fatal("rewound snapshot did not omit revocation and dispatch intent")
	}
	if err := step(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := old.Exec(ctx, "SELECT 1 FROM events"); err == nil {
		t.Fatal("stale database session survived the fence")
	}
	if ok, _ := before.CompleteAttempt(ctx, &claims[0], "stale-worker", store.AttemptOutcome{Status: "succeeded", NextStatus: "succeeded"}); ok {
		t.Fatal("stale worker settled a pre-cutover claim")
	}
	if r := f.c.Get("/events/" + event); r.Status == 200 {
		t.Fatal("baseline API disclosed protected data while closed")
	}
	fence.Phase = "migrate"
	if err := step(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// Execute the operator-only entry point with matching keys against the
	// rewound database while runtime authority is still closed.
	runner := filepath.Join(t.TempDir(), "wrongendpoint-server")
	if output, err := exec.CommandContext(ctx, "go", "build", "-o", runner, "../../cmd/wrongendpoint-server").CombinedOutput(); err != nil {
		t.Fatalf("build recovery command: %v %s", err, output)
	}
	operatorCommand := func(args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, runner, args...)
		cmd.Env = []string{"WE_DATABASE_URL=" + roleURL(migrator),
			"WE_SECRET_KEY=" + base64.StdEncoding.EncodeToString(testutil.BaseConfig(target).SecretKey)}
		output, err := cmd.Output()
		if err != nil {
			t.Fatalf("operator command %s: %v", args[0], err)
		}
		return output
	}
	recovery := operatorCommand("recovery")
	if !bytes.Contains(recovery, []byte(`"phase":"closed"`)) || !bytes.Contains(recovery, []byte(`"keys_checked":true`)) ||
		bytes.Contains(recovery, []byte(portableSecret)) {
		t.Fatal("operator recovery did not authenticate the restored keyring in isolation")
	}
	fence.Phase = "activate"
	if err := step(); err == nil {
		t.Fatal("restored authority activated before reconciliation")
	}
	fence.Phase = "reconcile"
	fence.Selection = &db.RecoverySelection{Memberships: []db.RecoveryMembership{{WorkspaceID: ws, UserID: owner, Role: "owner"}}, RetainInstanceAdmins: []string{owner},
		Effects: []db.RecoveryEffect{{WorkspaceID: ws, DeliveryID: first.ID, AttemptID: first.AttemptID, Disposition: "applied"}}}
	if _, err := move.Exec(ctx, `ALTER TABLE installation_audit ADD CONSTRAINT reject_recovery_audit
		CHECK(action<>'cutover.reconcile') NOT VALID`); err != nil {
		t.Fatal(err)
	}
	if err := step(); err == nil || !strings.Contains(err.Error(), "reject_recovery_audit") {
		t.Fatalf("required recovery audit did not refuse change: %v", err)
	}
	var revoked int
	if err := move.QueryRow(ctx, `SELECT count(*) FROM api_tokens WHERE revoked_at IS NOT NULL`).Scan(&revoked); err != nil || revoked != 0 {
		t.Fatal("revocation survived failed installation audit")
	}
	if _, err := move.Exec(ctx, `ALTER TABLE installation_audit DROP CONSTRAINT reject_recovery_audit`); err != nil {
		t.Fatal(err)
	}
	if err := step(); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	fence.Phase, fence.Selection = "activate", nil
	if err := step(); err != nil {
		t.Fatalf("activate: %v", err)
	}
	if r := f.c.Get("/events/" + event); r.Status == 200 {
		t.Fatal("baseline API accepted old authority after activation")
	}
	f.env.Stop()
	noAuthority := testutil.BaseConfig(roleURL(candidate))
	noAuthority.CutoverGeneration = fence.Generation
	if a, err := app.New(ctx, noAuthority, app.NewLogger(noAuthority), app.Options{}); a != nil || !errors.Is(err, db.ErrCutoverClosed) {
		if a != nil {
			a.Close()
		}
		t.Fatalf("activated recovery without the external primary authority: %v", err)
	}
	doc := db.PrimaryAuthority{Phase: "active", Generation: fence.Generation, Schema: schema, Peer: peer, ClusterID: fence.ClusterID,
		Timeline: fence.Timeline, DatabaseOID: fence.DatabaseOID, PostmasterStarted: started, ExpiresAt: time.Now().Add(5 * time.Minute)}
	path := filepath.Join(t.TempDir(), "primary.json")
	writeAuthority := func(doc db.PrimaryAuthority) {
		t.Helper()
		tmp := path + ".next"
		if err := os.WriteFile(tmp, signedM10(t, key, doc), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, path); err != nil {
			t.Fatal(err)
		}
	}
	writeAuthority(doc)
	cfg := func(c *testutilConfig) {
		c.CutoverGeneration = fence.Generation
		c.PrimaryAuthorityFile = path
		c.PrimaryAuthorityKey = pub
		c.DestinationAttestationKey = f.env.Cfg.DestinationAttestationKey
	}
	mismatched := testutil.BaseConfig(roleURL(candidate))
	cfg(mismatched)
	mismatched.SecretKey = bytes.Repeat([]byte{43}, 32)
	if a, err := app.New(ctx, mismatched, app.NewLogger(mismatched), app.Options{}); a != nil || err == nil ||
		!strings.Contains(err.Error(), "cannot authenticate a retained envelope") {
		if a != nil {
			a.Close()
		}
		t.Fatal("candidate accepted a mismatched restored encryption key")
	}
	candidateAPI := testutil.Start(t, testutil.Options{DBURL: roleURL(candidate), Config: func(c *testutilConfig) { cfg(c); c.Role = "api" }})
	worker := testutil.Start(t, testutil.Options{DBURL: roleURL(candidate), Config: func(c *testutilConfig) { cfg(c); c.Role = "worker" }})
	revokedClient := candidateAPI.NewClient().WithToken(oldToken)
	revokedClient.Get("/events/" + event).Want(401)
	session := candidateAPI.NewClient()
	session.Workspace = ws
	newURL, _ := url.Parse(candidateAPI.BaseURL)
	session.HTTP.Jar.SetCookies(newURL, cookies)
	session.Get("/events/" + event).Want(401)
	restoredGuest := candidateAPI.NewClient()
	restoredGuest.Post("/auth/login", map[string]string{"email": "retired@example.com", "password": "another long password"}).Want(401)
	restoredGuest.Get("/invitations/" + inviteToken).Want(404)
	restoredGuest.Post("/auth/register", map[string]string{"email": "pending@example.com", "name": "Pending",
		"password": "another long password", "invitation_token": inviteToken}).Want(403)
	if sink.Count() != 1 {
		t.Fatal("a restored delivery repeated its receiver effect")
	}
	var held bool
	if err := move.QueryRow(ctx, `SELECT EXISTS(SELECT FROM delivery_upgrade_holds WHERE delivery_id=$1 AND settled_at IS NULL)`, claims[1].ID).Scan(&held); err != nil || !held {
		t.Fatal("unknown receiver outcome was not held")
	}

	if _, err := client.New(candidateAPI.BaseURL, "").PollTunnel(ctx, tunnel, lease); err == nil {
		t.Fatal("rewound tunnel lease regained authority")
	}
	var staleClosed bool
	if err := move.QueryRow(ctx, `SELECT
		(SELECT cancelled AND completed_at IS NOT NULL FROM performance_runs WHERE id=$1) AND
		(SELECT NOT enabled FROM monitors WHERE id=$2) AND
		(SELECT revoked_at IS NOT NULL FROM connector_bindings WHERE id=$3)`, run, monitor.ID, binding.ID).Scan(&staleClosed); err != nil || !staleClosed {
		t.Fatalf("stale permit, schedule or binding survived reconciliation: %v", err)
	}

	t.Run("live authority withdrawal closes surviving roles", func(t *testing.T) {
		suspect, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer suspect.Close()
		guard, err := db.NewRuntimeFence(path, pub, fence.Generation)
		if err != nil {
			t.Fatal(err)
		}
		unknown := *location
		unknown.Host = suspect.Addr().String()
		unknown.User = url.UserPassword(candidate, password)
		cctx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
		defer cancel()
		if p, err := db.ConnectRuntime(cctx, unknown.String(), 1, guard); err == nil {
			p.Close()
			t.Fatal("accepted an unapproved database peer")
		}
		if ln, ok := suspect.(*net.TCPListener); ok {
			_ = ln.SetDeadline(time.Now().Add(20 * time.Millisecond))
		}
		if c, err := suspect.Accept(); err == nil {
			c.Close()
			t.Fatal("connected to unapproved database peer")
		}
		// An ordinary connection loss on the same primary is recoverable.
		candidateAPI.App.Pool.Reset()
		if err := candidateAPI.App.Pool.Ping(ctx); err != nil {
			t.Fatalf("same-primary reconnection failed: %v", err)
		}
		fresh := candidateAPI.NewClient()
		fresh.Workspace = ws
		fresh.Post("/auth/login", map[string]string{"email": "owner@example.com", "password": "correct horse battery"}).Want(200)
		refused := configApplyClient(fresh, "try-restored-binding").Post(invocations(binding), spec(binding, api.ConnectorInput{Payload: textValue("stale")}))
		if refused.Status < 400 || automatedTraffic.Load() != 0 {
			t.Fatal("restored automation acquired receiver authority")
		}

		streamCtx, streamCancel := context.WithTimeout(ctx, 5*time.Second)
		defer streamCancel()
		req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, candidateAPI.BaseURL+"/api/v1/stream", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-WrongEndpoint-Workspace", ws)
		stream, err := fresh.HTTP.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Body.Close()
		if stream.StatusCode != 200 {
			t.Fatalf("fresh stream status %d", stream.StatusCode)
		}
		lines := bufio.NewReader(stream.Body)
		for range 3 {
			if _, err := lines.ReadString('\n'); err != nil {
				t.Fatal("stream did not establish")
			}
		}
		doc.Phase = "closed"
		writeAuthority(doc)
		testutil.Eventually(t, 3*time.Second, "surviving API loses its public listener", func() bool {
			resp, err := http.Get(candidateAPI.BaseURL + "/readyz")
			if err != nil {
				return true
			}
			resp.Body.Close()
			return resp.StatusCode >= 500
		})
		if data, err := lines.ReadString('\n'); data != "" || err == nil || streamCtx.Err() != nil {
			t.Fatal("the old stream survived authority withdrawal")
		}
		if err := worker.App.Fence.Check(); !errors.Is(err, db.ErrCutoverClosed) {
			t.Fatal("worker did not observe withdrawn authority")
		}
	})
	worker.Stop()
	candidateAPI.Stop()
	if _, err := move.Exec(ctx, `DELETE FROM workspaces WHERE id=$1`, ws); err != nil {
		t.Fatal(err)
	}
	move.Close(ctx)
	reopened := cutoverFixtureConn(t, ctx, roleURL(migrator))
	defer reopened.Close(context.Background())
	var fromCLI []db.CutoverAuditEntry
	if err := json.Unmarshal(operatorCommand("cutover-audit", "-generation", fence.Generation), &fromCLI); err != nil || len(fromCLI) != 5 {
		t.Fatal("operator command could not read the durable cutover audit")
	}
	audit, err := db.CutoverAudit(ctx, reopened, fence.Generation)
	if err != nil || len(audit) != 5 {
		t.Fatalf("installation audit did not survive tenant deletion and reconnect: %v, %d rows", err, len(audit))
	}
}
