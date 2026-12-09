package integration

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/bench/recovery"
	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/testutil"
	pgfixture "github.com/apet97/wrongendpoint/internal/testutil/fixture"
	"github.com/jackc/pgx/v5"
)

func dockerCutover(t *testing.T, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("Docker %s failed: %v: %s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

func ownedCutoverPostgres(t *testing.T, raw, id string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := pgfixture.Container(ctx, id, raw); err != nil {
		t.Fatal(err)
	}
	if err := pgfixture.DedicatedCluster(ctx, raw); err != nil {
		t.Fatal(err)
	}
}

func requireCutoverNetwork(t *testing.T, network, internal string) {
	t.Helper()
	if network == "" {
		t.Fatal("allocated Docker network required")
	}
	meta := dockerCutover(t, "network", "inspect", "--format", `{{index .Labels "org.wrongendpoint.fixture-owner"}} {{.Internal}}`, network)
	if meta != os.Getenv("WE_FIXTURE_OWNER")+" "+internal {
		t.Fatal("Docker network ownership or isolation mismatch")
	}
}

func startCutoverContainer(t *testing.T, network string, args ...string) string {
	t.Helper()
	base := []string{"run", "-d", "--pull=never", "--restart=no", "--network", network, "--label",
		"org.wrongendpoint.fixture-owner=" + os.Getenv("WE_FIXTURE_OWNER")}
	id := dockerCutover(t, append(base, args...)...)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if t.Failed() {
			if out, err := exec.CommandContext(ctx, "docker", "logs", "--tail", "12", id).CombinedOutput(); err == nil && len(out) > 0 {
				t.Logf("cutover container diagnostics: %s", out)
			}
		}
		if out, err := exec.CommandContext(ctx, "docker", "rm", "-f", id).CombinedOutput(); err != nil {
			t.Errorf("remove cutover container: %v: %s", err, out)
		}
	})
	return id
}

func cutoverContainerIP(t *testing.T, id, network string) string {
	t.Helper()
	return dockerCutover(t, "inspect", "--format", `{{(index .NetworkSettings.Networks "`+network+`").IPAddress}}`, id)
}

type cutoverRoles struct {
	uri, schema string
	passwords   map[string]string
}

func (r cutoverRoles) url(user, peer string) string {
	u, _ := url.Parse(r.uri)
	if user != "" {
		u.User = url.UserPassword(user, r.passwords[user])
	}
	if peer != "" {
		u.Host = peer
	}
	return u.String()
}

func sqlRole(s string) string { return pgx.Identifier{s}.Sanitize() }

