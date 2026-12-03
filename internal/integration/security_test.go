package integration

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/wrongendpoint/wrongendpoint/internal/testutil"
)

func TestOutboundPolicyOnDestinations(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Outbound.Mode = "strict" }})
	for _, u := range []string{
		"http://127.0.0.1/hook", "http://localhost/hook", "http://[::1]/hook", "http://10.0.0.8/hook", "http://192.168.1.1/",
		"http://169.254.169.254/latest/meta-data/", "http://[::ffff:169.254.169.254]/", "http://[64:ff9b::a9fe:a9fe]/", "http://0.0.0.0/",
		"https://example.com:8443/", "ftp://example.com/x", "https://user:pw@example.com/", "file:///etc/passwd", "http://metadata.google.internal.:22/",
	} {
		resp := f.c.Post("/destinations", map[string]any{"name": "bad", "url": u})
		if resp.Status != 422 {
			t.Errorf("%s: status %d, want 422 (%s)", u, resp.Status, resp.Raw)
		}
	}
	ok := f.c.Post("/destinations", map[string]any{"name": "public", "url": "https://203.0.114.10/hook"}).Want(201).Str("id")
	// Changing a destination to a forbidden URL is refused as well.
	f.c.Patch("/destinations/"+ok, map[string]any{"url": "http://127.0.0.1:8080/"}).Want(422)
	// Server-side test requests go through the same policy.
	f.c.Post("/test-cases", map[string]any{"name": "t", "target": map[string]any{"type": "destination", "id": ok}, "request": map[string]any{"method": "GET"}, "assertions": []any{}}).Want(201)
}

// The policy is enforced when the connection is made, whatever is stored: a destination
// that was saved under a permissive policy (or whose DNS name now points elsewhere) is
// blocked at delivery time and nothing reaches the forbidden address.
func TestOutboundPolicyEnforcedAtDeliveryTime(t *testing.T) {
	dbURL := testutil.NewDatabase(t)
	sink := newSink(t)
	port := sink.URL[strings.LastIndex(sink.URL, ":")+1:]

	permissive := testutil.Start(t, testutil.Options{DBURL: dbURL, Config: func(c *testutilConfig) { c.Role = "api" }})
	c := permissive.Setup()
	f := &fixture{t: t, env: permissive, c: c}
	epID, epURL := f.endpoint(nil)
	byName := f.destination("by name", "http://localhost:"+port+"/internal", nil)
	byIP := f.destination("by ip", sink.URL+"/internal", nil)
	f.route(epID, []string{byName, byIP}, nil)
	_, eventID := send(t, epURL, `{"secret":"internal"}`, nil)
	permissive.Stop()

	var p int
	fmt.Sscanf(port, "%d", &p) //nolint:errcheck
	strict := testutil.Start(t, testutil.Options{DBURL: dbURL, Config: func(c *testutilConfig) {
		c.Outbound.Mode = "trusted"
		c.Outbound.DenyCIDRs = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}
	}})
	c2 := strict.NewClient()
	c2.Post("/auth/login", map[string]any{"email": "owner@example.com", "password": "correct horse battery"}).Want(200)
	c2.Workspace = c.Workspace
	f2 := &fixture{t: t, env: strict, c: c2}
	dead := f2.waitDeliveries("&event_id="+eventID, "dead", 2, 15*time.Second)
	for _, d := range dead {
		if d["last_error_kind"] != "blocked" || d["attempt_count"] != float64(1) {
			t.Errorf("delivery must be blocked permanently on the first attempt: %v", d)
		}
		att := c2.Get("/deliveries/" + d["id"].(string)).Want(200).Map()["attempts"].([]any)[0].(map[string]any)
		if !strings.Contains(att["error_message"].(string), "outbound policy") {
			t.Errorf("attempt error: %v", att["error_message"])
		}
	}
	if sink.Count() != 0 {
		t.Fatalf("a blocked destination received %d requests", sink.Count())
	}
}

