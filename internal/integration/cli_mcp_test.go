package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/apet97/wrongendpoint/internal/cli"
	"github.com/apet97/wrongendpoint/internal/mcpserver"
	"github.com/apet97/wrongendpoint/internal/signature"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/apet97/wrongendpoint/pkg/client"
)

type cliRunner struct {
	t      testing.TB
	config string
	env    *testutil.Env
}

func (r *cliRunner) run(args ...string) (int, string, string) {
	r.t.Helper()
	return r.runIn(context.Background(), "", args...)
}

func (r *cliRunner) runIn(ctx context.Context, stdin string, args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := cli.Run(ctx, append([]string{"--config", r.config}, args...), strings.NewReader(stdin), &out, &errOut)
	return code, out.String(), errOut.String()
}

func (r *cliRunner) ok(args ...string) string {
	r.t.Helper()
	code, out, errOut := r.run(args...)
	if code != 0 {
		r.t.Fatalf("wrongendpoint %s: exit %d\nstdout: %s\nstderr: %s", strings.Join(args, " "), code, out, errOut)
	}
	return out
}

func (r *cliRunner) jsonOut(v any, args ...string) {
	r.t.Helper()
	out := r.ok(append(args, "-o", "json")...)
	if err := json.Unmarshal([]byte(out), v); err != nil {
		r.t.Fatalf("output of %v is not JSON: %v\n%s", args, err, out)
	}
}

