package integration

import (
	"bufio"
	"context"
	"os/exec"

	"crypto/ed25519"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/app"
	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/jackc/pgx/v5"
)

func TestLivePromotionFence(t *testing.T) {
	if os.Getenv("WE_M10_DOCKER_LIVE") != "1" {
		t.Skip("requires an allocated primary and physical streaming standby")
	}
	ctx := t.Context()
	primary, standby := os.Getenv("WE_TEST_DATABASE_URL"), os.Getenv("WE_FIXTURE_REPLICA_URL")
	primaryID, standbyID := os.Getenv("WE_FIXTURE_CONTAINER_ID"), os.Getenv("WE_FIXTURE_REPLICA_CONTAINER_ID")
	if primaryID == standbyID || primary == standby {
		t.Fatal("separate allocated peers required")
	}
	ownedCutoverPostgres(t, primary, primaryID)
	t.Setenv("WE_FIXTURE_CONTAINER_ID", standbyID)
	ownedCutoverPostgres(t, standby, standbyID)
	t.Setenv("WE_FIXTURE_CONTAINER_ID", primaryID)
	standbyPeer := mustCutoverURL(t, standby).Host
	primaryPeer := mustCutoverURL(t, primary).Host

	migrator, retired, previous, candidate := "m10_m_"+ids.Token(8), "m10_b_"+ids.Token(8), "m10_p_"+ids.Token(8), "m10_c_"+ids.Token(8)
	roles := newCutoverRoles(t, migrator, retired, previous, candidate)
	primaryAdmin := cutoverFixtureConn(t, ctx, roles.uri)
	defer primaryAdmin.Close(context.Background())
	replica := cutoverFixtureConn(t, ctx, standby)
	defer replica.Close(context.Background())
	pool, err := db.Connect(ctx, roles.url(migrator, ""), 1)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Migrate(ctx, pool, testutil.BaseConfig("").SecretKey)
	pool.Close()
	if err != nil {
		t.Fatal(err)
	}
	move := cutoverFixtureConn(t, ctx, roles.url(migrator, ""))
	defer move.Close(context.Background())
	cutoverSQL(t, primaryAdmin, "ALTER ROLE "+sqlRole(retired)+" NOLOGIN PASSWORD NULL")
	primaryAdmin.Close(ctx)
	for _, r := range []string{previous, candidate} {
		grantCutoverRuntime(t, move, roles.schema, r, true)
	}
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := db.Fence{Phase: "close", Controls: observedCutoverControls, Generation: ids.New(), Schema: roles.schema, Migrator: migrator,
		BaselineRoles: []string{retired}, RuntimeRoles: []string{previous}, ExpiresAt: time.Now().Add(5 * time.Minute)}
	initialStart := cutoverPrimary(t, move, &f)
	initialTimeline := f.Timeline
	apply := func(c *pgx.Conn, phase string) {
		t.Helper()
		f.Phase = phase
		if err := db.ApplyCutover(ctx, c, signedM10(t, key, f), pub, testutil.BaseConfig("").SecretKey); err != nil {
			t.Fatalf("cutover %s: %v", phase, err)
		}
	}
	apply(move, "close")
	apply(move, "migrate")
	apply(move, "activate")
	path := filepath.Join(t.TempDir(), "primary-authority.json")
	write := func(doc db.PrimaryAuthority) {
		t.Helper()
		tmp := path + ".next"
		if err := os.WriteFile(tmp, signedM10(t, key, doc), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, path); err != nil {
			t.Fatal(err)
		}
	}
	authority := func(q *pgx.Conn, peer string, started time.Time) db.PrimaryAuthority {
		_, continuity, err := db.PrimaryContinuity(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		return db.PrimaryAuthority{Continuity: continuity, Phase: "active", Generation: f.Generation, Schema: roles.schema, Peer: peer,
			ClusterID: f.ClusterID, Timeline: f.Timeline, DatabaseOID: f.DatabaseOID, PostmasterStarted: started, ExpiresAt: f.ExpiresAt}
	}
	doc := authority(move, primaryPeer, initialStart)
	write(doc)
	configure := func(generation, role string) func(*testutilConfig) {
		return func(c *testutilConfig) {
			c.CutoverGeneration, c.Role = generation, role
			c.PrimaryAuthorityFile, c.PrimaryAuthorityKey = path, pub
		}
	}
	previousGeneration := f.Generation
	apiNode := connectorTestWithOptions(t, testutil.Options{DBURL: roles.url(previous, ""), Config: configure(previousGeneration, "api")})
	ws := apiNode.c.Workspace
	owner := apiNode.c.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"].(string)
	grant := apiNode.c.Post("/tokens", map[string]any{"name": "will be revoked", "scopes": []string{"events:read"}}).Want(201)
	token := grant.Str("secret")
	sink := newSink(t)
	destination := apiNode.destination("independently observed receiver", sink.URL, nil)
	endpoint, hook := apiNode.endpoint(nil)
	apiNode.route(endpoint, []string{destination}, nil)
	_, event := send(t, hook, `{"protected":"physical-promotion-canary"}`, nil)
	_, unknown := send(t, hook, `{"protected":"unknown-promotion-effect"}`, nil)
	if event == "" || unknown == "" {
		t.Fatal("old primary did not durably accept the captures")
	}
	oldClient := apiNode.c.WithToken(token)
	oldClient.Workspace = ws
	oldClient.Get("/events/" + event).Want(200)
	claims, err := apiNode.env.App.Store.ClaimForDestination(ctx, destination, "observed-worker", 2, time.Minute)
	if err != nil || len(claims) != 2 {
		t.Fatalf("prepare independently observed claim: %v", err)
	}
	first := &claims[0]
	binding := apiNode.binding("http.post", sink.URL+"/paused-effect")
	apiNode.c.Post("/connectors", apiNode.proof(binding)).Want(201)
	mapping := mappingProfile(apiNode.fixture, "Promotion receiver input", "{'payload': body.effect}", "")
	workflow := createWorkflow(apiNode.fixture, connectorStep(binding, mapping))
	paused, release := make(chan store.ClaimedDelivery, 1), make(chan struct{})
	var once sync.Once
	resume := func() { once.Do(func() { close(release) }) }
	workerCfg := configure(previousGeneration, "worker")
	worker := testutil.Start(t, testutil.Options{DBURL: roles.url(previous, ""), Config: func(c *testutilConfig) {
		workerCfg(c)
		c.DestinationAttestationKey = apiNode.env.Cfg.DestinationAttestationKey
	}, Engine: delivery.Config{AfterAutomationReservation: func(_ context.Context, c *store.ClaimedDelivery) {
		paused <- *c
		// Keep this role alive even when its background context is cancelled.
		<-release
	}}})
	defer resume()
	apiNode.env.App.Pool.Reset()
	if err := apiNode.env.App.Pool.Ping(ctx); err != nil {
		t.Fatalf("authorized same-primary reconnect: %v", err)
	}
	suspect, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer suspect.Close()
	if p, err := db.ConnectRuntime(ctx, roles.url(previous, suspect.Addr().String()), 1, apiNode.env.App.Fence, nil, testutil.BaseConfig("").SecretKey); err == nil {
		p.Close()
		t.Fatal("unannounced database peer admitted")
	}
	_ = suspect.(*net.TCPListener).SetDeadline(time.Now().Add(40 * time.Millisecond))
	if c, err := suspect.Accept(); err == nil {
		c.Close()
		t.Fatal("unapproved peer received a connection")
	}

	oldPool := apiNode.env.App.Pool
	oldConn, err := oldPool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer oldConn.Release()

	credentialFingerprint, err := db.RecoveryCredentialFingerprint(ctx, move, owner, "")
	if err != nil {
		t.Fatal(err)
	}
	// Stop replication at an independently verified flush position. This
	// standby retains the token and claim, but cannot receive later writes.
	var lsn string
	if err := move.QueryRow(ctx, "SELECT pg_current_wal_flush_lsn()::text").Scan(&lsn); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, 15*time.Second, "baseline WAL replayed on the physical standby", func() bool {
		var ok bool
		return replica.QueryRow(ctx, "SELECT pg_is_in_recovery() AND pg_last_wal_replay_lsn()>=$1::pg_lsn", lsn).Scan(&ok) == nil && ok
	})
	cutoverSQL(t, replica, "ALTER SYSTEM SET primary_conninfo='host=127.0.0.1 port=1 connect_timeout=1'")
	cutoverSQL(t, replica, "SELECT pg_reload_conf()")
	testutil.Eventually(t, 15*time.Second, "physical WAL receiver disconnected", func() bool {
		var n int
		return move.QueryRow(ctx, "SELECT count(*) FROM pg_stat_replication").Scan(&n) == nil && n == 0
	})
	if reserved, err := apiNode.env.App.Store.ReserveDeliveryTransmission(ctx, first, "observed-worker", false); err != nil || !reserved {
		t.Fatalf("commit an intent excluded from standby: %v", err)
	}
	response, err := apiNode.env.App.Outbound.Do(ctx, outbound.Request{Method: http.MethodPost, URL: sink.URL,
		Headers: [][2]string{{"X-Wrongendpoint-Delivery-Id", first.ID}}, Body: []byte("physical promotion receiver receipt")})
	if err != nil || response.Status != 200 || sink.PerDelivery()[first.ID] != 1 {
		t.Fatalf("failed independent receiver observation: %v", err)
	}
	run := runWorkflow(apiNode.fixture, apiNode.c, workflow, "paused-before-promotion", map[string]any{"effect": "never sent"})
	var pausedClaim store.ClaimedDelivery
	select {
	case pausedClaim = <-paused:
	case <-time.After(10 * time.Second):
		var status string
		if err := move.QueryRow(ctx, "SELECT status FROM workflow_runs WHERE id=$1", run.ID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		t.Fatalf("worker did not stop after committing an intent (workflow status %s)", status)
	}
	apiNode.c.Delete("/tokens/" + grant.Str("id")).Want(204)
	oldClient.Get("/events/" + event).Want(401)

	streamCtx, stopStream := context.WithTimeout(ctx, 45*time.Second)
	defer stopStream()
	req, _ := http.NewRequestWithContext(streamCtx, http.MethodGet, apiNode.env.BaseURL+"/api/v1/stream", nil)
	req.Header.Set("X-WrongEndpoint-Workspace", ws)
	stream, err := apiNode.c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	if stream.StatusCode != 200 {
		t.Fatalf("surviving stream could not establish: %d", stream.StatusCode)
	}
	lines := bufio.NewReader(stream.Body)
	for range 3 {
		if _, err := lines.ReadString('\n'); err != nil {
			t.Fatal(err)
		}
	}

	// Fence live external authority before promotion. Independent probes
	// stay on the old listener until both new roles have come up.
	oldCookies := apiNode.c.HTTP.Jar.Cookies(mustCutoverURL(t, apiNode.env.BaseURL))
	if len(oldCookies) == 0 {
		t.Fatal("no pre-fence session for the ingress probe")
	}
	doc.Phase = "closed"
	write(doc)
	probeCtx, stopProbe := context.WithCancel(ctx)
	defer stopProbe()
	var reads, probes atomic.Int32
	probeDone := make(chan struct{})
	go func() {
		defer close(probeDone)
		httpProbe := &http.Client{Timeout: 300 * time.Millisecond}
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for i := 0; ; i++ {
			req, _ := http.NewRequestWithContext(probeCtx, http.MethodGet, apiNode.env.BaseURL+"/api/v1/events/"+event, nil)
			if i%2 == 0 {
				req.Header.Set("Authorization", "Bearer "+token)
			} else {
				for _, cookie := range oldCookies {
					req.AddCookie(cookie)
				}
			}
			req.Header.Set("X-WrongEndpoint-Workspace", ws)
			if resp, err := httpProbe.Do(req); err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode == 200 {
					reads.Add(1)
				}
			}
			probes.Add(1)
			select {
			case <-probeCtx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	testutil.Eventually(t, 3*time.Second, "both surviving roles noticed external withdrawal", func() bool {
		return errors.Is(apiNode.env.App.Fence.Check(), db.ErrCutoverClosed) && errors.Is(worker.App.Fence.Check(), db.ErrCutoverClosed)
	})
	if data, err := io.ReadAll(lines); (err != nil && !errors.Is(err, io.ErrUnexpectedEOF)) || len(data) != 0 || streamCtx.Err() != nil {
		t.Fatalf("stale stream emitted bytes or remained open: %d bytes, %v", len(data), err)
	}

	ownedCutoverPostgres(t, primary, primaryID)
	dockerCutover(t, "pause", primaryID)
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := exec.CommandContext(cctx, "docker", "unpause", primaryID).Run(); err != nil {
			t.Error(err)
		}
	})
	var promoted bool
	if err := replica.QueryRow(ctx, "SELECT pg_promote(true,30)").Scan(&promoted); err != nil || !promoted {
		t.Fatalf("promote physical standby: %v", err)
	}
	replica.Close(ctx)
	newRoleURL := func(role string) string { return roles.url(role, standbyPeer) }
	recovered := cutoverFixtureConn(t, ctx, newRoleURL(migrator))
	defer recovered.Close(context.Background())
	var omissions bool
	if err := recovered.QueryRow(ctx, `SELECT (SELECT revoked_at IS NULL FROM api_tokens WHERE workspace_id=$2 LIMIT 1)
		AND (SELECT transmission_reserved_at IS NULL FROM delivery_attempts WHERE id=$1)
		AND NOT EXISTS (SELECT FROM delivery_attempts WHERE id=$3)`, first.AttemptID, ws, pausedClaim.AttemptID).Scan(&omissions); err != nil || !omissions {
		t.Fatalf("promoted WAL did not omit the actual revocation and intents: %v", err)
	}
	oldStartup := testutil.BaseConfig(newRoleURL(previous))
	configure(previousGeneration, "api")(oldStartup)
	if node, err := app.New(ctx, oldStartup, app.NewLogger(oldStartup), app.Options{}); err == nil {
		node.Close()
		t.Fatal("promoted standby allowed the older runtime to self-authorize")
	}

	promotedAdmin := cutoverFixtureConn(t, ctx, newRoleURL(""))
	cutoverSQL(t, promotedAdmin, "ALTER ROLE "+sqlRole(previous)+" NOLOGIN PASSWORD NULL")
	promotedAdmin.Close(ctx)
	f.Generation, f.Recovery = ids.New(), true
	f.BaselineRoles, f.RuntimeRoles = []string{retired, previous}, []string{candidate}
	started := cutoverPrimary(t, recovered, &f)
	if f.Timeline == initialTimeline {
		t.Fatal("physical promotion did not advance the WAL timeline")
	}
	apply(recovered, "close")
	apply(recovered, "migrate")
	f.Selection = &db.RecoverySelection{Identities: []db.RecoveryIdentity{{UserID: owner, CredentialFingerprint: credentialFingerprint}}, Memberships: []db.RecoveryMembership{{WorkspaceID: ws, UserID: owner, Role: "owner"}},
		RetainInstanceAdmins: []string{owner}, Effects: []db.RecoveryEffect{
			{WorkspaceID: ws, DeliveryID: first.ID, AttemptID: first.AttemptID, Disposition: "applied"},
		}}
	apply(recovered, "reconcile")
	f.Selection = nil
	apply(recovered, "activate")
	write(authority(recovered, standbyPeer, started))
	opts := func(role string) testutil.Options {
		base := configure(f.Generation, role)
		return testutil.Options{DBURL: newRoleURL(candidate), Config: func(c *testutilConfig) {
			base(c)
			c.DestinationAttestationKey = apiNode.env.Cfg.DestinationAttestationKey
		}}
	}
	newAPI := testutil.Start(t, opts("api"))
	newWorker := testutil.Start(t, opts("worker"))
	resume()
	worker.Stop()
	if _, err := oldConn.Exec(ctx, "SELECT 1 FROM events"); err == nil {
		t.Fatal("surviving pool disclosed event data")
	}
	oldConn.Release()
	apiNode.env.Stop()
	stopProbe()
	<-probeDone
	if reads.Load() != 0 || probes.Load() < 2 || sink.Count() != 1 || sink.PerDelivery()[first.ID] != 1 {
		t.Fatalf("physical cutover probes=%d stale reads=%d receiver effects=%d", probes.Load(), reads.Load(), sink.Count())
	}
	newAPI.NewClient().WithToken(token).Get("/events/" + event).Want(401)
	stale := newAPI.NewClient()
	stale.Workspace = ws
	stale.HTTP.Jar.SetCookies(mustCutoverURL(t, newAPI.BaseURL), oldCookies)
	stale.Get("/events/" + event).Want(401)
	fresh := newAPI.NewClient()
	fresh.Workspace = ws
	fresh.Post("/auth/login", map[string]string{"email": "owner@example.com", "password": "correct horse battery"}).Want(200)
	fresh.Get("/events/" + event).Want(200)
	var held, revoked bool
	if err := recovered.QueryRow(ctx, `SELECT EXISTS(SELECT FROM delivery_upgrade_holds WHERE delivery_id=$1 AND settled_at IS NULL),
		(SELECT revoked_at IS NOT NULL FROM connector_bindings WHERE id=$2)`, claims[1].ID, binding.ID).Scan(&held, &revoked); err != nil || !held || !revoked {
		t.Fatalf("unknown effect or binding regained authority: %v", err)
	}
	if newWorker.App.Fence.Check() != nil || newAPI.App.Fence.Check() != nil {
		t.Fatal("candidate did not observe the signed generation")
	}
	count := 0
	err = db.CutoverAudit(ctx, recovered, f.Generation, func(db.CutoverAuditEntry) error { count++; return nil })
	if err != nil || count != 5 {
		t.Fatalf("promoted database lacks installation cutover audit: %d, %v", count, err)
	}
	t.Logf("physical WAL timeline %s to %s, %d denied ingress probes, one independently observed effect", initialTimeline, f.Timeline, probes.Load())
}
