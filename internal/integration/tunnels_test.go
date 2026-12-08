package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/cli"
	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/apet97/wrongendpoint/pkg/client"
)

func tunnelBinding(f *fixture, tunnel, name, action, source, target string) api.TunnelConsent {
	f.t.Helper()
	row := f.c.Post("/tunnels/"+tunnel+"/bindings", map[string]string{
		"name": name, "action": action, "source_id": source, "local_url": target, "method": "POST",
	}).Want(201)
	return api.TunnelConsent{ID: row.Str("id"), SourceID: source, LocalURL: target, Method: "POST", Action: action}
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
	errs := make([]error, 2)
	var group sync.WaitGroup
	for i, c := range agents {
		group.Add(1)
		go func() {
			defer group.Done()
			leases[i], errs[i] = c.ConnectTunnel(t.Context(), id, enroll, []api.TunnelConsent{b})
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
	_, err = c1.ConnectTunnel(t.Context(), id, enroll, []api.TunnelConsent{b})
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
	mirror := tunnelBinding(f, id, "Mirror service", "mirror", ep, two.URL+"/mirror")
	_, event := send(t, hook, `{"password":"canary","ok":true}`, map[string]string{"Authorization": "Bearer canary", "Content-Type": "application/json"})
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
	run := func(ctx context.Context) chan int {
		done := make(chan int, 1)
		go func() {
			done <- cli.Run(ctx, []string{"--url", f.env.BaseURL, "listen", "--tunnel", id, "--bindings", path}, strings.NewReader(""), io.Discard, io.Discard)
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
	if r := two.Requests()[0]; r.Path != "/mirror" || bytes.Contains(r.Body, []byte("canary")) || r.Header.Get("Authorization") != "" {
		t.Fatal("projection leaked protected input or changed the mirror target")
	}
	before := countRows(f, `SELECT generation FROM named_tunnels WHERE id=$1`, id)
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	done = run(ctx2)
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
	tunnelStart(f.c, id, b, "second-send", event).Want(201)
	_, err = agent.PollTunnel(t.Context(), id, lease)
	tunnelAgentError(t, err, 429)
	if sink.Count() != 0 || countRows(f, `SELECT count(*) FROM delivery_attempts WHERE transmission_reserved_at IS NOT NULL`) != 1 {
		t.Fatal("repeat exceeded the lineage budget")
	}
}