func TestCLI(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	token := f.c.Post("/tokens", map[string]any{"name": "cli", "scopes": []string{"*"}}).Want(201).Str("secret")
	r := &cliRunner{t: t, env: f.env, config: filepath.Join(t.TempDir(), "cfg", "config.json")}

	if code, _, errOut := r.run("endpoints", "list"); code != cli.ExitAuth || !strings.Contains(errOut, "wrongendpoint login") {
		t.Fatalf("unauthenticated: exit %d, %s", code, errOut)
	}
	if code, _, _ := r.run("login", "--url", f.env.BaseURL, "--token", "we_wrong"); code != cli.ExitAuth {
		t.Fatalf("login with a bad token: exit %d", code)
	}
	if code, out, errOut := r.runIn(context.Background(), token+"\n", "login", "--url", f.env.BaseURL, "--token-stdin"); code != 0 || !strings.Contains(out, "Acme") {
		t.Fatalf("login: exit %d %s %s", code, out, errOut)
	}
	if st, err := os.Stat(r.config); err != nil {
		t.Fatal(err)
	} else if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("config file must be 0600: %v", st.Mode())
	}
	if out := r.ok("whoami"); !strings.Contains(out, "Acme") || !strings.Contains(out, "owner") {
		t.Fatalf("whoami: %s", out)
	}
	if out := r.ok("profiles", "list"); !strings.Contains(out, "default") {
		t.Fatalf("profiles: %s", out)
	}

	var ep map[string]any
	r.jsonOut(&ep, "endpoints", "create", "GitHub CI", "--provider", "github", "--secret", "cli-secret", "--secret-use-class", "test_signing")
	epID, epURL := ep["id"].(string), ep["url"].(string)
	if out := r.ok("endpoints", "list"); !strings.Contains(out, "GitHub CI") || !strings.Contains(out, epURL) {
		t.Fatalf("endpoints list: %s", out)
	}
	var sent map[string]any
	r.jsonOut(&sent, "send", "GitHub CI", "--template", "github.push", "--sign")
	if sent["verification_status"] != "valid" {
		t.Fatalf("send --sign: %v", sent)
	}
	var sent2 map[string]any
	code, out, _ := r.runIn(context.Background(), `{"zen":"from stdin"}`, "send", epID, "--data", "-", "-H", "X-GitHub-Event: ping", "--provider", "github", "--secret", "wrong", "-o", "json")
	json.Unmarshal([]byte(out), &sent2) //nolint:errcheck
	if code != 0 || sent2["verification_status"] != "invalid" {
		t.Fatalf("send with a wrong secret: %d %v", code, sent2)
	}
	var headers []map[string]string
	code, out, _ = r.runIn(context.Background(), "payload", "sign", "--provider", "github", "--secret", "cli-secret", "-o", "json")
	json.Unmarshal([]byte(out), &headers) //nolint:errcheck
	if code != 0 || len(headers) != 1 {
		t.Fatalf("sign: %d %s", code, out)
	}
	if status, eventID := send(t, epURL, "payload", map[string]string{headers[0]["name"]: headers[0]["value"]}); status != 200 ||
		f.c.Get("/events/"+eventID).Want(200).Str("verification_status") != "valid" {
		t.Fatal("a locally computed signature must verify on the server")
	}

	var events []map[string]any
	r.jsonOut(&events, "events", "list", "--endpoint", "GitHub CI")
	if len(events) != 3 {
		t.Fatalf("events: %d", len(events))
	}
	first, second := sent["event_id"].(string), sent2["event_id"].(string)
	if out := r.ok("events", "get", first); !strings.Contains(out, "refs/heads/main") || !strings.Contains(out, "✓ valid") {
		t.Fatalf("events get: %s", out)
	}
	if out := r.ok("events", "list", "--verification", "invalid"); !strings.Contains(out, second) || strings.Contains(out, first) {
		t.Fatalf("events list --verification: %s", out)
	}
	if out := r.ok("events", "body", second); out != `{"zen":"from stdin"}` {
		t.Fatalf("events body: %q", out)
	}
	var bodyJSON struct {
		Encoding string
		Data     []byte
	}
	r.jsonOut(&bodyJSON, "events", "body", second)
	if bodyJSON.Encoding != "base64" || string(bodyJSON.Data) != `{"zen":"from stdin"}` {
		t.Fatal("JSON body did not preserve bytes")
	}
	if out := r.ok("events", "curl", first, "--base-url", "http://localhost:3000/hook"); !strings.HasPrefix(out, "curl -X 'POST' 'http://localhost:3000/hook'") {
		t.Fatalf("events curl: %s", out)
	}
	if out := r.ok("events", "compare", first, second); !strings.Contains(out, "Body (json)") {
		t.Fatalf("events compare: %s", out)
	}
	if code, _, _ := r.run("events", "get", "01900000-0000-7000-8000-000000000000"); code != cli.ExitNotFound {
		t.Fatalf("missing event: exit %d", code)
	}

	sink := newSink(t)
	r.ok("destinations", "create", "ci-sink", sink.URL, "--max-attempts", "2")
	r.ok("routes", "create", "GitHub CI", "--to", "ci-sink", "--filter", `headers["x-github-event"] == "push"`, "--body", `{"repo": body.repository.full_name}`)
	var diagnostic, routed map[string]any
	r.jsonOut(&diagnostic, "send", "GitHub CI", "--template", "github.push", "--sign")
	if diagnostic["verification_status"] != "valid" || diagnostic["route_count"] != float64(0) {
		t.Fatal("CLI test signing did not verify without routing")
	}
	r.jsonOut(&diagnostic, "send", "GitHub CI", "--template", "github.push")
	if diagnostic["verification_status"] != "missing" || diagnostic["route_count"] != float64(0) ||
		countRows(f, `SELECT count(*) FROM deliveries WHERE event_id=$1`, diagnostic["event_id"]) != 0 {
		t.Fatal("unsigned CLI send bypassed the verification policy")
	}
	r.ok("endpoints", "create", "Unsigned CI")
	r.ok("routes", "create", "Unsigned CI", "--to", "ci-sink", "--filter", `headers["x-github-event"] == "push"`, "--body", `{"repo": body.repository.full_name}`)
	r.jsonOut(&routed, "send", "Unsigned CI", "--template", "github.push")
	f.waitDeliveries("&event_id="+routed["event_id"].(string), "succeeded", 1, 10*time.Second)
	if got := string(sink.Requests()[0].Body); got != `{"repo":"acme-example/checkout-service"}` {
		t.Fatalf("transformed delivery: %s", got)
	}
	var deliveries []map[string]any
	r.jsonOut(&deliveries, "deliveries", "list", "--status", "succeeded")
	if len(deliveries) != 1 {
		t.Fatalf("deliveries: %d", len(deliveries))
	}
	if out := r.ok("deliveries", "get", deliveries[0]["id"].(string)); !strings.Contains(out, "Attempt 1 — succeeded — HTTP 200") {
		t.Fatalf("deliveries get: %s", out)
	}
	if out := r.ok("replay", "--event", routed["event_id"].(string), "--preview"); !strings.Contains(out, "1 new delivery") || sink.Count() != 1 {
		t.Fatalf("replay preview: %s", out)
	}
	var replay map[string]any
	r.jsonOut(&replay, "replay", "--event", routed["event_id"].(string), "--to", "ci-sink", "--header", "X-Debug: 1", "--body", `{"edited":true}`)
	f.waitDeliveries("&replay_id="+replay["id"].(string), "succeeded", 1, 10*time.Second)
	if last := sink.Requests()[1]; string(last.Body) != `{"edited":true}` || last.Header.Get("X-Debug") != "1" {
		t.Fatalf("replay with edits: %s", last.Body)
	}
	if code, _, _ := r.run("deliveries", "retry", deliveries[0]["id"].(string)); code != cli.ExitFailure {
		t.Fatalf("retry of a succeeded delivery must fail, exit %d", code)
	}
	if out := r.ok("status"); !strings.Contains(out, "Events received") {
		t.Fatalf("status: %s", out)
	}

	var mock map[string]any
	r.jsonOut(&mock, "mocks", "create", "payments")
	r.ok("mocks", "add-rule", "payments", "--method", "GET", "--path", "/v1/customers/{id}", "--json", `{"id":"{{ params.id }}"}`)
	resp, body := raw(t, "GET", mock["url"].(string)+"/v1/customers/cus_9", nil, nil)
	if resp.StatusCode != 200 || string(body) != `{"id":"cus_9"}` {
		t.Fatalf("mock response: %d %s", resp.StatusCode, body)
	}
	if out := r.ok("mocks", "verify", "payments", "--method", "GET", "--path", "/v1/customers/{id}", "--exactly", "1"); !strings.Contains(out, "PASS") {
		t.Fatalf("mocks verify: %s", out)
	}
	if code, out, _ := r.run("mocks", "verify", "payments", "--method", "POST", "--path", "/v1/charges"); code != cli.ExitFailure || !strings.Contains(out, "FAIL") {
		t.Fatalf("failing verification must exit 1: %d %s", code, out)
	}
	spec := filepath.Join(t.TempDir(), "openapi.yaml")
	os.WriteFile(spec, []byte("openapi: 3.0.0\ninfo: {title: t, version: '1'}\npaths:\n  /ping:\n    get:\n      responses:\n        '200':\n          description: ok\n          content:\n            application/json:\n              example: {pong: true}\n"), 0o600) //nolint:errcheck
	if out := r.ok("mocks", "import-openapi", "payments", spec); !strings.Contains(out, "Created 1 rule") {
		t.Fatalf("import: %s", out)
	}
	if out := r.ok("mocks", "rules", "payments"); !strings.Contains(out, "/ping") {
		t.Fatalf("rules: %s", out)
	}

	var tc map[string]any
	r.jsonOut(&tc, "events", "save-test", first, "--name", "push is accepted")
	if out := r.ok("test", "run", tc["id"].(string)); !strings.Contains(out, "PASS") || !strings.Contains(out, "1 passed, 0 failed") {
		t.Fatalf("test run: %s", out)
	}
	var localHits int
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		localHits++
		b, _ := io.ReadAll(req.Body)
		out := signature.Verify(signature.Policy{Provider: signature.GitHub}, []signature.Secret{{ID: "s", Value: "cli-secret"}}, signature.Request{Header: req.Header.Get, Body: b}, time.Now())
		if out.Status != signature.StatusValid {
			w.WriteHeader(401)
			return
		}
		w.Write([]byte(`{"handled":true}`)) //nolint:errcheck
	}))
	defer local.Close()
	code, out, errOut := r.run("test", "run", tc["id"].(string), "--target-url", local.URL, "--secret", "cli-secret", "--format", "json")
	var suite map[string]any
	json.Unmarshal([]byte(out), &suite) //nolint:errcheck
	if code != 0 || suite["status"] != "passed" || localHits != 1 {
		t.Fatalf("local run: exit %d, %s %s", code, out, errOut)
	}
	history := "/test-runs?test_case_id=" + tc["id"].(string)
	if shared := f.c.Get(history).Want(200).Items(); len(shared) != 1 || shared[0]["runner"] != "server" {
		t.Fatal("an unclassified local result entered shared capture history")
	}
	if runs := f.c.Get(history + "&reveal=true").Want(200).Items(); len(runs) != 2 || runs[0]["runner"] != "cli" {
		t.Fatalf("the local run must be reported to the server: %v", runs)
	}
	code, out, _ = r.run("test", "run", "--all", "--target-url", local.URL, "--secret", "wrong", "--format", "junit", "--no-report")
	var junit struct {
		Tests    int `xml:"tests,attr"`
		Failures int `xml:"failures,attr"`
	}
	if err := xml.Unmarshal([]byte(out), &junit); err != nil || code != cli.ExitFailure || junit.Tests != 1 || junit.Failures != 1 {
		t.Fatalf("junit: exit %d, %v, %s", code, err, out)
	}

	if code, _, errOut := r.run("events", "list", "--nope"); code != cli.ExitUsage || !strings.Contains(errOut, "unknown flag") {
		t.Fatalf("usage error: exit %d %s", code, errOut)
	}
	if code, _, _ := r.run("endpoints", "delete", "GitHub CI"); code != cli.ExitUsage {
		t.Fatalf("delete without --yes must be refused: %d", code)
	}
	if out := r.ok("--help"); !strings.Contains(out, "listen") || !strings.Contains(out, "Exit codes") {
		t.Fatalf("help: %s", out)
	}
	for _, shell := range []string{"bash", "zsh", "fish", "powershell"} {
		var script map[string]string
		r.jsonOut(&script, "completion", shell)
		if len(script["text"]) < 500 {
			t.Fatal("short JSON completion", shell)
		}
		if out := r.ok("completion", shell); len(out) < 500 {
			t.Fatalf("completion %s is too short", shell)
		}
	}
	code, _, errOut = r.run("endpoints", "get", "does-not-exist", "-o", "json")
	var e map[string]any
	if json.Unmarshal([]byte(errOut), &e) != nil || code != cli.ExitNotFound || e["exit_code"] != float64(cli.ExitNotFound) {
		t.Fatalf("json error: %d %s", code, errOut)
	}
	if code, _, _ := r.run("--url", "http://127.0.0.1:1", "--token", "we_x", "endpoints", "list"); code != cli.ExitUnavailable {
		t.Fatalf("unreachable server: exit %d", code)
	}
	var loggedOut map[string]string
	r.jsonOut(&loggedOut, "logout")
	if loggedOut["message"] == "" {
		t.Fatal("missing logout result")
	}
	if code, _, _ := r.run("whoami"); code != cli.ExitAuth {
		t.Fatalf("after logout: exit %d", code)
	}
}

