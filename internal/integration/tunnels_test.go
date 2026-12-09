package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/cli"
	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/apet97/wrongendpoint/pkg/client"
)

func tunnelBinding(f *fixture, tunnel, name, action, source, target string, headers ...string) api.TunnelConsent {
	f.t.Helper()
	if headers == nil {
		headers = []string{}
	}
	row := f.c.Post("/tunnels/"+tunnel+"/bindings", map[string]any{
		"name": name, "action": action, "source_id": source, "local_url": target, "method": "POST", "allowed_headers": headers,
	}).Want(201)
	return api.TunnelConsent{ID: row.Str("id"), SourceID: source, LocalURL: target, Method: "POST", Action: action, AllowedHeaders: headers}
}

func tunnelStart(c *testutil.Client, tunnel string, b api.TunnelConsent, key, event string) *testutil.Resp {
	cc := *c
	cc.Headers = map[string]string{"Idempotency-Key": key}
	body := map[string]string{}
	if event != "" {
		body["event_id"] = event
	}
	return cc.Post("/tunnels/"+tunnel+"/bindings/"+b.ID+"/"+b.Action, body)
}

func setupTunnel(t *testing.T, o testutil.Options) (*fixture, string, string) {
	t.Helper()
	f := newFixture(t, o)
	tunnel := f.c.Post("/tunnels", map[string]string{"name": "Development agent"}).Want(201).Str("id")
	enroll := f.c.Post("/tunnels/"+tunnel+"/enrollment", nil).Want(200).Str("token")
	return f, tunnel, enroll
}

func tunnelAgentError(t *testing.T, err error, status int) {
	t.Helper()
	var apiErr *client.Error
	if !errors.As(err, &apiErr) || apiErr.Status != status {
		t.Fatalf("wanted HTTP %d, received %v", status, err)
	}
}