func TestDestinationOwnershipVerification(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.DestinationVerification = "required" }})
	sink := newSink(t)
	epID, epURL := f.endpoint(nil)
	d := f.c.Post("/destinations", map[string]any{"name": "mine", "url": sink.URL + "/hook", "retry_policy": fastRetry(2)}).Want(201).Map()
	id, code := d["id"].(string), d["verification_code"].(string)
	if d["verified"] != false || !strings.HasPrefix(code, "we-verify-") {
		t.Fatalf("new destination must be unverified: %v", d)
	}
	f.route(epID, []string{id}, nil)
	// Unverified: not routed, not replayable, not testable.
	_, e1 := send(t, epURL, `{}`, nil)
	if ev := f.c.Get("/events/" + e1).Want(200).Map(); ev["route_count"] != float64(0) {
		t.Fatalf("events must not be routed to an unverified destination: %v", ev["route_count"])
	}
	f.c.Post("/replays", map[string]any{"event_ids": []string{e1}, "target": "destination", "destination_id": id}).Want(409)
	f.c.Post("/destinations/"+id+"/test", nil).Want(409)

	// An echo service does not pass: the code is never sent to the destination.
	sink.Handle = func(_ int, r received) (int, string, time.Duration) {
		return 200, string(r.Body) + r.Header.Get("User-Agent"), 0
	}
	if v := f.c.Post("/destinations/"+id+"/verify", nil).Want(200).Map(); v["verified"] != false {
		t.Fatalf("an echo endpoint must not verify: %v", v)
	}
	for _, r := range sink.Requests() {
		if strings.Contains(string(r.Body), code) || strings.Contains(fmt.Sprint(r.Header), code) || strings.Contains(r.Path, code) {
			t.Fatal("the verification code was sent to the destination")
		}
	}
	// The owner returns the code: verified.
	sink.Handle = func(_ int, r received) (int, string, time.Duration) {
		if r.Header.Get("X-Wrongendpoint-Verification-Request") == "1" {
			return 200, `{"verification":"` + code + `"}`, 0
		}
		return 200, "ok", 0
	}
	if v := f.c.Post("/destinations/"+id+"/verify", nil).Want(200).Map(); v["verified"] != true || v["method"] != "challenge" {
		t.Fatalf("verification: %v", v)
	}
	_, e2 := send(t, epURL, `{}`, nil)
	f.waitDeliveries("&event_id="+e2, "succeeded", 1, 10*time.Second)
	f.c.Post("/destinations/"+id+"/test", nil).Want(200)
	// Changing the host resets verification; changing only the path does not.
	if d := f.c.Patch("/destinations/"+id, map[string]any{"url": sink.URL + "/other"}).Want(200).Map(); d["verified"] != true {
		t.Fatal("same host must stay verified")
	}
	other := newSink(t)
	if d := f.c.Patch("/destinations/"+id, map[string]any{"url": other.URL + "/hook"}).Want(200).Map(); d["verified"] != false {
		t.Fatal("a new host must be verified again")
	}
	// Alternative: well-known file.
	other.Handle = func(_ int, r received) (int, string, time.Duration) {
		if r.Path == "/.well-known/wrongendpoint-verification" {
			return 200, code, 0
		}
		return 404, "", 0
	}
	if v := f.c.Post("/destinations/"+id+"/verify", nil).Want(200).Map(); v["verified"] != true || v["method"] != "well_known" {
		t.Fatalf("well-known verification: %v", v)
	}
}