func TestCLILocalTestAlwaysRequiresReveal(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	tc := f.c.Post("/test-cases", map[string]any{"name": "plain", "target": map[string]any{"type": "url", "url": sink.URL}, "request": map[string]any{"method": "POST", "path": "/", "body": "fixture"}, "assertions": []any{}}).Want(201).Str("id")
	token := f.c.Post("/tokens", map[string]any{"name": "reader", "scopes": []string{"tests:read", "workspace:read"}}).Want(201).Str("secret")
	r := &cliRunner{t: t, env: f.env, config: filepath.Join(t.TempDir(), "config.json")}
	r.ok("login", "--url", f.env.BaseURL, "--token", token)
	code, _, stderr := r.run("test", "run", tc, "--no-report")
	if code == 0 || !strings.Contains(stderr, "--target-url") || len(sink.Requests()) != 0 {
		t.Fatalf("local run without consent: exit %d, %d requests, %s", code, len(sink.Requests()), stderr)
	}
	code, _, stderr = r.run("test", "run", tc, "--target-url", sink.URL, "--no-report")
	if code == 0 || !strings.Contains(stderr, "events:reveal") || len(sink.Requests()) != 0 {
		t.Fatalf("local run without reveal: exit %d, %d requests, %s", code, len(sink.Requests()), stderr)
	}
}