func TestNamedTunnelCompetingSessionsAndRevocation(t *testing.T) {
	f, id, enroll := setupTunnel(t, testutil.Options{})
	ep, hook := f.endpoint(nil)
	sink := newSink(t)
	b := tunnelBinding(f, id, "Receives captures", "mirror", ep, sink.URL+"/mirror")
	c1 := client.New(f.env.BaseURL, "")
	replica := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "api" }})
	c2 := client.New(replica.BaseURL, "")
	agents := []*client.Client{c1, c2}
	leases := make([]api.TunnelLease, 2)
	requests := []api.TunnelConnect{client.NewTunnelConnect([]api.TunnelConsent{b}, 0, true), client.NewTunnelConnect([]api.TunnelConsent{b}, 0, true)}
	errs := make([]error, 2)
	var group sync.WaitGroup
	for i, c := range agents {
		group.Add(1)
		go func() {
			defer group.Done()
			leases[i], errs[i] = c.ConnectTunnelRequest(t.Context(), id, enroll, requests[i])
		}()
	}
	group.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	older, newer := 0, 1
	if leases[older].Generation > leases[newer].Generation {
		older, newer = newer, older
	}
	if leases[older].Generation+1 != leases[newer].Generation {
		t.Fatal("competing replicas did not issue distinct fenced generations")
	}
	_, err := agents[older].PollTunnel(t.Context(), id, leases[older])
	tunnelAgentError(t, err, 401)
	_, err = agents[older].ConnectTunnelRequest(t.Context(), id, enroll, requests[older])
	tunnelAgentError(t, err, 401)
	_, err = c1.ConnectTunnel(t.Context(), id, enroll, []api.TunnelConsent{b})
	tunnelAgentError(t, err, 409)
	_, err = c1.OpenTunnel(t.Context(), id, enroll, []api.TunnelConsent{b}, leases[newer].Generation, false)
	tunnelAgentError(t, err, 409)
	if _, err := agents[newer].PollTunnel(t.Context(), id, leases[newer]); err != nil {
		t.Fatal(err)
	}

	_, event := send(t, hook, `{"dispatch":true}`, nil)
	job := tunnelStart(f.c, id, b, "only-once", event).Want(201).Str("id")
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT reject_tunnel_dispatch CHECK (action<>'tunnel.dispatch') NOT VALID`)
	_, err = agents[newer].PollTunnel(t.Context(), id, leases[newer])
	tunnelAgentError(t, err, 503)
	if countRows(f, `SELECT count(*) FROM delivery_attempts WHERE transmission_reserved_at IS NOT NULL`) != 0 {
		t.Fatal("audit failure left a reserved transmission")
	}
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT reject_tunnel_dispatch`)
	poll, err := agents[newer].PollTunnel(t.Context(), id, leases[newer])
	if err != nil || poll.Dispatch == nil || poll.Dispatch.JobID != job {
		t.Fatalf("missing current transmission: %v", err)
	}
	_, err = c1.OpenTunnel(t.Context(), id, enroll, []api.TunnelConsent{b}, 0, true)
	tunnelAgentError(t, err, 409)
	f.c.Delete("/tunnels/" + id + "/enrollment").Want(409)
	f.c.Delete("/tunnels/" + id + "/jobs/" + job).Want(404)
	result := api.TunnelResult{AttemptID: poll.Dispatch.AttemptID, Generation: leases[older].Generation, Outcome: "denied"}
	tunnelAgentError(t, c1.ReportTunnel(t.Context(), id, leases[older], job, result), 401)
	result.Generation = leases[newer].Generation
	if err := agents[newer].ReportTunnel(t.Context(), id, leases[newer], job, result); err != nil {
		t.Fatal(err)
	}
	f.c.Delete("/tunnels/" + id + "/enrollment").Want(204)
	_, err = agents[newer].PollTunnel(t.Context(), id, leases[newer])
	tunnelAgentError(t, err, 401)
	_, err = c1.ConnectTunnel(t.Context(), id, enroll, []api.TunnelConsent{b})
	tunnelAgentError(t, err, 401)
	if sink.Count() != 0 {
		t.Fatal("fencing test reached the receiver")
	}
}