func cutoverSQL(t *testing.T, c *pgx.Conn, query string, args ...any) {
	t.Helper()
	if _, err := c.Exec(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func newCutoverRoles(t *testing.T, migrator string, extra ...string) cutoverRoles {
	t.Helper()
	raw := testutil.NewDatabase(t)
	u, _ := url.Parse(raw)
	r := cutoverRoles{uri: raw, schema: strings.Split(u.Query().Get("search_path"), ",")[0], passwords: make(map[string]string)}
	admin := cutoverFixtureConn(t, t.Context(), raw)
	defer admin.Close(context.Background())
	for _, login := range append([]string{migrator}, extra...) {
		password := ids.Token(24)
		cutoverSQL(t, admin, "CREATE ROLE "+sqlRole(login)+" LOGIN PASSWORD '"+password+"'")
		r.passwords[login] = password
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c := cutoverFixtureConn(t, ctx, raw)
		defer c.Close(ctx)
		for _, login := range append([]string{migrator}, extra...) {
			name := sqlRole(login)
			if _, err := c.Exec(ctx, "REASSIGN OWNED BY "+name+" TO CURRENT_USER; DROP OWNED BY "+name+"; DROP ROLE "+name); err != nil {
				t.Error(err)
			}
		}
	})
	cutoverSQL(t, admin, "ALTER SCHEMA "+sqlRole(r.schema)+" OWNER TO "+sqlRole(migrator)+
		"; GRANT pg_read_all_stats TO "+sqlRole(migrator)+
		"; GRANT EXECUTE ON FUNCTION pg_control_system() TO "+sqlRole(migrator))
	return r
}

func grantCutoverRuntime(t *testing.T, c *pgx.Conn, schema, role string, protected bool) {
	t.Helper()
	s, u := sqlRole(schema), sqlRole(role)
	cutoverSQL(t, c, "GRANT USAGE ON SCHEMA "+s+" TO "+u+
		"; GRANT SELECT,INSERT,UPDATE,DELETE ON ALL TABLES IN SCHEMA "+s+" TO "+u+
		"; GRANT USAGE,SELECT ON ALL SEQUENCES IN SCHEMA "+s+" TO "+u)
	if protected {
		cutoverSQL(t, c, "REVOKE INSERT,UPDATE,DELETE ON execution_cutover,encryption_state,encryption_key_history FROM "+u)
	}
}

func cutoverPrimary(t *testing.T, c *pgx.Conn, f *db.Fence) time.Time {
	t.Helper()
	var started time.Time
	err := c.QueryRow(t.Context(), `SELECT p.system_identifier::text,left(pg_walfile_name(pg_current_wal_lsn()),8),
		d.oid,pg_postmaster_start_time() FROM pg_control_system() p CROSS JOIN pg_database d WHERE d.datname=current_database()`).
		Scan(&f.ClusterID, &f.Timeline, &f.DatabaseOID, &started)
	if err != nil {
		t.Fatal(err)
	}
	return started
}

var observedCutoverControls = db.FenceControls{AgentEgressClosed: true, IngressClosed: true, EgressClosed: true, BaselineRestartDisabled: true, OutstandingSendsClassified: true}

// The receiver and TCP probes run outside the API/worker namespace. The
// receiver holds its response after recording the legacy transmission.
const cutoverReceiverJS = `
const http = require('node:http');
let held;
const effects = [];
http.createServer((req, res) => {
  if (req.url === '/release') { if (held) held.end('{}'); return res.end('{}'); }
  if (req.url === '/ledger') return res.end(JSON.stringify(effects));
  if (req.url === '/ready') return res.end('{}');
  effects.push(req.headers['x-wrongendpoint-delivery-id'] || 'unexpected');
  held = res;
}).listen(8081, '0.0.0.0');
`

func TestQuiescedForwardUpgradeAndRollbackFence(t *testing.T) {
	if os.Getenv("WE_M10_DOCKER_FENCE") != "1" {
		t.Skip("requires the allocated historical binary and Docker fence")
	}
	ctx := t.Context()
	raw := os.Getenv("WE_TEST_DATABASE_URL")
	pg := os.Getenv("WE_FIXTURE_CONTAINER_ID")
	bridge, isolated := os.Getenv("WE_FIXTURE_PG_NETWORK"), os.Getenv("WE_FIXTURE_FENCE_NETWORK")
	ownedCutoverPostgres(t, raw, pg)
	requireCutoverNetwork(t, bridge, "false")
	requireCutoverNetwork(t, isolated, "true")
	linux := os.Getenv("WE_BASELINE_LINUX_SERVER")
	if info, err := os.Stat(linux); err != nil || !info.Mode().IsRegular() {
		t.Fatal("allocated Linux baseline binary required")
	}
	pgInternal, err := url.Parse(os.Getenv("WE_FIXTURE_PRIMARY_INTERNAL_URL"))
	if err != nil || pgInternal.Port() != "5432" || pgInternal.Path != "/"+os.Getenv("WE_FIXTURE_DATABASE") {
		t.Fatal("allocated internal primary binding required")
	}
	if ip := cutoverContainerIP(t, pg, bridge); ip == "" {
		t.Fatal("verified primary missing from its allocated network")
	}
	pgInternal.Host = cutoverContainerIP(t, pg, bridge) + ":5432"

	migrator, baseline, candidate, rollback := "m10_m_"+ids.Token(8), "m10_b_"+ids.Token(8), "m10_c_"+ids.Token(8), "m10_r_"+ids.Token(8)
	roles := newCutoverRoles(t, migrator, baseline, candidate, rollback)
	setup := ids.Token(20)
	hostPort := os.Getenv("WE_FIXTURE_API_PORT")
	if p, err := strconv.Atoi(hostPort); err != nil || p < 1024 || p > 65535 {
		t.Fatal("allocated ingress port required")
	}
	base := "http://127.0.0.1:" + hostPort
	const baselineKey = "chaos-only-key-not-for-prod-0001"
	run := func(network, role, database, published string) string {
		args := []string{"--mount", "type=bind,source=" + linux + ",target=/we-baseline,readonly", "--entrypoint", "/we-baseline"}
		if published != "" {
			args = append(args, "-p", published)
		}
		for _, env := range recovery.ServerEnv(database, base, "8081", setup) {
			if !strings.HasPrefix(env, "WE_OUTBOUND_ALLOW_HOSTS=") {
				args = append(args, "-e", env)
			}
		}
		args = append(args, "-e", "WE_ROLE="+role, "-e", "WE_LISTEN_ADDR=:8080", "-e", "WE_DESTINATION_VERIFICATION=off",
			"postgres:18.6", "serve")
		return startCutoverContainer(t, network, args...)
	}
	move := cutoverFixtureConn(t, ctx, roles.url(migrator, ""))
	defer move.Close(context.Background())
	// Initialize the old schema with the historical binary before giving the
	// old service roles DML access. The migrator will own it throughout.
	init := exec.CommandContext(ctx, os.Getenv("WE_BASELINE_SERVER"), "migrate")
	init.Env = recovery.ServerEnv(roles.url(migrator, ""), base, "8081", setup)
	if out, err := init.CombinedOutput(); err != nil {
		t.Fatalf("initialize historical schema: %v: %s", err, out)
	}
	for _, role := range []string{baseline, rollback} {
		grantCutoverRuntime(t, move, roles.schema, role, false)
		// The historical binary always runs CREATE TABLE IF NOT EXISTS at
		// startup, even with a complete migration ledger.
		cutoverSQL(t, move, "GRANT CREATE ON SCHEMA "+sqlRole(roles.schema)+" TO "+sqlRole(role))
	}
	api := run(bridge, "api", roles.url(baseline, pgInternal.Host), "127.0.0.1:"+hostPort+":8080")
	jar, _ := cookiejar.New(nil)
	httpClient := &http.Client{Jar: jar, Timeout: 700 * time.Millisecond}
	var ws string
	req := func(method, endpoint string, body any, token string) (int, map[string]any) {
		var data []byte
		if body != nil {
			data, _ = json.Marshal(body)
		}
		request, _ := http.NewRequestWithContext(ctx, method, base+endpoint, bytes.NewReader(data))
		request.Header.Set("Content-Type", "application/json")
		if ws != "" {
			request.Header.Set("X-WrongEndpoint-Workspace", ws)
		}
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := httpClient.Do(request)
		if err != nil {
			return 0, nil
		}
		defer resp.Body.Close()
		var decoded map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&decoded)
		return resp.StatusCode, decoded
	}
	testutil.Eventually(t, 12*time.Second, "historical API serving on the published port", func() bool {
		status, _ := req("GET", "/readyz", nil, "")
		return status == 200
	})
	must := func(endpoint string, body any, expected int) map[string]any {
		t.Helper()
		status, out := req("POST", "/api/v1"+endpoint, body, "")
		if status != expected {
			t.Fatalf("historical %s status %d, expected %d", endpoint, status, expected)
		}
		return out
	}
	me := must("/auth/setup", map[string]string{"setup_token": setup, "email": "owner@example.com", "name": "Owner",
		"password": "correct horse battery", "workspace_name": "Fence"}, 200)
	ws = me["workspaces"].([]any)[0].(map[string]any)["id"].(string)
	token := must("/tokens", map[string]any{"name": "old reader", "scopes": []string{"events:read", "workspace:read"}}, 201)["secret"].(string)
	receiver := startCutoverContainer(t, bridge, "--entrypoint", "node", "mcr.microsoft.com/playwright:v1.65.2-noble", "-e", cutoverReceiverJS)
	receiverIP := cutoverContainerIP(t, receiver, bridge)
	node := func(script string) string { return dockerCutover(t, "exec", receiver, "node", "-e", script) }
	var received []string
	count := func() int {
		raw := node(`fetch('http://127.0.0.1:8081/ledger').then(r=>r.text()).then(console.log)`)
		if err := json.Unmarshal([]byte(raw), &received); err != nil {
			t.Fatal("invalid independent receiver ledger")
		}
		return len(received)
	}
	endpoint := must("/endpoints", map[string]string{"name": "historical hook"}, 201)
	destination := must("/destinations", map[string]any{"name": "fenced receiver", "url": "http://" + receiverIP + ":8081", "timeout_ms": 60000}, 201)
	must("/routes", map[string]any{"name": "historical routing", "endpoint_id": endpoint["id"], "destination_ids": []any{destination["id"]}}, 201)
	hook := mustCutoverURL(t, endpoint["url"].(string))
	_, event := send(t, base+hook.RequestURI(), `{"protected":"baseline-canary"}`, nil)
	if event == "" {
		t.Fatal("historical API did not capture an event")
	}
	path := "/api/v1/events/" + event
	if status, _ := req("GET", path, nil, token); status != 200 {
		t.Fatalf("historical protected read positive control: %d", status)
	}
	// Preserve the actual baseline credentials, protected event and pending
	// work so the rollback process has meaningful authority to fence.
	restore := backupCutoverFixture(t, ctx, mustCutoverURL(t, roles.uri), roles.schema)
	worker := run(bridge, "worker", roles.url(baseline, pgInternal.Host), "")
	testutil.Eventually(t, 12*time.Second, "old worker claims and physically sends", func() bool { return count() == 1 })
	deliveryID := received[0]
	var state string
	if err := move.QueryRow(ctx, "SELECT status FROM deliveries WHERE id=$1", deliveryID).Scan(&state); err != nil || state != "running" {
		t.Fatalf("receiver must hold a live claim: %q %v", state, err)
	}
	dockerCutover(t, "pause", worker)
	oldIP := cutoverContainerIP(t, api, bridge)
	probe := func(ip string, port int) string {
		return node(`const net=require('node:net');const c=net.connect(` + strconv.Itoa(port) + `,` + strconv.Quote(ip) + `);
			c.setTimeout(350);c.once('connect',()=>{console.log('connected'); c.destroy()});
			c.once('timeout',()=>{console.log('closed');c.destroy()});c.once('error',()=>console.log('closed'))`)
	}
	if probe(oldIP, 8080) != "connected" {
		t.Fatal("independent ingress positive control failed")
	}

	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := db.Fence{Phase: "close", Controls: observedCutoverControls, Generation: ids.New(), Schema: roles.schema, Migrator: migrator,
		BaselineRoles: []string{baseline}, RuntimeRoles: []string{candidate}, ExpiresAt: time.Now().Add(5 * time.Minute)}
	cutoverPrimary(t, move, &f)
	step := func() error {
		return db.ApplyCutover(ctx, move, signedM10(t, key, f), pub, []byte(baselineKey))
	}
	if err := step(); err == nil {
		t.Fatal("cutover accepted unrevoked credentials and live baseline sessions")
	}
	candidatePool, err := db.Connect(ctx, roles.url(migrator, ""), 1)
	if err != nil {
		t.Fatal(err)
	}
	_, migrateErr := db.Migrate(ctx, candidatePool, nil)
	candidatePool.Close()
	var version int
	if err := move.QueryRow(ctx, "SELECT max(version) FROM schema_migrations").Scan(&version); err != nil ||
		version != 14 || !errors.Is(migrateErr, db.ErrCutoverClosed) {
		t.Fatalf("ordinary upgrade changed the real baseline ledger: %d, %v, %v", version, err, migrateErr)
	}
	oldConn := cutoverFixtureConn(t, ctx, roles.url(baseline, ""))
	defer oldConn.Close(context.Background())
	admin := cutoverFixtureConn(t, ctx, roles.uri)
	defer admin.Close(context.Background())
	cutoverSQL(t, admin, "ALTER ROLE "+sqlRole(baseline)+" NOLOGIN PASSWORD NULL")
	admin.Close(ctx)
	if err := step(); err == nil {
		t.Fatal("cutover accepted established baseline database sessions")
	}
	for _, id := range []string{api, worker} {
		if dockerCutover(t, "inspect", "--format", "{{.HostConfig.RestartPolicy.Name}}", id) != "no" {
			t.Fatal("baseline role can restart")
		}
		dockerCutover(t, "network", "connect", isolated, id)
		dockerCutover(t, "network", "disconnect", "-f", bridge, id)
	}
	if probe(oldIP, 8080) != "closed" {
		t.Fatal("old protected ingress remains routable")
	}
	admin = cutoverFixtureConn(t, ctx, roles.uri)
	cutoverSQL(t, admin, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname=current_database() AND usename=$1`, baseline)
	admin.Close(ctx)
	if _, err := oldConn.Exec(ctx, "SELECT 1 FROM events"); err == nil {
		t.Fatal("old API connection could still read")
	}
	f.Controls.EgressClosed = false
	if err := step(); err == nil {
		t.Fatal("accepted an unconfirmed egress fence")
	}
	f.Controls = observedCutoverControls
	if err := step(); err != nil {
		t.Fatalf("verified close: %v", err)
	}
	f.Phase = "migrate"
	if err := step(); err != nil {
		t.Fatalf("verified migration: %v", err)
	}
	dockerCutover(t, "unpause", worker)
	node(`fetch('http://127.0.0.1:8081/release')`)
	f.Phase = "activate"
	grantCutoverRuntime(t, move, roles.schema, candidate, true)
	if err := step(); err != nil {
		t.Fatalf("verified activation: %v", err)
	}
	if probe(oldIP, 8080) != "closed" {
		t.Fatal("activation reopened baseline ingress")
	}
	if status, _ := req("GET", path, nil, token); status == 200 {
		t.Fatal("old ingress served the protected resource after activation")
	}
	authorityPath := forwardAuthority(t, move, roles.uri, f, key)
	cfg := func(c *testutilConfig) {
		c.CutoverGeneration, c.PrimaryAuthorityFile, c.PrimaryAuthorityKey = f.Generation, authorityPath, pub
		c.SecretKey = []byte(baselineKey)
	}
	current := testutil.Start(t, testutil.Options{DBURL: roles.url(candidate, ""), Config: cfg})
	c := current.NewClient().WithToken(token)
	c.Workspace = ws
	c.Get("/events/" + event).Want(200)
	c.Get("/correlation/" + event).Want(200)
	var held bool
	if err := move.QueryRow(ctx, `SELECT d.status='running' AND h.settled_at IS NULL FROM deliveries d
		JOIN delivery_upgrade_holds h ON h.delivery_id=d.id WHERE d.id=$1`, deliveryID).Scan(&held); err != nil || !held || count() != 1 {
		t.Fatalf("resumed baseline process sent or settled its old-format claim: held=%v, %v", held, err)
	}
	current.Stop()
	dockerCutover(t, "stop", "-t", "1", api, worker)
	move.Close(ctx)
	if err := pgfixture.CheckApplicationURL(ctx, roles.uri); err != nil {
		t.Fatal(err)
	}
	admin = cutoverFixtureConn(t, ctx, roles.uri)
	schema := sqlRole(roles.schema)
	marker := "we-fixture:" + os.Getenv("WE_FIXTURE_OWNER") + ":" + roles.schema
	cutoverSQL(t, admin, "DROP SCHEMA "+schema+" CASCADE; CREATE SCHEMA "+schema+" AUTHORIZATION "+sqlRole(migrator)+
		"; COMMENT ON SCHEMA "+schema+" IS '"+strings.ReplaceAll(marker, "'", "''")+"'")
	admin.Close(ctx)
	restore()
	rollbackACL := cutoverFixtureConn(t, ctx, roles.url(migrator, ""))
	cutoverSQL(t, rollbackACL, "GRANT USAGE,CREATE ON SCHEMA "+schema+" TO "+sqlRole(rollback))
	rollbackACL.Close(ctx)
	dockerCutover(t, "network", "connect", isolated, pg)
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := exec.CommandContext(cctx, "docker", "network", "disconnect", isolated, pg).Run(); err != nil {
			t.Error("detach the allocated primary from the fence network")
		}
	})
	rollbackIP := cutoverContainerIP(t, pg, isolated)
	reverted := run(isolated, "all", roles.url(rollback, rollbackIP+":5432"), "")
	internalProbe := func(path, token string) string {
		return dockerCutover(t, "exec", reverted, "perl", "-MIO::Socket::INET", "-e",
			`my $c=IO::Socket::INET->new(PeerAddr=>"127.0.0.1:8080",Timeout=>1) or exit;
			print $c "GET $ARGV[0] HTTP/1.0\r\nHost: localhost\r\nAuthorization: Bearer $ARGV[1]\r\nX-WrongEndpoint-Workspace: $ARGV[2]\r\n\r\n"; print scalar <$c>;`, path, token, ws)
	}
	testutil.Eventually(t, 12*time.Second, "historical rollback actually reads its matching protected data inside the fence", func() bool {
		return strings.Contains(internalProbe(path, token), " 200 ")
	})
	if dockerCutover(t, "inspect", "--format", "{{len .NetworkSettings.Networks}} {{.HostConfig.RestartPolicy.Name}} {{len .HostConfig.PortBindings}}", reverted) != "1 no 0" {
		t.Fatal("rollback listener is exposed outside the internal network")
	}
	if ip := cutoverContainerIP(t, reverted, isolated); ip == "" || probe(ip, 8080) != "closed" || count() != 1 {
		t.Fatal("old protected ingress or outbound receiver escaped the rollback fence")
	}
	if result := dockerCutover(t, "exec", reverted, "perl", "-MIO::Socket::INET", "-e",
		`print IO::Socket::INET->new(PeerAddr=>$ARGV[0],Timeout=>1) ? "connected" : "closed";`, receiverIP+":8081"); result != "closed" {
		t.Fatal("rollback process could reach the independent receiver")
	}
	t.Log("historical API, paused worker, protected read, one real effect, held claim, candidate access, and isolated historical rollback verified")
}

func mustCutoverURL(t *testing.T, input string) *url.URL {
	t.Helper()
	u, err := url.Parse(input)
	if err != nil {
		t.Fatal("invalid cutover fixture URL")
	}
	return u
}