func TestSavedRequestEgressUsesOnlyExplicitLoopbackTarget(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	saved, consented := newSink(t), newSink(t)
	consented.setHandler(func(_ int, _ received) (int, string, time.Duration) { return 200, "approved", 0 })
	tc := f.c.Post("/test-cases", map[string]any{
		"name": "CLI consent", "target": map[string]string{"type": "url", "url": saved.URL},
		"request":    map[string]string{"method": "POST", "body": "fixture"},
		"assertions": []map[string]string{{"type": "status", "value": "200"}},
	}).Want(201).Str("id")
	r := &cliRunner{t: t, env: f.env, config: filepath.Join(t.TempDir(), "config.json")}
	token := f.c.Post("/tokens", map[string]any{"name": "test runner", "scopes": []string{"*"}}).Want(201).Str("secret")
	r.ok("login", "--url", f.env.BaseURL, "--token", token)
	if code, _, _ := r.run("test", "run", tc, "--no-report"); code == 0 {
		t.Fatal("a saved URL was accepted as local operator consent")
	}
	r.ok("test", "run", tc, "--target-url", consented.URL, "--no-report")
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, saved.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	if code, _, _ := r.run("test", "run", tc, "--target-url", redirect.URL, "--no-report"); code == 0 {
		t.Fatal("the runner followed a redirect to the unapproved saved target")
	}
	if code, _, _ := r.run("test", "run", tc, "--target-url", "http://192.0.2.2:8080", "--no-report"); code == 0 {
		t.Fatal("nonlocal address accepted")
	}
	if saved.Count() != 0 || consented.Count() != 1 {
		t.Fatalf("saved target received %d requests, consented target received %d", saved.Count(), consented.Count())
	}
}