func TestNamedTunnelCLIRecoversCommittedConnectResponses(t *testing.T) {
	f, id, enroll := setupTunnel(t, testutil.Options{})
	ep, ingress := f.endpoint(nil)
	sink := newSink(t)
	b := tunnelBinding(f, id, "CLI service", "mirror", ep, sink.URL+"/mirror")
	manifest, _ := json.Marshal([]api.TunnelConsent{b})
	file := filepath.Join(t.TempDir(), "consent.json")
	if err := os.WriteFile(file, manifest, 0600); err != nil {
		t.Fatal(err)
	}
	target, _ := url.Parse(f.env.BaseURL)
	proxy := httputil.NewSingleHostReverseProxy(target)
	direct := proxy.Director
	proxy.Director = func(r *http.Request) {
		direct(r)
		r.Host = target.Host
	}
	var connects atomic.Int32
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/connect") {
			proxy.ServeHTTP(w, r)
			return
		}
		response := httptest.NewRecorder()
		proxy.ServeHTTP(response, r)
		if response.Code == http.StatusOK {
			switch connects.Add(1) {
			case 1, 3:
				panic(http.ErrAbortHandler) // drop the connection after commit
			}
		}
		w.Header().Set("Content-Type", response.Header().Get("Content-Type"))
		w.WriteHeader(response.Code)
		_, _ = w.Write(response.Body.Bytes())
	}))
	defer relay.Close()
	t.Setenv("WRONGENDPOINT_TUNNEL_ENROLLMENT", enroll)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan int, 1)
	go func() {
		done <- cli.Run(ctx, []string{"--url", relay.URL, "listen", "--tunnel", id, "--bindings", file}, strings.NewReader(""), io.Discard, io.Discard)
	}()
	queue := func(key string) {
		_, event := send(t, ingress, "{}", nil)
		tunnelStart(f.c, id, b, key, event).Want(201)
	}
	queue("initial")
	testutil.Eventually(t, 10*time.Second, "initial lost response recovered", func() bool {
		return countRows(f, `SELECT count(*) FROM deliveries WHERE trigger='tunnel' AND status='succeeded'`) == 1
	})
	sqlExec(f, `UPDATE named_tunnels SET expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, id)
	queue("expired")
	testutil.Eventually(t, 10*time.Second, "expiry reconnect lost response recovered", func() bool {
		return countRows(f, `SELECT count(*) FROM deliveries WHERE trigger='tunnel' AND status='succeeded'`) == 2
	})
	stop()
	if code := <-done; code != 0 {
		t.Fatalf("CLI exited with code %d", code)
	}
	if connects.Load() != 4 || sink.Count() != 2 || countRows(f, `SELECT generation FROM named_tunnels WHERE id=$1`, id) != 3 ||
		countRows(f, `SELECT count(*) FROM audit_log WHERE action='tunnel.connect'`) != 2 {
		t.Fatal("connect retries changed the generation, duplicated audit entries, or resent a job")
	}
}

func TestAgentBindingSavedExecutionMirrorAndExport(t *testing.T) {
	f, id, enroll := setupTunnel(t, testutil.Options{})
	one, two := newSink(t), newSink(t)
	ep, hook := f.endpoint(map[string]any{"redaction": map[string]any{"json_fields": []string{"password"}}})
	savedURL := one.URL + "/saved"
	tc := f.c.Post("/test-cases", map[string]any{"name": "Local test", "target": map[string]string{"type": "url", "url": savedURL},
		"request":    map[string]string{"method": "POST", "body": `{"case":"saved"}`},
		"assertions": []map[string]string{{"type": "status", "value": "200"}},
	}).Want(201).Str("id")
	execute := tunnelBinding(f, id, "Saved service", "execute", tc, savedURL)
	mirror := tunnelBinding(f, id, "Mirror service", "mirror", ep, two.URL+"/mirror", "X-Approved")
	_, event := send(t, hook, `{"password":"canary","ok":true}`, map[string]string{"Authorization": "Bearer canary", "Content-Type": "application/json", "X-Approved": "retained", "X-Unapproved": "lost", "Forwarded": "for=198.51.100.24", "X-Forwarded-User": "admin", "X-HTTP-Method-Override": "DELETE"})
	denied := f.c.Post("/tokens", map[string]any{"name": "Despite action", "scopes": []string{"tunnels:mirror"}}).Want(201).Str("secret")
	tunnelStart(f.c.WithToken(denied), id, mirror, "missing-scope", event).Want(403)

	agent := client.New(f.env.BaseURL, "")
	changed := execute
	changed.LocalURL = two.URL + "/changed"
	_, err := agent.ConnectTunnel(t.Context(), id, enroll, []api.TunnelConsent{changed})
	tunnelAgentError(t, err, 409)
	_, otherHook := f.endpoint(map[string]any{"name": "Other endpoint"})
	_, otherEvent := send(t, otherHook, "other", nil)
	tunnelStart(f.c, id, mirror, "unbound", otherEvent).Want(409)
	tunnelStart(f.c, id, mirror, "cancel", event).Want(201)
	cancelled := tunnelStart(f.c, id, mirror, "cancel", event).Want(201).Str("id")
	f.c.Delete("/tunnels/" + id + "/jobs/" + cancelled).Want(204)

	tunnelStart(f.c, id, execute, "edited", "").Want(201)
	f.c.Patch("/test-cases/"+tc, map[string]any{"request": map[string]string{"method": "POST", "body": `{"case":"updated"}`}}).Want(200)
	tunnelStart(f.c, id, execute, "stale", "").Want(409)
	old := execute
	execute = tunnelBinding(f, id, "Reviewed saved service", "execute", tc, savedURL)
	tunnelStart(f.c, id, execute, "approved", "").Want(201)
	tunnelStart(f.c, id, mirror, "mirror", event).Want(201)
	manifest, err := json.Marshal([]api.TunnelConsent{old, execute, mirror})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "consent.json")
	if err := os.WriteFile(path, manifest, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WRONGENDPOINT_TUNNEL_ENROLLMENT", enroll)
	run := func(ctx context.Context, extra ...string) chan int {
		done := make(chan int, 1)
		go func() {
			done <- cli.Run(ctx, append([]string{"--url", f.env.BaseURL, "listen", "--tunnel", id, "--bindings", path}, extra...), strings.NewReader(""), io.Discard, io.Discard)
		}()
		return done
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := run(ctx)
	testutil.Eventually(t, 10*time.Second, "both CLI transmissions settle", func() bool {
		return countRows(f, `SELECT count(*) FROM deliveries WHERE trigger='tunnel' AND status='succeeded'`) == 2
	})
	cancel()
	if <-done != 0 {
		t.Fatal("named CLI listener failed")
	}
	if one.Count() != 1 || two.Count() != 1 {
		t.Fatal("changed, cancelled or unbound job reached a local receiver")
	}
	if r := one.Requests()[0]; r.Path != "/saved" || string(r.Body) != `{"case":"updated"}` {
		t.Fatal("saved test bytes or target changed")
	}
	if r := two.Requests()[0]; r.Path != "/mirror" || bytes.Contains(r.Body, []byte("canary")) || r.Header.Get("Authorization") != "" || r.Header.Get("X-Approved") != "retained" ||
		r.Header.Get("Forwarded") != "" || r.Header.Get("X-Forwarded-User") != "" || r.Header.Get("X-HTTP-Method-Override") != "" ||
		r.Header.Get("X-Unapproved") != "" || r.Method != http.MethodPost {
		t.Fatal("projection leaked protected input or changed the mirror target")
	}
	before := countRows(f, `SELECT generation FROM named_tunnels WHERE id=$1`, id)
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	done = run(ctx2, "--takeover")
	testutil.Eventually(t, 5*time.Second, "CLI reconnect advances generation", func() bool {
		return countRows(f, `SELECT generation FROM named_tunnels WHERE id=$1`, id) > before
	})
	cancel2()
	if <-done != 0 {
		t.Fatal("named CLI reconnect failed")
	}
	export := f.c.Get("/export?type=configuration").Want(200).Raw
	if !bytes.Contains(export, []byte("tunnel_binding")) || !bytes.Contains(export, []byte("named_tunnel")) ||
		bytes.Contains(export, []byte(enroll)) || bytes.Contains(export, []byte("session_hash")) {
		t.Fatal("configuration export omitted declarations or exposed enrollment state")
	}
}

func TestTunnelSelfReturnSingleUseBoundLineage(t *testing.T) {
	f, id, enroll := setupTunnel(t, testutil.Options{Config: func(c *config.Config) {
		c.SelfReturnOrigins = []*url.URL{c.IngestBaseURL}
	}})
	ep, hook := f.endpoint(map[string]any{"name": "Source"})
	target, _ := f.endpoint(map[string]any{"name": "Return endpoint"})
	sink := newSink(t)
	dest := f.destination("Never triggered", sink.URL, nil)
	f.route(target, []string{dest}, nil)
	rawURL := f.env.BaseURL + config.SelfReturnPath + target
	b := tunnelBinding(f, id, "Return capture", "return", ep, rawURL)
	_, event := send(t, hook, `{"bounded":true}`, map[string]string{"Content-Type": "application/json"})
	sqlExec(f, `UPDATE workspaces SET outbound_root_limit=1 WHERE id=$1`, f.c.Workspace)
	tunnelStart(f.c, id, b, "bounded", event).Want(201)
	agent := client.New(f.env.BaseURL, "")
	lease, err := agent.ConnectTunnel(t.Context(), id, enroll, []api.TunnelConsent{b})
	if err != nil {
		t.Fatal(err)
	}
	poll, err := agent.PollTunnel(t.Context(), id, lease)
	if err != nil || poll.Dispatch == nil || len(poll.Dispatch.ReturnEnvelope) != 52 {
		t.Fatalf("no bounded envelope: %v", err)
	}
	d := poll.Dispatch
	post := func(body []byte, envelope string, want int) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, rawURL, bytes.NewReader(body))
		req.Header.Set("Content-Type", d.ContentType)
		req.Header.Set(outbound.HeaderSelfReturn, envelope)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("return got %d, expected %d", resp.StatusCode, want)
		}
	}
	post(d.Body, "", 404)
	post([]byte("invalid"), d.ReturnEnvelope, 404)
	post(d.Body, d.ReturnEnvelope, 204)
	post(d.Body, d.ReturnEnvelope, 404)
	if err := agent.ReportTunnel(t.Context(), id, lease, d.JobID, api.TunnelResult{
		AttemptID: d.AttemptID, Generation: lease.Generation, Outcome: "succeeded", ResponseStatus: 204,
	}); err != nil {
		t.Fatal(err)
	}
	if countRows(f, `SELECT count(*) FROM events WHERE execution_root_id=$1 AND execution_parent_id=$1 AND route_count=0`, event) != 1 {
		t.Fatal("return lost its lineage or created an eligible route")
	}
	exhausted := tunnelStart(f.c, id, b, "second-send", event).Want(201).Str("id")
	_, another := send(t, hook, `{"different_root":true}`, map[string]string{"Content-Type": "application/json"})
	eligible := tunnelStart(f.c, id, b, "another-root", another).Want(201).Str("id")
	denial, err := agent.PollTunnel(t.Context(), id, lease)
	if err != nil || denial.Dispatch != nil || countRows(f, `SELECT count(*) FROM deliveries WHERE id=$1 AND status='cancelled' AND last_error_kind='budget'`, exhausted) != 1 {
		t.Fatalf("spent root was not settled without a grant: %v", err)
	}
	if sink.Count() != 0 || countRows(f, `SELECT count(*) FROM delivery_attempts WHERE transmission_reserved_at IS NOT NULL`) != 1 {
		t.Fatal("denied root used a physical reservation")
	}
	next, err := agent.PollTunnel(t.Context(), id, lease)
	if err != nil || next.Dispatch == nil || next.Dispatch.JobID != eligible {
		t.Fatalf("spent root blocked the next job: %v", err)
	}
}

func TestTunnelSelfReturnHonorsInstallationDenials(t *testing.T) {
	f, id, enroll := setupTunnel(t, testutil.Options{Config: func(c *config.Config) {
		c.SelfReturnOrigins = []*url.URL{c.IngestBaseURL}
		c.SelfReturnPeers = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
		c.Outbound.DenyCIDRs = c.SelfReturnPeers
	}})
	source, ingress := f.endpoint(nil)
	target, _ := f.endpoint(map[string]any{"name": "Denied return"})
	b := tunnelBinding(f, id, "Return capture", "return", source, f.env.BaseURL+config.SelfReturnPath+target)
	_, event := send(t, ingress, "{}", nil)
	job := tunnelStart(f.c, id, b, "denied-return", event).Want(201).Str("id")
	agent := client.New(f.env.BaseURL, "")
	lease, err := agent.ConnectTunnel(t.Context(), id, enroll, []api.TunnelConsent{b})
	if err != nil {
		t.Fatal(err)
	}
	poll, err := agent.PollTunnel(t.Context(), id, lease)
	if err != nil || poll.Dispatch != nil || countRows(f, `SELECT count(*) FROM deliveries WHERE id=$1 AND status='cancelled'`, job) != 1 ||
		countRows(f, `SELECT count(*) FROM self_return_envelopes`) != 0 || countRows(f, `SELECT count(*) FROM events WHERE endpoint_id=$1`, target) != 0 {
		t.Fatalf("installation-denied peer obtained return authority: %v", err)
	}
}

func TestNamedTunnelCLIProcess(t *testing.T) {
	if os.Getenv("WE_TEST_NAMED_TUNNEL_CLI") != "1" {
		t.Skip("subprocess entry point")
	}
	for i, arg := range os.Args {
		if arg == "--" {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
			defer stop()
			os.Exit(cli.Run(ctx, os.Args[i+1:], os.Stdin, os.Stdout, os.Stderr))
		}
	}
	t.Fatal("missing CLI subprocess arguments")
}

func TestNamedTunnelDisplacedCLIStaysStopped(t *testing.T) {
	f, id, enroll := setupTunnel(t, testutil.Options{})
	ep, hook := f.endpoint(nil)
	sink := newSink(t)
	b := tunnelBinding(f, id, "CLI service", "mirror", ep, sink.URL+"/mirror")
	manifest, _ := json.Marshal([]api.TunnelConsent{b})
	path := filepath.Join(t.TempDir(), "consent.json")
	if err := os.WriteFile(path, manifest, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	start := func(extra ...string) (*exec.Cmd, <-chan error) {
		args := append([]string{"-test.run=^TestNamedTunnelCLIProcess$", "--", "--url", f.env.BaseURL, "listen", "--tunnel", id, "--bindings", path}, extra...)
		cmd := exec.CommandContext(ctx, os.Args[0], args...)
		cmd.Env = append(os.Environ(), "WE_TEST_NAMED_TUNNEL_CLI=1", "WRONGENDPOINT_TUNNEL_ENROLLMENT="+enroll)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		return cmd, done
	}
	wait := func(done <-chan error) error {
		t.Helper()
		select {
		case err := <-done:
			return err
		case <-time.After(6 * time.Second):
			t.Fatal("CLI process did not exit")
			return nil
		}
	}
	_, first := start()
	testutil.Eventually(t, 5*time.Second, "first CLI session", func() bool { return countRows(f, `SELECT generation FROM named_tunnels WHERE id=$1`, id) == 2 })
	_, ordinary := start()
	if err := wait(ordinary); err == nil {
		t.Fatal("ordinary startup displaced an active agent")
	}
	replacement, second := start("--takeover")
	testutil.Eventually(t, 5*time.Second, "replacement CLI session", func() bool { return countRows(f, `SELECT generation FROM named_tunnels WHERE id=$1`, id) == 3 })
	if err := wait(first); err == nil {
		t.Fatal("displacement was not reported")
	}
	_, event := send(t, hook, "{}", nil)
	tunnelStart(f.c, id, b, "replacement-send", event).Want(201)
	testutil.Eventually(t, 5*time.Second, "replacement remains current", func() bool {
		return sink.Count() == 1 && countRows(f, `SELECT count(*) FROM deliveries WHERE trigger='tunnel' AND status='succeeded'`) == 1
	})
	if countRows(f, `SELECT generation FROM named_tunnels WHERE id=$1`, id) != 3 {
		t.Fatal("stale CLI attempted takeover")
	}
	// Lease expiry with the same generation is recoverable.
	sqlExec(f, `UPDATE named_tunnels SET expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, id)
	testutil.Eventually(t, 5*time.Second, "current CLI renews an expired generation", func() bool { return countRows(f, `SELECT generation FROM named_tunnels WHERE id=$1`, id) == 4 })
	if err := replacement.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if err := wait(second); err != nil {
		t.Fatal("current CLI failed")
	}
}