func TestOperationalEndpointsAndHostSeparation(t *testing.T) {
	env := testutil.Start(t, testutil.Options{Config: func(c *testutilConfig) {
		c.MetricsToken = "metrics-secret"
		u, _ := url.Parse("http://ingest.localhost:" + c.BaseURL.Port())
		c.IngestBaseURL = u
	}})
	c := env.Setup()
	f := &fixture{t: t, env: env, c: c}
	_, epURL := f.endpoint(nil)
	if !strings.HasPrefix(epURL, "http://ingest.localhost:") {
		t.Fatalf("ingest URLs must use the ingest origin: %s", epURL)
	}
	get := func(path, host string, headers map[string]string) (int, string) {
		req, _ := http.NewRequest("GET", env.BaseURL+path, nil)
		if host != "" {
			req.Host = host
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		buf := make([]byte, 1<<16)
		n, _ := resp.Body.Read(buf)
		return resp.StatusCode, string(buf[:n])
	}
	ingestHost := "ingest.localhost:" + env.Cfg.BaseURL.Port()
	token := epURL[strings.LastIndex(epURL, "/")+1:]
	// The application origin does not serve ingest paths, and the ingest origin serves nothing else.
	if s, _ := get("/in/"+token, "", nil); s != 404 {
		t.Errorf("ingest path on the application origin: %d", s)
	}
	if s, _ := get("/in/"+token, ingestHost, nil); s != 200 {
		t.Errorf("ingest path on the ingest origin: %d", s)
	}
	if s, _ := get("/api/v1/instance", ingestHost, nil); s != 404 {
		t.Errorf("API on the ingest origin: %d", s)
	}
	if s, _ := get("/", ingestHost, nil); s != 404 {
		t.Errorf("application on the ingest origin: %d", s)
	}
	// Health and metrics.
	if s, body := get("/healthz", "", nil); s != 200 || !strings.Contains(body, "ok") {
		t.Errorf("healthz: %d", s)
	}
	if s, _ := get("/readyz", ingestHost, nil); s != 200 {
		t.Errorf("readyz: %d", s)
	}
	if s, _ := get("/metrics", "", nil); s != 401 {
		t.Errorf("metrics without token: %d", s)
	}
	s, body := get("/metrics", "", map[string]string{"Authorization": "Bearer metrics-secret"})
	if s != 200 || !strings.Contains(body, "wrongendpoint_ingest_requests_total") {
		t.Errorf("metrics: %d", s)
	}
	// Metric labels are low-cardinality: no workspace, endpoint or token values.
	if strings.Contains(body, c.Workspace) || strings.Contains(body, token) {
		t.Error("metrics expose tenant identifiers")
	}
}

func TestClientAddressAndProxyTrust(t *testing.T) {
	spoof := func(trusted bool) string {
		env := testutil.Start(t, testutil.Options{Config: func(c *testutilConfig) {
			if trusted {
				c.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
			}
		}})
		f := &fixture{t: t, env: env, c: env.Setup()}
		_, epURL := f.endpoint(nil)
		_, e := send(t, epURL, `{}`, map[string]string{"X-Forwarded-For": "203.0.113.50, 198.51.100.7"})
		return f.c.Get("/events/" + e).Want(200).Map()["remote_addr"].(string)
	}
	if got := spoof(false); got != "127.0.0.1" {
		t.Errorf("X-Forwarded-For must be ignored without a trusted proxy, got %s", got)
	}
	if got := spoof(true); got != "198.51.100.7" {
		t.Errorf("with a trusted proxy the right-most untrusted address is the client, got %s", got)
	}
}

func TestDemoMode(t *testing.T) {
	env := testutil.Start(t, testutil.Options{Config: func(c *testutilConfig) {
		c.Demo = true
		c.ApplyDemoPolicy()
	}})
	c := env.NewClient()
	me := c.Post("/auth/demo", nil).Want(200).Map()
	ws := me["workspaces"].([]any)[0].(map[string]any)
	c.Workspace = ws["id"].(string)
	if me["user"].(map[string]any)["is_demo"] != true || ws["is_demo"] != true || ws["role"] != "member" || ws["max_events"] != float64(500) || ws["expires_at"] == nil {
		t.Fatalf("demo workspace: %v", ws)
	}
	// Synthetic data is present and deliveries flow to the built-in sink only.
	if n := len(c.Get("/endpoints").Want(200).Items()); n != 3 {
		t.Fatalf("demo endpoints: %d", n)
	}
	events := c.Get("/events?limit=200").Want(200).Items()
	statuses := map[string]int{}
	for _, e := range events {
		statuses[e["verification_status"].(string)]++
		if e["origin"] != "demo" {
			t.Fatalf("demo events must be marked synthetic: %v", e["origin"])
		}
	}
	if statuses["valid"] == 0 || statuses["invalid"] == 0 || statuses["expired"] == 0 || statuses["none"] == 0 {
		t.Fatalf("demo data should show every verification outcome: %v", statuses)
	}
	f := &fixture{t: t, env: env, c: c}
	f.waitDeliveries("", "succeeded", 2, 20*time.Second)
	f.waitDeliveries("", "dead", 1, 30*time.Second)
	for _, d := range c.Get("/destinations").Want(200).Items() {
		if !strings.HasPrefix(d["url"].(string), env.BaseURL+"/demo/sink/") {
			t.Fatalf("demo destination outside the sink: %v", d["url"])
		}
	}
	// Forwarding anywhere else is impossible; administration and export are closed.
	for _, u := range []string{"https://example.com/hook", "http://127.0.0.1:9/x", "https://attacker.example/collect", env.BaseURL + "/api/v1/instance",
		env.BaseURL + "/demo/sink/../../api/v1/instance", env.BaseURL + "/demo/sink/%2e%2e/x", env.BaseURL + "/in/abc", "http://localhost:" + env.Cfg.BaseURL.Port() + "/demo/sink/ok"} {
		c.Post("/destinations", map[string]any{"name": "x", "url": u}).Want(422)
	}
	c.Post("/destinations", map[string]any{"name": "sink", "url": env.BaseURL + "/demo/sink/ok"}).Want(201)
	c.Get("/export").Want(403)
	c.Patch("/workspace", map[string]any{"name": "x"}).Want(403)
	c.Post("/workspace/invitations", map[string]any{"email": "a@example.com", "role": "member"}).Want(403)
	c.Post("/workspaces", map[string]any{"name": "more"}).Want(403)
	c.Patch("/auth/me", map[string]any{"name": "x"}).Want(403)
	// Demo accounts cannot be used to sign in with a password.
	c.Post("/auth/login", map[string]any{"email": me["user"].(map[string]any)["email"], "password": "!"}).Want(401)
	// Two visitors get separate workspaces.
	c2 := env.NewClient()
	me2 := c2.Post("/auth/demo", nil).Want(200).Map()
	if me2["workspaces"].([]any)[0].(map[string]any)["id"] == c.Workspace {
		t.Fatal("demo sessions must be isolated from each other")
	}
	c2.Workspace = c.Workspace
	c2.Get("/events").Want(404)
	// Expired demo workspaces are removed by housekeeping.
	ctx := context.Background()
	env.App.Pool.Exec(ctx, `UPDATE workspaces SET expires_at = now() - interval '1 minute' WHERE id = $1`, c.Workspace) //nolint:errcheck
	if err := env.App.Janitor.Once(ctx); err != nil {
		t.Fatal(err)
	}
	c.Get("/events").Want(404)
}

// TestWorkerProcessKilledMidDelivery kills a real worker process with SIGKILL while a
// delivery is in flight and checks that another worker recovers the delivery.
func TestWorkerProcessKilledMidDelivery(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the server binary")
	}
	bin := filepath.Join(t.TempDir(), "wrongendpoint-server")
	build := exec.Command("go", "build", "-o", bin, "../../cmd/wrongendpoint-server")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	dbURL := testutil.NewDatabase(t)
	api := testutil.Start(t, testutil.Options{DBURL: dbURL, Config: func(c *testutilConfig) { c.Role = "api" }})
	f := &fixture{t: t, env: api, c: api.Setup()}

	sink := newSink(t)
	inFlight := make(chan struct{}, 1)
	sink.Handle = func(n int, _ received) (int, string, time.Duration) {
		if n == 1 {
			inFlight <- struct{}{}
			return 200, "processed, but the worker will never know", 3 * time.Second
		}
		return 200, "ok", 0
	}
	epID, epURL := f.endpoint(nil)
	f.route(epID, []string{f.destination("d", sink.URL, map[string]any{"timeout_ms": 5000, "retry_policy": fastRetry(3)})}, nil)
	_, eventID := send(t, epURL, `{"must":"arrive"}`, nil)

	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	worker := exec.Command(bin, "serve")
	worker.Env = append(os.Environ(), "WE_ROLE=worker", "WE_DATABASE_URL="+dbURL, "WE_SECRET_KEY=KioqKioqKioqKioqKioqKioqKioqKioqKioqKioqKio=",
		"WE_OUTBOUND_MODE=trusted", "WE_LEASE_MARGIN_SECONDS=1", "WE_WORKER_POLL_INTERVAL_MS=100", "WE_LISTEN_ADDR="+addr, "WE_LOG_LEVEL=warn")
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	defer worker.Process.Kill() //nolint:errcheck
	select {
	case <-inFlight:
	case <-time.After(20 * time.Second):
		t.Fatal("the worker process did not pick up the delivery")
	}
	if err := worker.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	worker.Wait() //nolint:errcheck
	if d := f.deliveries("&event_id=" + eventID)[0]; d["status"] != "running" {
		t.Fatalf("after the kill the delivery is still leased to the dead worker, got %v", d["status"])
	}

	// A new worker starts; the lease (5 s timeout + 1 s margin) expires and the delivery is recovered.
	testutil.Start(t, testutil.Options{DBURL: dbURL, Config: func(c *testutilConfig) { c.Role = "worker" }})
	done := f.waitDeliveries("&event_id="+eventID, "succeeded", 1, 30*time.Second)[0]
	attempts := f.c.Get("/deliveries/" + done["id"].(string)).Want(200).Map()["attempts"].([]any)
	if len(attempts) != 2 || attempts[0].(map[string]any)["status"] != "lost" || attempts[1].(map[string]any)["status"] != "succeeded" {
		t.Fatalf("attempts after recovery: %v", attempts)
	}
	if attempts[0].(map[string]any)["worker_id"] == attempts[1].(map[string]any)["worker_id"] {
		t.Fatal("the recovery must have been done by a different worker")
	}
	reqs := sink.Requests()
	if len(reqs) != 2 || reqs[0].DeliveryID != reqs[1].DeliveryID {
		t.Fatalf("the destination sees the delivery twice with the same id: %+v", reqs)
	}
}