func TestCLIListenForwardsToLocalService(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	token := f.c.Post("/tokens", map[string]any{"name": "listen", "scopes": []string{"events:read", "events:reveal", "endpoints:read"}}).Want(201).Str("secret")
	epID, epURL := f.endpoint(map[string]any{"name": "stripe", "verification": map[string]any{"provider": "stripe"}, "secret": "whsec_listen"})
	r := &cliRunner{t: t, env: f.env, config: filepath.Join(t.TempDir(), "config.json")}
	r.ok("login", "--url", f.env.BaseURL, "--token", token)

	var mu sync.Mutex
	var got []received
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		mu.Lock()
		got = append(got, received{Method: req.Method, Path: req.URL.RequestURI(), Header: req.Header.Clone(), Body: b})
		mu.Unlock()
		w.WriteHeader(204)
	}))
	defer local.Close()

	for _, target := range []string{"https://example.com/hook", "http://8.8.8.8/x", "http://10.1.2.3/x", "ftp://localhost/x", "http://user:pw@localhost/x"} {
		if code, _, errOut := r.run("listen", "stripe", "--forward-to", target); code != cli.ExitUsage {
			t.Fatalf("listen --forward-to %s must be refused: exit %d %s", target, code, errOut)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	var out, errOut bytes.Buffer
	done := make(chan int)
	go func() {
		done <- cli.Run(ctx, []string{"--config", r.config, "listen", epID, "--forward-to", local.URL + "/webhooks/stripe", "--forward-path", "-o", "json"}, strings.NewReader(""), &syncWriter{w: &out}, &syncWriter{w: &errOut})
	}()
	testutil.Eventually(t, 10*time.Second, "listener to connect", func() bool { return f.env.App != nil && hubCount(f) > 0 })
	body := `{"id":"evt_1","type":"payment_intent.succeeded"}`
	signed, _ := signature.Sign(signature.Policy{Provider: signature.Stripe}, "whsec_listen", signature.SignInput{Body: []byte(body)})
	send(t, epURL+"/v1/in?x=1&literal=%5BREDACTED%5D", body, map[string]string{"Stripe-Signature": signed["Stripe-Signature"], "Authorization": "Bearer original-credential"})
	raw(t, "PUT", epURL, []byte{0, 1, 2, 0xff}, map[string]string{"Content-Type": "application/octet-stream"})
	testutil.Eventually(t, 10*time.Second, "both events to be forwarded", func() bool { mu.Lock(); defer mu.Unlock(); return len(got) == 2 })
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("listen exit code %d: %s", code, errOut.String())
	}
	mu.Lock()
	defer mu.Unlock()
	var first, second received
	for _, g := range got {
		if g.Method == "POST" {
			first = g
		} else {
			second = g
		}
	}
	if string(first.Body) != body || first.Path != "/webhooks/stripe/v1/in?x=1&literal=%5BREDACTED%5D" || first.Header.Get("Authorization") != "Bearer original-credential" {
		t.Fatalf("forwarded request: %s %s %v", first.Path, first.Body, first.Header)
	}
	v := signature.Verify(signature.Policy{Provider: signature.Stripe}, []signature.Secret{{ID: "s", Value: "whsec_listen"}}, signature.Request{Header: first.Header.Get, Body: first.Body}, time.Now())
	if v.Status != signature.StatusValid {
		t.Fatalf("the forwarded request must still carry a valid signature: %+v", v)
	}
	if !bytes.Equal(second.Body, []byte{0, 1, 2, 0xff}) || second.Method != "PUT" {
		t.Fatalf("binary bodies must be forwarded byte for byte: %v", second.Body)
	}
	if lines := strings.Count(out.String(), "forward_status"); lines != 2 {
		t.Fatalf("listen output: %s", out.String())
	}
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func hubCount(f *fixture) int {
	resp, err := http.Get(f.env.BaseURL + "/metrics")
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(b), "wrongendpoint_sse_subscribers 1") {
		return 1
	}
	return 0
}

func callTool(t testing.TB, cs *mcp.ClientSession, name string, args map[string]any) (map[string]any, string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	text := ""
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text += tc.Text
		}
	}
	var out map[string]any
	if !res.IsError {
		structured, e := json.Marshal(res.StructuredContent)
		if e != nil || json.Unmarshal(structured, &out) != nil || out == nil {
			t.Fatalf("%s did not return structured content", name)
		}
		var fallback map[string]any
		if json.Unmarshal([]byte(text), &fallback) != nil || !reflect.DeepEqual(out, fallback) {
			t.Fatalf("%s structured and text results differ", name)
		}
	}
	return out, text, res.IsError
}