func TestTunnelMirrorHoldCanCloseWithoutResend(t *testing.T) {
	f, id, enroll := setupTunnel(t, testutil.Options{})
	ep, hook := f.endpoint(nil)
	sink := newSink(t)
	b := tunnelBinding(f, id, "Mirror service", "mirror", ep, sink.URL+"/mirror")
	_, event := send(t, hook, "{}", nil)
	job := tunnelStart(f.c, id, b, "hold", event).Want(201).Str("id")
	agent := client.New(f.env.BaseURL, "")
	lease, err := agent.ConnectTunnel(t.Context(), id, enroll, []api.TunnelConsent{b})
	if err != nil {
		t.Fatal(err)
	}
	poll, err := agent.PollTunnel(t.Context(), id, lease)
	if err != nil || poll.Dispatch == nil {
		t.Fatalf("missing dispatch: %v", err)
	}
	// Reap the lost grant. Expiry is controlled by the DB in production.
	sqlExec(f, `UPDATE deliveries SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, job)
	sqlExec(f, `UPDATE delivery_attempts SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE delivery_id=$1`, job)
	testutil.Eventually(t, 4*time.Second, "lost grant is held", func() bool {
		return countRows(f, `SELECT count(*) FROM deliveries WHERE id=$1 AND status='held'`, job) == 1
	})
	closePath := "/tunnels/" + id + "/jobs/" + job + "/abandon"
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT reject_tunnel_close CHECK (action<>'tunnel.hold_abandon') NOT VALID`)
	f.c.Post(closePath, nil).Want(503)
	if countRows(f, `SELECT count(*) FROM deliveries WHERE id=$1 AND status='held'`, job) != 1 {
		t.Fatal("audit failure settled the held grant")
	}
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT reject_tunnel_close`)
	f.c.Post(closePath, nil).Want(204)
	r := tunnelStart(f.c, id, b, "hold", event).Want(201)
	if r.Str("id") != job || r.Str("status") != "cancelled" || countRows(f, `SELECT count(*) FROM delivery_attempts WHERE delivery_id=$1`, job) != 1 {
		t.Fatal("closing the hold rearmed the transmission or released the start identity")
	}
}

func TestNamedTunnelPaginationExportsAllDeclarations(t *testing.T) {
	f, id, enroll := setupTunnel(t, testutil.Options{})
	ep, _ := f.endpoint(nil)
	sqlExec(f, `INSERT INTO named_tunnels(workspace_id,id,name)
		SELECT $1,gen_random_uuid(),'extra-'||i FROM generate_series(1,201) i`, f.c.Workspace)
	sqlExec(f, `INSERT INTO tunnel_bindings(workspace_id,tunnel_id,id,name,local_url,method,action,source_id,revoked_at)
		SELECT $1,$2,gen_random_uuid(),'revoked-'||i,'http://127.0.0.1:12345/resource','POST','mirror',$3,clock_timestamp()
		FROM generate_series(1,201) i`, f.c.Workspace, id, ep)
	for _, tt := range []struct {
		path string
		tail int
	}{{"/tunnels", 2}, {"/tunnels/" + id + "/bindings", 1}} {
		r := f.c.Get(tt.path + "?limit=200").Want(200)
		if len(r.Map()["items"].([]any)) != 200 || !r.Map()["has_more"].(bool) {
			t.Fatalf("first page incomplete for %s", tt.path)
		}
		r = f.c.Get(tt.path + "?limit=200&cursor=" + r.Str("next_cursor")).Want(200)
		if len(r.Map()["items"].([]any)) != tt.tail || r.Map()["has_more"].(bool) {
			t.Fatalf("last page incomplete for %s", tt.path)
		}
	}
	raw := f.c.Get("/export?type=configuration").Want(200).Raw
	if bytes.Count(raw, []byte(`"kind":"named_tunnel"`)) != 202 || bytes.Count(raw, []byte(`"kind":"tunnel_binding"`)) != 201 ||
		!bytes.Contains(raw, []byte(`"complete":true`)) || bytes.Contains(raw, []byte(enroll)) {
		t.Fatal("export truncated paginated resources or included enrollment credentials")
	}
}
