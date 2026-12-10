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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/app"
	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/delivery"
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
	if _, err := db.Migrate(ctx, pool, testutil.BaseConfig("").SecretKey); err != nil {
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
	mfaSecret, recoveryCodes := enrollFixture(t, f.c)
	const currentPassword = "current reviewed owner password"
	passwordVerifier, err := auth.HashPassword(currentPassword)
	if err != nil {
		t.Fatal(err)
	}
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
	const additionalMemberships = 253
	if _, err := move.Exec(ctx, `WITH inserted AS (
		INSERT INTO users(id,email,password_hash) SELECT gen_random_uuid(),
		format('reviewed-%s@example.test',i),'fixture' FROM generate_series(1,$2::integer) i RETURNING id)
		INSERT INTO memberships(workspace_id,user_id,role) SELECT $1,id,'viewer' FROM inserted`, ws, additionalMemberships); err != nil {
		t.Fatal(err)
	}
	rows, err := move.Query(ctx, `SELECT u.id FROM users u JOIN memberships m ON m.user_id=u.id
		WHERE m.workspace_id=$1 AND u.email LIKE 'reviewed-%' ORDER BY u.id`, ws)
	if err != nil {
		t.Fatal(err)
	}
	reviewedGrants, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (db.RecoveryMembership, error) {
		v := db.RecoveryMembership{WorkspaceID: ws, Role: "viewer"}
		err := row.Scan(&v.UserID)
		return v, err
	})
	if err != nil || len(reviewedGrants) != additionalMemberships {
		t.Fatalf("collect reviewed grants: %v", err)
	}
	restoreSnapshot := backupCutoverFixture(t, ctx, location, schema)
	recoveryLogin := f.env.NewClient()
	challenge := recoveryLogin.Post("/auth/login", map[string]string{"email": "owner@example.com", "password": "correct horse battery"}).Want(401).Str("challenge")
	recoveryLogin.Post("/auth/mfa/complete", map[string]any{"challenge": challenge, "code": recoveryCodes[0]}).Want(200)
	if _, err := move.Exec(ctx, `UPDATE users SET password_hash=$2 WHERE id=$1`, owner, passwordVerifier); err != nil {
		t.Fatal(err)
	}
	credentialFingerprint, err := db.RecoveryCredentialFingerprint(ctx, move, owner, "")
	if err != nil {
		t.Fatal(err)
	}
	tunnelStart(f.c, tunnel, consent, "paused-recovery-agent", event).Want(201)
	agent := client.New(f.env.BaseURL, "")
	dispatched, err := agent.PollTunnel(ctx, tunnel, lease)
	if err != nil || dispatched.Dispatch == nil || dispatched.Dispatch.InstallationGeneration != lease.InstallationGeneration {
		t.Fatalf("issue a generation-bound dispatch before recovery: %v", err)
	}
	if err := agent.CheckTunnelDispatch(ctx, tunnel, lease, *dispatched.Dispatch); err != nil {
		t.Fatal("current issued dispatch did not pass live authority check")
	}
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
	fence := db.Fence{Phase: "close", Controls: db.FenceControls{AgentEgressClosed: true, IngressClosed: true, EgressClosed: true, BaselineRestartDisabled: true, OutstandingSendsClassified: true}, Recovery: true, Generation: ids.New(), Schema: schema, Migrator: migrator,
		BaselineRoles: []string{baseline}, RuntimeRoles: []string{candidate}, ExpiresAt: time.Now().Add(5 * time.Minute)}
	var started time.Time
	if err := move.QueryRow(ctx, `SELECT p.cluster_id,p.timeline,d.oid,pg_postmaster_start_time()
		FROM execution_primary() p CROSS JOIN pg_database d WHERE d.datname=current_database()`).Scan(&fence.ClusterID, &fence.Timeline, &fence.DatabaseOID, &started); err != nil {
		t.Fatal(err)
	}
	step := func() error {
		return db.ApplyCutover(ctx, move, signedM10(t, key, fence), pub, testutil.BaseConfig("").SecretKey)
	}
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
	fence.Controls.AgentEgressClosed = false
	if err := step(); err == nil {
		t.Fatal("closed without independent fencing of the paused agent")
	}
	fence.Controls.AgentEgressClosed = true
	if err := step(); err != nil {
		t.Fatalf("close: %v", err)
	}
	func() {
		probe, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		if err := agent.CheckTunnelDispatch(probe, tunnel, lease, *dispatched.Dispatch); err == nil || automatedTraffic.Load() != 0 {
			t.Fatal("paused agent regained write authority during closure")
		}
	}()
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
	ownerSelection := &db.RecoverySelection{Identities: []db.RecoveryIdentity{{UserID: owner, CredentialFingerprint: credentialFingerprint, PasswordVerifier: passwordVerifier}},
		Memberships: []db.RecoveryMembership{{WorkspaceID: ws, UserID: owner, Role: "owner"}}, RetainInstanceAdmins: []string{owner},
		Effects: []db.RecoveryEffect{{WorkspaceID: ws, DeliveryID: first.ID, AttemptID: first.AttemptID, Disposition: "applied"}}}
	fence.Selection = ownerSelection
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
	fence.Phase, fence.Batch = "reconcile-batch", 1
	ownerSelection.Memberships = append(ownerSelection.Memberships, reviewedGrants[:52]...)
	if err := step(); err != nil {
		t.Fatalf("first signed batch: %v", err)
	}
	fence.Phase, fence.Batch, fence.Selection = "reconcile", 2, nil
	if err := step(); err == nil {
		t.Fatal("finalization accepted an incomplete reviewed selection")
	}
	fence.Phase = "reconcile-batch"
	fence.Selection = &db.RecoverySelection{Memberships: reviewedGrants[52:53]}
	if err := step(); err != nil {
		t.Fatalf("second signed batch: %v", err)
	}
	// Each signed batch creates a real audit entry. Put both the final
	// effect decision and activation beyond the previous 200-record limit.
	extraGrants := reviewedGrants[53:]
	for i := range extraGrants {
		fence.Batch++
		fence.Selection = &db.RecoverySelection{Memberships: extraGrants[i : i+1]}
		if err := step(); err != nil {
			t.Fatalf("stage signed audit batch %d: %v", fence.Batch, err)
		}
	}
	fence.Phase, fence.Selection = "reconcile", nil
	if err := step(); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var members int
	if err := move.QueryRow(ctx, `SELECT count(*) FROM memberships WHERE workspace_id=$1`, ws).Scan(&members); err != nil || members != additionalMemberships+1 {
		t.Fatalf("reviewed memberships lost across finalized batches: %d, %v", members, err)
	}
	fence.Phase, fence.Batch, fence.Selection = "activate", 0, nil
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
	_, continuity, err := db.PrimaryContinuity(ctx, move)
	if err != nil {
		t.Fatal(err)
	}
	doc := db.PrimaryAuthority{Continuity: continuity, Phase: "active", Generation: fence.Generation, Schema: schema, Peer: peer, ClusterID: fence.ClusterID,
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

	resumedAgent := client.New(candidateAPI.BaseURL, "")
	if err := resumedAgent.CheckTunnelDispatch(ctx, tunnel, lease, *dispatched.Dispatch); err == nil || automatedTraffic.Load() != 0 {
		t.Fatal("cached dispatch retained authority or reached the receiver")
	}
	if _, err := resumedAgent.PollTunnel(ctx, tunnel, lease); err == nil {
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
		if p, err := db.ConnectRuntime(cctx, unknown.String(), 1, guard, nil, testutil.BaseConfig("").SecretKey); err == nil {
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
		if obsolete := fresh.Post("/auth/login", map[string]string{"email": "owner@example.com", "password": "correct horse battery"}).Want(401); obsolete.Map()["challenge"] != nil {
			t.Fatal("obsolete password established an MFA challenge")
		}
		challenge := fresh.Post("/auth/login", map[string]string{"email": "owner@example.com", "password": currentPassword}).Want(401).Str("challenge")
		fresh.Post("/auth/mfa/complete", map[string]any{"challenge": challenge, "code": recoveryCodes[0]}).Want(401)
		fresh.Post("/auth/mfa/complete", map[string]any{"challenge": challenge, "code": fixtureCode(t, mfaSecret, time.Now().Unix()/30+1)}).Want(200)
		checkProjection := func(reader *testutil.Client) {
			t.Helper()
			var detail api.DeliveryDetail
			reader.Get("/deliveries/" + first.ID).Want(200).JSON(&detail)
			if detail.Status != "succeeded" || len(detail.Attempts) != 1 || detail.Attempts[0].Status == "running" ||
				detail.Attempts[0].ResponseStatus != nil {
				t.Fatalf("reviewed effect projection was inconsistent: delivery=%s, attempts=%d", detail.Status, len(detail.Attempts))
			}
			if reader.Get("/deliveries/"+claims[1].ID).Want(200).Str("status") != "held" {
				t.Fatal("unclassified effect left hold")
			}
		}
		checkProjection(fresh)
		verifiedSession := fresh.HTTP.Jar.Cookies(mustCutoverURL(t, candidateAPI.BaseURL))
		candidateAPI.Stop()
		candidateAPI = testutil.Start(t, testutil.Options{DBURL: roleURL(candidate), Config: func(c *testutilConfig) { cfg(c); c.Role = "api" }})
		fresh = candidateAPI.NewClient()
		fresh.HTTP.Jar.SetCookies(mustCutoverURL(t, candidateAPI.BaseURL), verifiedSession)
		fresh.Workspace = ws
		checkProjection(fresh)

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
	if err := json.Unmarshal(operatorCommand("cutover-audit", "-generation", fence.Generation), &fromCLI); err != nil || len(fromCLI) != len(extraGrants)+7 {
		t.Fatal("operator command could not read the durable cutover audit")
	}
	last := fromCLI[len(fromCLI)-3:]
	if last[0].Action == "cutover.reconcile" {
		last[0], last[1] = last[1], last[0]
	}
	if last[0].Action != "cutover.effect.applied" || last[0].TargetID != first.ID ||
		last[1].Action != "cutover.reconcile" || last[2].Action != "cutover.activate" {
		t.Fatal("the completed effect, reconciliation and activation were absent from the end of the operator audit")
	}
	count := 0
	err = db.CutoverAudit(ctx, reopened, fence.Generation, func(db.CutoverAuditEntry) error { count++; return nil })
	if err != nil || count != len(extraGrants)+7 {
		t.Fatalf("installation audit did not survive tenant deletion and reconnect: %v, %d rows", err, count)
	}
}

func TestRecoveryStartupRefusesSameIdentityLogicalRewind(t *testing.T) {
	ctx := t.Context()
	target := testutil.NewDatabase(t)
	dir := t.TempDir()
	node := newFixture(t, testutil.Options{DBURL: target, Config: func(c *testutilConfig) {
		c.Role = "api"
		c.ContinuityDirectory = dir
	}})
	location := mustCutoverURL(t, target)
	schema := strings.Split(location.Query().Get("search_path"), ",")[0]
	token := node.c.Post("/tokens", map[string]any{"name": "before restore", "scopes": []string{"events:read"}}).Want(201)
	dst := node.destination("continuity receiver", newSink(t).URL, nil)
	ep, hook := node.endpoint(nil)
	node.route(ep, []string{dst}, nil)
	_, event := send(t, hook, `{"private":"continuity canary"}`, nil)
	node.c.WithToken(token.Str("secret")).Get("/events/" + event).Want(200)
	claims, err := node.env.App.Store.ClaimForDestination(ctx, dst, "continuity worker", 1, time.Minute)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim continuity fixture: %v", err)
	}
	restore := backupCutoverFixture(t, ctx, location, schema)
	if reserved, err := node.env.App.Store.ReserveDeliveryTransmission(ctx, &claims[0], "continuity worker", false); err != nil || !reserved {
		t.Fatalf("reserve intent absent from snapshot: %v", err)
	}
	node.c.Delete("/tokens/" + token.Str("id")).Want(204)
	node.env.Stop()
	cfg := testutil.BaseConfig(target)
	cfg.Role, cfg.ContinuityDirectory = "api", dir
	same, err := app.New(ctx, cfg, app.NewLogger(cfg), app.Options{RequireContinuity: true})
	if err != nil {
		t.Fatalf("restart on proven primary: %v", err)
	}
	same.Close()
	restore()
	admin := cutoverFixtureConn(t, ctx, target)
	defer admin.Close(ctx)
	var rewound bool
	if err := admin.QueryRow(ctx, `SELECT EXISTS(SELECT FROM api_tokens WHERE revoked_at IS NULL)
		AND EXISTS(SELECT FROM delivery_attempts WHERE id=$1 AND transmission_reserved_at IS NULL)`, claims[0].AttemptID).Scan(&rewound); err != nil || !rewound {
		t.Fatalf("logical rewind canaries absent: %v", err)
	}
	for _, stateDir := range []string{dir, t.TempDir()} {
		cfg.ContinuityDirectory = stateDir
		started, err := app.New(ctx, cfg, app.NewLogger(cfg), app.Options{RequireContinuity: true})
		if started != nil {
			started.Close()
		}
		if !errors.Is(err, db.ErrCutoverClosed) {
			t.Fatalf("same-identity rewind retained startup authority: %v", err)
		}
	}
}

func TestRecoveryStartupDataOnlyRewindFencesSurvivingRoles(t *testing.T) {
	for _, mode := range []string{"origin", "replica"} {
		t.Run(mode, func(t *testing.T) { testDataOnlyRewind(t, mode) })
	}
}

func testDataOnlyRewind(t *testing.T, mode string) {
	ctx := t.Context()
	target := testutil.NewDatabase(t)
	dir := t.TempDir()
	configure := func(c *testutilConfig) { c.ContinuityDirectory = dir }
	node := newFixture(t, testutil.Options{DBURL: target, Config: func(c *testutilConfig) {
		configure(c)
		c.Role = "api"
	}})
	admin := cutoverFixtureConn(t, ctx, target)
	defer admin.Close(ctx)
	token := node.c.Post("/tokens", map[string]any{"name": "data-only snapshot", "scopes": []string{"events:read"}}).Want(201)
	sink := newSink(t)
	dst := node.destination("paused receiver", sink.URL, nil)
	ep, hook := node.endpoint(nil)
	node.route(ep, []string{dst}, nil)
	_, event := send(t, hook, `{"private":"data-only canary"}`, nil)
	tokenClient := node.c.WithToken(token.Str("secret"))
	tokenClient.Get("/events/" + event).Want(200)

	// Save data without recreating any persistent table or index. A data-only
	// import can replay the marker value as well as the stale grant.
	const relations = `SELECT pg_postmaster_start_time()::text, current_database(), current_schema(),
		'api_tokens'::regclass::oid, pg_relation_filenode('api_tokens'::regclass),
		'deliveries'::regclass::oid, pg_relation_filenode('deliveries'::regclass),
		'delivery_attempts'::regclass::oid, pg_relation_filenode('delivery_attempts'::regclass)`
	identity := func() string {
		t.Helper()
		var got string
		if err := admin.QueryRow(ctx, "SELECT row_to_json(identity)::text FROM ("+relations+") AS identity(started,dbname,schema,token_oid,token_file,delivery_oid,delivery_file,attempt_oid,attempt_file)").Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	before := identity()
	tx, err := admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `CREATE TEMP TABLE saved_token AS SELECT id,revoked_at FROM api_tokens WHERE name='data-only snapshot';
		CREATE TEMP TABLE saved_delivery AS SELECT id,status,attempt_count FROM deliveries;
		CREATE TEMP TABLE saved_marker AS SELECT marker FROM installation_continuity`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	worker, claim, release := pauseContinuityWorker(t, node)
	pinned, err := worker.App.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Release()
	node.c.Delete("/tokens/" + token.Str("id")).Want(204)
	tokenClient.Get("/events/" + event).Want(401)
	assertStreamClosed := continuityStream(t, node, 5*time.Second)
	err = pgx.BeginFunc(ctx, admin, func(tx pgx.Tx) error {
		// Exercise the same data replay in origin and replica sessions. A
		// restore client can set session labels, but cannot grant itself authority.
		if _, err := tx.Exec(ctx, "SET LOCAL session_replication_role="+mode+"; SET LOCAL wrongendpoint.runtime='serving'; SET LOCAL wrongendpoint.encryption_rewrap='1'"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE api_tokens t SET revoked_at=s.revoked_at FROM saved_token s WHERE t.id=s.id;
			DELETE FROM delivery_attempts WHERE delivery_id IN (SELECT id FROM saved_delivery);
			UPDATE deliveries d SET status=s.status,attempt_count=s.attempt_count,lease_owner=NULL,lease_expires_at=NULL
			FROM saved_delivery s WHERE d.id=s.id`)
		if err != nil {
			return err
		}
		var marked bool
		if err := tx.QueryRow(ctx, `SELECT g.marker<>s.marker FROM installation_continuity g CROSS JOIN saved_marker s`).Scan(&marked); err != nil {
			return err
		}
		if !marked {
			return errors.New("partial data replay did not invalidate the database guard")
		}
		_, err = tx.Exec(ctx, `UPDATE installation_continuity SET marker=s.marker FROM saved_marker s`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if after := identity(); after != before {
		t.Fatal("data-only rewind unexpectedly changed database or relation identities")
	}
	var revived, forgotten bool
	if err := admin.QueryRow(ctx, `SELECT EXISTS(SELECT FROM api_tokens WHERE name='data-only snapshot' AND revoked_at IS NULL),
		NOT EXISTS(SELECT FROM delivery_attempts WHERE id=$1)`, claim.AttemptID).Scan(&revived, &forgotten); err != nil || !revived || !forgotten {
		t.Fatalf("data-only rewind failed to restore the old authority state: %v", err)
	}
	if err := node.env.App.Pool.Ping(ctx); !errors.Is(err, db.ErrCutoverClosed) {
		t.Fatalf("API checkout did not detect data-only rewind: %v", err)
	}
	// Check the same guarded transport while the original reservation is
	// paused and without relying on the attempt context being cancelled.
	if _, err := worker.App.Outbound.Do(ctx, outbound.Request{URL: sink.URL, Method: http.MethodPost, Timeout: time.Second}); err == nil {
		t.Fatal("closed worker could still use its ordinary outbound transport")
	}
	if _, err := pinned.Exec(ctx, "SELECT 1"); !errors.Is(err, db.ErrCutoverClosed) {
		t.Fatalf("an already checked-out database connection survived the rewind: %v", err)
	}
	pinned.Release()
	release()
	assertStreamClosed()
	worker.Stop()
	node.env.Stop()
	if sink.Count() != 0 {
		t.Fatalf("stale delivery reached the receiver %d times", sink.Count())
	}

	cfg := testutil.BaseConfig(target)
	cfg.Role, cfg.ContinuityDirectory = "api", dir
	restarted, err := app.New(ctx, cfg, app.NewLogger(cfg), app.Options{RequireContinuity: true})
	if restarted != nil {
		restarted.Close()
	}
	if !errors.Is(err, db.ErrCutoverClosed) {
		t.Fatalf("previous startup configuration regained authority after data-only rewind: %v", err)
	}
}

func pauseContinuityWorker(t *testing.T, node *fixture) (*testutil.Env, store.ClaimedDelivery, func()) {
	t.Helper()
	paused := make(chan store.ClaimedDelivery, 1)
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	worker := testutil.Start(t, testutil.Options{
		DBURL: node.env.DBURL, Config: func(c *testutilConfig) {
			c.ContinuityDirectory, c.Role = node.env.Cfg.ContinuityDirectory, "worker"
		},
		Engine: delivery.Config{AfterDeliveryReservation: func(_ context.Context, claimed *store.ClaimedDelivery) {
			paused <- *claimed
			<-resume
		}},
	})
	t.Cleanup(release)
	var claim store.ClaimedDelivery
	select {
	case claim = <-paused:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not reach its committed reservation")
	}
	return worker, claim, release
}

func continuityStream(t *testing.T, node *fixture, timeout time.Duration) func() {
	t.Helper()
	streamCtx, cancel := context.WithTimeout(t.Context(), timeout)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, node.env.BaseURL+"/api/v1/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-WrongEndpoint-Workspace", node.c.Workspace)
	stream, err := node.c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stream.Body.Close() })
	if stream.StatusCode != http.StatusOK {
		t.Fatalf("stream did not establish: %d", stream.StatusCode)
	}
	lines := bufio.NewReader(stream.Body)
	for range 3 {
		if _, err := lines.ReadString('\n'); err != nil {
			t.Fatalf("stream greeting: %v", err)
		}
	}
	return func() {
		t.Helper()
		if data, err := lines.ReadString('\n'); data != "" || err == nil || streamCtx.Err() != nil {
			t.Fatal("an established API stream survived the continuity loss")
		}
	}
}

func TestRecoveryStartupChangedPostmasterFencesSurvivingRoles(t *testing.T) {
	if os.Getenv("WE_M10_DOCKER_FENCE") != "1" {
		t.Skip("requires an allocated PostgreSQL container")
	}
	raw, container := os.Getenv("WE_TEST_DATABASE_URL"), os.Getenv("WE_FIXTURE_CONTAINER_ID")
	ownedCutoverPostgres(t, raw, container)
	target := testutil.NewDatabase(t)
	node := newFixture(t, testutil.Options{DBURL: target, DetachedRuntime: true, Config: func(c *testutilConfig) {
		c.Role = "api"
	}})
	ctx := t.Context()
	var original time.Time
	if err := node.env.App.Pool.QueryRow(ctx, "SELECT pg_postmaster_start_time()").Scan(&original); err != nil {
		t.Fatal(err)
	}
	sink := newSink(t)
	dst := node.destination("paused on the old primary", sink.URL, nil)
	ep, hook := node.endpoint(nil)
	node.route(ep, []string{dst}, nil)
	_, event := send(t, hook, `{"private":"old-primary effect"}`, nil)
	if event == "" {
		t.Fatal("capture did not enter the queue")
	}
	worker, _, release := pauseContinuityWorker(t, node)
	closedStream := continuityStream(t, node, 30*time.Second)

	node.env.App.Pool.Reset()
	if err := node.env.App.Pool.Ping(ctx); err != nil {
		t.Fatalf("same-primary reconnect was refused: %v", err)
	}
	dockerCutover(t, "stop", "-t", "5", container)
	stopped := true
	defer func() {
		if stopped {
			dockerCutover(t, "start", container)
		}
	}()
	probe, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	pingErr := node.env.App.Pool.Ping(probe)
	cancel()
	if pingErr == nil || errors.Is(pingErr, db.ErrCutoverClosed) {
		t.Fatalf("temporary disconnection did not leave the primary eligible for retry: %v", pingErr)
	}
	if err := worker.App.Outbound.Policy().CheckAuthority(); err != nil {
		t.Fatalf("a connection failure alone closed the shared authority: %v", err)
	}
	dockerCutover(t, "start", container)
	stopped = false

	testutil.Eventually(t, 12*time.Second, "same endpoint reports a new primary incarnation", func() bool {
		probe, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		c, err := pgx.Connect(probe, target)
		if err != nil {
			return false
		}
		defer c.Close(probe)
		var started time.Time
		var standby bool
		return c.QueryRow(probe, "SELECT pg_postmaster_start_time(),pg_is_in_recovery()").Scan(&started, &standby) == nil &&
			!standby && started.After(original)
	})
	testutil.Eventually(t, 5*time.Second, "the surviving pool rejects the new primary", func() bool {
		probe, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		return errors.Is(node.env.App.Pool.Ping(probe), db.ErrCutoverClosed)
	})
	if _, err := worker.App.Outbound.Do(ctx, outbound.Request{URL: sink.URL, Method: http.MethodPost, Timeout: time.Second}); err == nil {
		t.Fatal("a reserved send retained authority after observing the changed postmaster")
	}
	release()
	closedStream()
	worker.Stop()
	node.env.Stop()
	if sink.Count() != 0 {
		t.Fatalf("the old runtime sent %d requests after restart", sink.Count())
	}
}

func TestRecoveryStartupWriterRoleCannotBorrowServingProof(t *testing.T) {
	ctx := t.Context()
	target := testutil.NewDatabase(t)
	node := newFixture(t, testutil.Options{DBURL: target, DetachedRuntime: true, Config: func(c *testutilConfig) {
		c.Role = "api"
	}})
	grant := node.c.Post("/tokens", map[string]any{"name": "reviewed token", "scopes": []string{"events:read"}}).Want(201)
	node.c.Delete("/tokens/" + grant.Str("id")).Want(204)

	admin := cutoverFixtureConn(t, ctx, target)
	defer admin.Close(ctx)
	parsed := mustCutoverURL(t, target)
	schema := strings.Split(parsed.Query().Get("search_path"), ",")[0]
	role, password := "we_m10_restore_"+ids.Token(8), ids.Token(24)
	cutoverSQL(t, admin, "CREATE ROLE "+sqlRole(role)+" LOGIN PASSWORD '"+password+"'")
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn := cutoverFixtureConn(t, cleanup, target)
		defer conn.Close(cleanup)
		if _, err := conn.Exec(cleanup, "DROP OWNED BY "+sqlRole(role)+"; DROP ROLE "+sqlRole(role)); err != nil {
			t.Error(err)
		}
	})
	cutoverSQL(t, admin, "GRANT USAGE ON SCHEMA "+sqlRole(schema)+" TO "+sqlRole(role)+
		"; GRANT SELECT ON execution_cutover TO "+sqlRole(role)+
		"; GRANT SELECT,UPDATE ON api_tokens,workspaces,installation_continuity TO "+sqlRole(role))
	parsed.User = url.UserPassword(role, password)
	raw := cutoverFixtureConn(t, ctx, parsed.String())
	defer raw.Close(ctx)
	// Give the negative control even the genuine proof. Knowledge of the
	// application capability does not turn a restore login into a serving role.
	proof := node.env.App.Pool.Config().ConnConfig.RuntimeParams["wrongendpoint.serving_proof"]
	if proof == "" {
		t.Fatal("the serving fixture is missing its write proof")
	}
	if _, err := raw.Exec(ctx, `SELECT set_config('wrongendpoint.serving_proof',$1,false)`, proof); err != nil {
		t.Fatal("set up restore credential control")
	}
	if !errors.Is(db.CheckServingWriteAuthority(ctx, raw), db.ErrCutoverClosed) {
		t.Fatal("an unrelated authenticated writer inherited serving authority")
	}
	if _, err := raw.Exec(ctx, "UPDATE installation_continuity SET marker=gen_random_uuid()"); err == nil {
		t.Fatal("the restore role could directly change the installation witness")
	}
	if _, err := raw.Exec(ctx, `UPDATE api_tokens SET revoked_at=NULL WHERE id=$1`, grant.Str("id")); err != nil {
		t.Fatal(err)
	}
	if err := node.env.App.Pool.Ping(ctx); !errors.Is(err, db.ErrCutoverClosed) {
		t.Fatalf("restore role rewound a token without invalidating serving authority: %v", err)
	}
}