func mcpSession(t testing.TB, baseURL, token string) *mcp.ClientSession {
	t.Helper()
	server := mcpserver.New(client.New(baseURL, token), "test")
	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func TestMCPServer(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	approver := invite(t, f.env, f.c, "mcp-approver@example.org", "admin")
	token := f.c.Post("/tokens", map[string]any{"name": "mcp", "scopes": []string{"*"}}).Want(201)
	full := token.Str("secret")
	approve := func(op, path string, body any) string {
		return authorizeAction(t, approver, "token", token.Str("id"), op, path, body, 1)
	}
	readonly := f.c.Post("/tokens", map[string]any{"name": "mcp-ro", "scopes": []string{"events:read", "endpoints:read", "deliveries:read", "routes:read", "mocks:read", "tests:read", "workspace:read", "destinations:read"}}).Want(201).Str("secret")
	epID, epURL := f.endpoint(map[string]any{"name": "orders", "redaction": map[string]any{"json_fields": []string{"card_number"}}})
	dest := f.destination("warehouse", sink.URL, nil)
	f.route(epID, []string{dest}, nil)
	big := `{"order":"ord_1","card_number":"4111111111111111","customer":{"email":"a@example.com"},"padding":"` + strings.Repeat("x", 40_000) + `"}`
	_, eventID := send(t, epURL, big, map[string]string{"Authorization": "Bearer do-not-leak-me"})
	f.waitDeliveries("&event_id="+eventID, "succeeded", 1, 10*time.Second)
	cs := mcpSession(t, f.env.BaseURL, full)

	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(tools.Tools); n != 32 {
		t.Fatalf("the tool surface should stay compact, got %d tools", n)
	}
	byName := map[string]*mcp.Tool{}
	for _, tool := range tools.Tools {
		byName[tool.Name] = tool
		if tool.Description == "" || tool.Annotations == nil || tool.OutputSchema == nil {
			t.Errorf("tool %s lacks a description or annotations", tool.Name)
		}
	}
	for _, name := range []string{"list_endpoints", "list_events", "get_event", "compare_events", "list_deliveries", "get_delivery", "get_mocks", "list_tests", "get_overview", "wait_for_event", "diagnose_delivery", "get_event_context", "get_permissions", "export_configuration"} {
		if byName[name] == nil || !byName[name].Annotations.ReadOnlyHint {
			t.Errorf("%s must exist and be marked read-only", name)
		}
	}
	for _, name := range []string{"replay", "retry_delivery", "send_test_event", "run_tests", "create_endpoint", "create_mock", "add_mock_rule", "create_destination", "update_destination", "create_route", "update_route", "create_test_case"} {
		if byName[name] == nil || byName[name].Annotations.ReadOnlyHint {
			t.Errorf("%s must exist and must not be marked read-only", name)
		}
	}

	if out, _, isErr := callTool(t, cs, "list_endpoints", nil); isErr || len(out["endpoints"].([]any)) != 1 {
		t.Fatalf("list_endpoints: %v", out)
	}
	if out, _, _ := callTool(t, cs, "list_events", map[string]any{"endpoint_id": epID, "limit": 500}); len(out["items"].([]any)) != 1 {
		t.Fatalf("list_events: %v", out)
	}
	_, text, isErr := callTool(t, cs, "get_event", map[string]any{"event_id": eventID})
	if isErr || len(text) > 22_000 || !strings.Contains(text, "truncated") {
		t.Fatalf("get_event output must be bounded: %d characters", len(text))
	}
	if strings.Contains(text, "do-not-leak-me") || strings.Contains(text, "4111111111111111") {
		t.Fatal("get_event leaked a redacted value")
	}
	// body_at_path is captured text, so it arrives fenced; the fenced value is exact.
	if out, _, _ := callTool(t, cs, "get_event", map[string]any{"event_id": eventID, "json_path": "customer.email"}); !fenced.MatchString(fmt.Sprint(out["body_at_path"])) || unfence(t, out["body_at_path"]) != "a@example.com" {
		t.Fatalf("get_event json_path: %v", out)
	}
	deliveries, _, _ := callTool(t, cs, "list_deliveries", map[string]any{"event_id": eventID})
	deliveryID := deliveries["items"].([]any)[0].(map[string]any)["id"].(string)
	if out, _, _ := callTool(t, cs, "get_delivery", map[string]any{"delivery_id": deliveryID}); out["status"] != "succeeded" || len(out["attempts"].([]any)) != 1 {
		t.Fatalf("get_delivery: %v", out)
	}
	if out, _, _ := callTool(t, cs, "get_overview", map[string]any{"window": "1h"}); out["events"] != float64(1) || out["succeeded"] != float64(1) {
		t.Fatalf("get_overview: %v", out)
	}

	ctx := context.Background()
	templates, err := cs.ListResourceTemplates(ctx, nil)
	if err != nil || len(templates.ResourceTemplates) != 2 {
		t.Fatalf("resource templates: %v %v", templates, err)
	}
	for _, uri := range []string{"wrongendpoint://events/" + eventID, "wrongendpoint://deliveries/" + deliveryID} {
		res, e := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
		if e != nil || len(res.Contents) != 1 || res.Contents[0].URI != uri || !json.Valid([]byte(res.Contents[0].Text)) || strings.Contains(res.Contents[0].Text, "4111111111111111") {
			t.Fatalf("resource %s not readable or redacted: %v", uri, e)
		}
	}
	for name, args := range map[string]map[string]any{"get_permissions": nil, "get_event_context": {"event_id": eventID}, "wait_for_event": {"after": eventID, "seconds": 1}, "export_configuration": nil} {
		if _, text, isErr := callTool(t, cs, name, args); isErr {
			t.Fatalf("%s: %s", name, text)
		}
	}
	before := sink.Count()
	out, _, isErr := callTool(t, cs, "replay", map[string]any{"event_ids": []string{eventID}})
	if isErr || out["executed"] != false || out["confirmation_required"] != true || out["preview"].(map[string]any)["delivery_count"] != float64(1) {
		t.Fatalf("replay without confirmation must only preview: %v", out)
	}
	if out, _, _ := callTool(t, cs, "send_test_event", map[string]any{"endpoint_id": epID, "body": `{"x":1}`}); out["sent"] != false || out["confirmation_required"] != true {
		t.Fatalf("send_test_event to a routed endpoint must ask for confirmation: %v", out)
	}
	if out, _, _ := callTool(t, cs, "retry_delivery", map[string]any{"delivery_id": deliveryID}); out["retried"] != false {
		t.Fatalf("retry without confirmation: %v", out)
	}
	time.Sleep(300 * time.Millisecond)
	if sink.Count() != before || len(f.c.Get("/replays").Want(200).Items()) != 0 {
		t.Fatal("unconfirmed tools must not send or record anything")
	}
	out, _, _ = callTool(t, cs, "replay", map[string]any{"event_ids": []string{eventID}, "confirm": true, "note": "approved by user", "approval_nonce": approve("create-replay", "/replays", api.ReplayInput{EventIDs: []string{eventID}, Confirm: true, Note: "approved by user"})})
	if out["executed"] != true {
		t.Fatalf("confirmed replay: %v", out)
	}
	testutil.Eventually(t, 10*time.Second, "replayed delivery", func() bool { return sink.Count() == before+1 })

	if preview, _, _ := callTool(t, cs, "create_mock", map[string]any{"name": "not written"}); preview["confirmation_required"] != true {
		t.Fatal("mock creation did not require approval")
	}
	mock, _, _ := callTool(t, cs, "create_mock", map[string]any{"name": "from assistant", "confirm": true, "approval_nonce": approve("create-mock", "/mocks", api.MockInput{Name: "from assistant"})})
	if _, _, isErr := callTool(t, cs, "add_mock_rule", map[string]any{"confirm": true, "approval_nonce": approve("create-mock-rule", "/mocks/"+mock["id"].(string)+"/rules", api.MockRuleInput{Method: "GET", Path: "/items/{id}", Responses: []api.MockResponse{{Status: 200, JSON: map[string]any{"id": "{{ params.id }}"}, Template: true}}}), "mock_id": mock["id"], "method": "GET", "path": "/items/{id}", "json": map[string]any{"id": "{{ params.id }}"}}); isErr {
		t.Fatal("add_mock_rule failed")
	}
	if resp, body := raw(t, "GET", mock["url"].(string)+"/items/7", nil, nil); resp.StatusCode != 200 || string(body) != `{"id":"7"}` {
		t.Fatalf("mock created through MCP: %d %s", resp.StatusCode, body)
	}
	testCase := f.c.Post("/test-cases", map[string]any{"name": "mock item", "target": map[string]any{"type": "mock", "id": mock["id"]},
		"request": map[string]any{"method": "GET", "path": "/items/9"}, "assertions": []map[string]any{{"type": "body_json", "name": "id", "value": "9"}}}).Want(201)
	if preview, _, _ := callTool(t, cs, "run_tests", nil); preview["confirmation_required"] != true {
		t.Fatal("unconfirmed run wrote test history")
	}
	run, _, _ := callTool(t, cs, "run_tests", map[string]any{"confirm": true, "test_case_ids": []string{testCase.Str("id")}, "approval_nonce": approve("run-test-suite", "/test-runs", api.TestSuiteInput{TestCaseIDs: []string{testCase.Str("id")}})})
	if run["executed"] != true || run["suite"].(map[string]any)["status"] != "passed" {
		t.Fatalf("confirmed run_tests against a mock: %v", run)
	}

	makeChange := func(name string, args map[string]any) string {
		t.Helper()
		if p, text, bad := callTool(t, cs, name, args); bad || p["confirmation_required"] != true {
			t.Fatalf("%s failed to request approval: %s", name, text)
		}
		var typed any
		path := ""
		switch name {
		case "create_destination":
			typed = &api.DestinationInput{}
			path = "/destinations"
		case "update_destination":
			typed = &api.DestinationPatch{}
			path = "/destinations/" + args["id"].(string)
		case "create_route":
			typed = &api.RouteInput{}
			path = "/routes"
		case "update_route":
			typed = &api.RoutePatch{}
			path = "/routes/" + args["id"].(string)
		case "create_test_case":
			typed = &api.TestCaseInput{}
			path = "/test-cases"
		}
		raw, _ := json.Marshal(args["body"])
		if err := json.Unmarshal(raw, typed); err != nil {
			t.Fatal(err)
		}
		args["approval_nonce"] = approve(strings.ReplaceAll(name, "_", "-"), path, typed)
		args["confirm"] = true
		out, text, bad := callTool(t, cs, name, args)
		if bad || out["id"] == nil {
			t.Fatalf("confirmed %s: %s", name, text)
		}
		return out["id"].(string)
	}
	dest2 := makeChange("create_destination", map[string]any{"body": map[string]any{"name": "second", "url": sink.URL}})
	makeChange("update_destination", map[string]any{"id": dest2, "body": map[string]any{"paused": true}})
	route2 := makeChange("create_route", map[string]any{"body": map[string]any{"name": "second route", "endpoint_id": epID, "destination_ids": []string{dest2}}})
	makeChange("update_route", map[string]any{"id": route2, "body": map[string]any{"enabled": false}})
	makeChange("create_test_case", map[string]any{"body": map[string]any{"name": "second test", "assertions": []map[string]any{{"type": "status", "value": "200"}}, "target": map[string]any{"type": "mock", "id": mock["id"]}, "request": map[string]any{"method": "GET", "path": "/"}}})
	ro := mcpSession(t, f.env.BaseURL, readonly)
	if _, _, isErr := callTool(t, ro, "list_events", nil); isErr {
		t.Fatal("read-only token must be able to read")
	}
	if _, text, isErr := callTool(t, ro, "create_endpoint", map[string]any{"name": "nope", "confirm": true}); !isErr || !strings.Contains(text, "scope") {
		t.Fatalf("read-only token must not create endpoints: %s", text)
	}
	if _, text, isErr := callTool(t, ro, "replay", map[string]any{"event_ids": []string{eventID}, "confirm": true}); !isErr {
		t.Fatalf("read-only token must not replay: %s", text)
	}
	if _, text, isErr := callTool(t, cs, "get_event", map[string]any{"event_id": "01900000-0000-7000-8000-000000000000"}); !isErr || !strings.Contains(text, "not found") {
		t.Fatalf("unknown event: %s", text)
	}
	bad := mcpSession(t, f.env.BaseURL, "we_invalid")
	if _, err := bad.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "wrongendpoint://events/" + eventID}); err == nil {
		t.Fatal("invalid credential read a resource")
	}
	if _, _, isErr := callTool(t, bad, "list_endpoints", nil); !isErr {
		t.Fatal("an invalid token must produce a tool error")
	}
}

func TestCLIListenWithoutRevealScopeOmitsMaskedValues(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	token := f.c.Post("/tokens", map[string]any{"name": "listen-ro", "scopes": []string{"events:read", "endpoints:read"}}).Want(201).Str("secret")
	epID, epURL := f.endpoint(map[string]any{"name": "plain"})
	r := &cliRunner{t: t, env: f.env, config: filepath.Join(t.TempDir(), "config.json")}
	r.ok("login", "--url", f.env.BaseURL, "--token", token)

	var mu sync.Mutex
	var got []received
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		mu.Lock()
		got = append(got, received{Method: req.Method, Path: req.URL.RequestURI(), Header: req.Header.Clone(), Body: b})
		mu.Unlock()
		w.WriteHeader(204)
	}))
	defer local.Close()

	ctx, cancel := context.WithCancel(context.Background())
	var out, errOut bytes.Buffer
	done := make(chan int)
	go func() {
		done <- cli.Run(ctx, []string{"--config", r.config, "listen", epID, "--forward-to", local.URL + "/hook", "-o", "json"}, strings.NewReader(""), &syncWriter{w: &out}, &syncWriter{w: &errOut})
	}()
	testutil.Eventually(t, 10*time.Second, "listener to connect", func() bool { return f.env.App != nil && hubCount(f) > 0 })

	const n = 8
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			send(t, epURL+fmt.Sprintf("?z=%%2f&token=SEKRET-Q-%d&page=%d&z=2", i, i), fmt.Sprintf(`{"n":%d}`, i),
				map[string]string{"Authorization": "Bearer SEKRET-H", "X-Keep": "visible"})
		}(i)
	}
	wg.Wait()
	deadline := time.Now().Add(15 * time.Second)
	for {
		mu.Lock()
		cnt := len(got)
		mu.Unlock()
		if cnt == n {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("forwarded %d of %d; out=%s err=%s", cnt, n, out.String(), errOut.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("listen exit code %d: %s", code, errOut.String())
	}

	mu.Lock()
	defer mu.Unlock()
	for _, g := range got {
		if strings.Contains(g.Path, "REDACTED") || strings.Contains(g.Path, "token=") {
			t.Fatalf("masked query parameters must be left out, got %s", g.Path)
		}
		if !strings.HasPrefix(g.Path, "/hook?z=%2f&page=") || !strings.HasSuffix(g.Path, "&z=2") {
			t.Fatalf("plain query parameters must be kept, got %s", g.Path)
		}
		if g.Header.Get("Authorization") != "" {
			t.Fatalf("credential headers must not be forwarded, got %q", g.Header.Get("Authorization"))
		}
		if g.Header.Get("X-Keep") != "visible" {
			t.Fatalf("plain headers must be kept: %v", g.Header)
		}
		for _, vals := range g.Header {
			for _, v := range vals {
				if strings.Contains(v, "REDACTED") {
					t.Fatalf("the text [REDACTED] must never be forwarded: %v", g.Header)
				}
			}
		}
	}
	if c := strings.Count(errOut.String(), "credential-like query parameters are left out"); c != 1 {
		t.Fatalf("want exactly one notice about query parameters, got %d:\n%s", c, errOut.String())
	}
}

func TestCLIExportVerifiesTheEndLine(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	narrow := f.c.Post("/tokens", map[string]any{"name": "narrow", "scopes": []string{"workspace:admin"}}).Want(201).Str("secret")
	f.c.WithToken(narrow).Get("/export?type=events").Want(403)
	token := f.c.Post("/tokens", map[string]any{"name": "export", "scopes": []string{"workspace:admin", "events:read", "events:reveal"}}).Want(201).Str("secret")
	_, epURL := f.endpoint(nil)
	for i := 0; i < 10; i++ {
		send(t, epURL, `{"n":1}`, nil)
	}
	r := &cliRunner{t: t, env: f.env, config: filepath.Join(t.TempDir(), "config.json")}
	r.ok("login", "--url", f.env.BaseURL, "--token", token)

	out := r.ok("export", "--type", "events")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if !strings.Contains(lines[len(lines)-1], `"complete":true`) || len(lines) != 11 {
		t.Fatalf("export output must end with a complete end line: %d lines, last %q", len(lines), lines[len(lines)-1])
	}

	makeLatestEventUnreadable(t, f)
	code, _, errOut := r.run("export", "--type", "events")
	if code != 1 || !strings.Contains(errOut, "incomplete") {
		t.Fatalf("an incomplete export must exit 1 and say so: exit %d, stderr %q", code, errOut)
	}
}
