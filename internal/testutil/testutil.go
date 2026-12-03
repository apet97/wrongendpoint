// Package testutil starts real application instances against PostgreSQL for tests.
package testutil

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/wrongendpoint/wrongendpoint/internal/app"
	"github.com/wrongendpoint/wrongendpoint/internal/config"
	"github.com/wrongendpoint/wrongendpoint/internal/delivery"
	"github.com/wrongendpoint/wrongendpoint/internal/httpapi"
	"github.com/wrongendpoint/wrongendpoint/internal/ids"
)

// AdminURL returns the PostgreSQL URL used to create test databases.
func AdminURL() string {
	if v := os.Getenv("WE_TEST_DATABASE_URL"); v != "" {
		return v
	}
	return "postgres://wrongendpoint:devpassword@127.0.0.1:55440/wrongendpoint?sslmode=disable"
}

// NewDatabase creates an empty database and returns its URL. The database is dropped when
// the test ends. Tests are skipped when PostgreSQL is not reachable and
// WE_TEST_DATABASE_URL is not set.
func NewDatabase(t testing.TB) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, AdminURL())
	if err != nil {
		if os.Getenv("WE_TEST_DATABASE_URL") == "" {
			t.Skipf("PostgreSQL is not reachable at the default development address (%v); set WE_TEST_DATABASE_URL", err)
		}
		t.Fatalf("connect to test database server: %v", err)
	}
	defer conn.Close(ctx)
	name := "we_test_" + ids.Token(8)
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		c, err := pgx.Connect(ctx, AdminURL())
		if err != nil {
			return
		}
		defer c.Close(ctx)
		c.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") //nolint:errcheck
	})
	u, _ := url.Parse(AdminURL())
	u.Path = "/" + name
	return u.String()
}

// Env is a running application instance.
type Env struct {
	T       testing.TB
	App     *app.App
	Cfg     *config.Config
	BaseURL string
	DBURL   string
	stop    context.CancelFunc
	done    chan struct{}
}

// Options customize Start.
type Options struct {
	DBURL  string
	Config func(*config.Config)
	Engine delivery.Config
	Quiet  bool
}

// BaseConfig returns a configuration suited to tests.
func BaseConfig(dbURL string) *config.Config {
	base, _ := url.Parse("http://127.0.0.1:0")
	return &config.Config{
		DatabaseURL: dbURL, ListenAddr: "127.0.0.1:0", BaseURL: base, IngestBaseURL: base, SecretKey: bytes.Repeat([]byte{42}, 32),
		Role: "all", Registration: "invite", SetupToken: "test-setup-token", DemoTTL: time.Hour,
		Outbound:                config.OutboundConfig{Mode: "trusted"},
		DestinationVerification: "off", MaxBodyBytes: 1 << 20, DefaultRetention: 30, DefaultMaxEvents: 1_000_000,
		DefaultMaxStorage: 1 << 30, DefaultIngestRate: 10_000, WorkerConcurrency: 16, DBMaxConns: 12, ShutdownGrace: 5 * time.Second,
		LogLevel: "warn", LogFormat: "text", ResponseCaptureSize: 64 << 10, JanitorInterval: time.Hour,
		LeaseMargin: 2 * time.Second, WorkerPollInterval: 100 * time.Millisecond, APIRatePerSec: 50,
	}
}

// Start launches an application instance on a random loopback port.
func Start(t testing.TB, o Options) *Env {
	t.Helper()
	if o.DBURL == "" {
		o.DBURL = NewDatabase(t)
	}
	cfg := BaseConfig(o.DBURL)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base, _ := url.Parse("http://" + ln.Addr().String())
	cfg.BaseURL, cfg.IngestBaseURL = base, base
	if o.Config != nil {
		o.Config(cfg)
	}
	level := slog.LevelWarn
	if os.Getenv("WE_TEST_VERBOSE") != "" {
		level = slog.LevelDebug
	}
	var w io.Writer = os.Stderr
	if o.Quiet {
		w = io.Discard
	}
	log := slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level}))
	ec := o.Engine
	if ec.ReapInterval == 0 {
		ec.ReapInterval = 200 * time.Millisecond
	}
	ctx, cancel := context.WithCancel(context.Background())
	a, err := app.New(ctx, cfg, log, app.Options{Engine: ec})
	if err != nil {
		cancel()
		ln.Close()
		t.Fatalf("start app: %v", err)
	}
	a.Listener = ln
	env := &Env{T: t, App: a, Cfg: cfg, BaseURL: base.String(), DBURL: o.DBURL, stop: cancel, done: make(chan struct{})}
	if cfg.Role == "worker" {
		ln.Close()
	}
	go func() {
		defer close(env.done)
		if err := a.Run(ctx); err != nil {
			t.Errorf("app run: %v", err)
		}
	}()
	if cfg.Role != "worker" {
		deadline := time.Now().Add(10 * time.Second)
		for {
			resp, err := http.Get(env.BaseURL + "/readyz")
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode == 200 {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("server did not become ready: %v", err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	t.Cleanup(env.Stop)
	return env
}

// Stop shuts the instance down gracefully and waits for it.
func (e *Env) Stop() {
	if e.stop == nil {
		return
	}
	e.stop()
	e.stop = nil
	select {
	case <-e.done:
	case <-time.After(30 * time.Second):
		e.T.Errorf("app did not stop in time")
	}
	e.App.Close()
}

// ---------------------------------------------------------------- API client

var (
	contractOnce sync.Once
	contractDoc  map[string]any
	contractC    *jsonschema.Compiler
	contractErr  error
	contractMu   sync.Mutex
	contractSch  = map[string]*jsonschema.Schema{}
	// Covered records which operations were exercised with which statuses ("op status").
	Covered sync.Map
)

const specURL = "urn:wrongendpoint:openapi"

func loadContract() {
	raw, err := httpapi.Spec(true)
	if err != nil {
		contractErr = err
		return
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		contractErr = err
		return
	}
	contractDoc = doc.(map[string]any)
	contractC = jsonschema.NewCompiler()
	contractC.DefaultDraft(jsonschema.Draft2020)
	contractErr = contractC.AddResource(specURL, doc)
}

func escapePointer(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

// matchOperation finds the OpenAPI path template for a request path (below /api/v1).
func matchOperation(method, path string) (template string, op map[string]any) {
	paths, _ := contractDoc["paths"].(map[string]any)
	reqParts := strings.Split(strings.Trim(path, "/"), "/")
	best, bestLiterals := "", -1
	for tpl, item := range paths {
		parts := strings.Split(strings.Trim(tpl, "/"), "/")
		if len(parts) != len(reqParts) {
			continue
		}
		literals, ok := 0, true
		for i := range parts {
			if strings.HasPrefix(parts[i], "{") {
				continue
			}
			if parts[i] != reqParts[i] {
				ok = false
				break
			}
			literals++
		}
		if !ok {
			continue
		}
		if o, has := item.(map[string]any)[strings.ToLower(method)].(map[string]any); has && literals > bestLiterals {
			best, bestLiterals, op = tpl, literals, o
		}
	}
	return best, op
}

// validateContract checks a response against the OpenAPI document: the status must be
// documented for the operation and a JSON body must satisfy the documented schema.
func validateContract(t testing.TB, method, path string, status int, contentType string, body []byte) {
	contractOnce.Do(loadContract)
	if contractErr != nil {
		t.Fatalf("load OpenAPI contract: %v", contractErr)
	}
	tpl, op := matchOperation(method, path)
	if op == nil {
		t.Errorf("contract: %s %s is not described by the OpenAPI document", method, path)
		return
	}
	opID, _ := op["operationId"].(string)
	Covered.Store(fmt.Sprintf("%s %d", opID, status), true)
	responses, _ := op["responses"].(map[string]any)
	code := fmt.Sprint(status)
	if _, ok := responses[code]; !ok {
		if _, ok := responses["default"]; !ok {
			t.Errorf("contract: %s returned undocumented status %d", opID, status)
			return
		}
		code = "default"
	}
	resp, _ := responses[code].(map[string]any)
	content, _ := resp["content"].(map[string]any)
	mt := strings.TrimSpace(strings.Split(contentType, ";")[0])
	if len(body) == 0 || !strings.Contains(mt, "json") || mt == "application/x-ndjson" {
		return
	}
	if _, ok := content[mt]; !ok {
		t.Errorf("contract: %s %d returned undocumented content type %q", opID, status, mt)
		return
	}
	ptr := specURL + "#/paths/" + escapePointer(tpl) + "/" + strings.ToLower(method) + "/responses/" + code + "/content/" + escapePointer(mt) + "/schema"
	contractMu.Lock()
	sch := contractSch[ptr]
	if sch == nil {
		var err error
		if sch, err = contractC.Compile(ptr); err != nil {
			contractMu.Unlock()
			t.Errorf("contract: compile schema for %s %d: %v", opID, status, err)
			return
		}
		contractSch[ptr] = sch
	}
	contractMu.Unlock()
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		t.Errorf("contract: %s %d returned invalid JSON: %v", opID, status, err)
		return
	}
	if err := sch.Validate(inst); err != nil {
		t.Errorf("contract: response of %s %d violates the OpenAPI schema:\n%v\nbody: %.600s", opID, status, err, body)
	}
}

// Client is an API client that validates every response against the OpenAPI contract.
type Client struct {
	T         testing.TB
	Base      string
	HTTP      *http.Client
	Workspace string
	Token     string
	Headers   map[string]string
}

// NewClient returns an unauthenticated client with its own cookie jar.
func (e *Env) NewClient() *Client {
	jar, _ := cookiejar.New(nil)
	return &Client{T: e.T, Base: e.BaseURL, HTTP: &http.Client{Jar: jar, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// WithToken returns a client that authenticates with an API token.
func (c *Client) WithToken(token string) *Client {
	return &Client{T: c.T, Base: c.Base, HTTP: &http.Client{Timeout: 30 * time.Second}, Token: token}
}

// Resp is an API response.
type Resp struct {
	T      testing.TB
	Status int
	Header http.Header
	Raw    []byte
	what   string
}

// Do performs an API request below /api/v1 and validates the response contract.
func (c *Client) Do(method, path string, body any) *Resp {
	c.T.Helper()
	var rdr io.Reader
	if body != nil {
		switch b := body.(type) {
		case string:
			rdr = strings.NewReader(b)
		case []byte:
			rdr = bytes.NewReader(b)
		default:
			raw, err := json.Marshal(body)
			if err != nil {
				c.T.Fatal(err)
			}
			rdr = bytes.NewReader(raw)
		}
	}
	req, err := http.NewRequest(method, c.Base+"/api/v1"+path, rdr)
	if err != nil {
		c.T.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if c.Workspace != "" {
		req.Header.Set("X-WrongEndpoint-Workspace", c.Workspace)
	}
	for k, v := range c.Headers {
		req.Header.Set(k, v)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		c.T.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	plain := path
	if i := strings.IndexByte(plain, '?'); i >= 0 {
		plain = plain[:i]
	}
	validateContract(c.T, method, plain, resp.StatusCode, resp.Header.Get("Content-Type"), raw)
	return &Resp{T: c.T, Status: resp.StatusCode, Header: resp.Header, Raw: raw, what: method + " " + path}
}

func (c *Client) Get(path string) *Resp             { c.T.Helper(); return c.Do("GET", path, nil) }
func (c *Client) Post(path string, body any) *Resp  { c.T.Helper(); return c.Do("POST", path, body) }
func (c *Client) Patch(path string, body any) *Resp { c.T.Helper(); return c.Do("PATCH", path, body) }
func (c *Client) Delete(path string) *Resp          { c.T.Helper(); return c.Do("DELETE", path, nil) }

// Want fails the test unless the status matches.
func (r *Resp) Want(status int) *Resp {
	r.T.Helper()
	if r.Status != status {
		r.T.Fatalf("%s: status %d, want %d\n%.800s", r.what, r.Status, status, r.Raw)
	}
	return r
}

// JSON decodes the body into v.
func (r *Resp) JSON(v any) *Resp {
	r.T.Helper()
	if err := json.Unmarshal(r.Raw, v); err != nil {
		r.T.Fatalf("%s: decode response: %v\n%.400s", r.what, err, r.Raw)
	}
	return r
}

// Map decodes the body as a JSON object.
func (r *Resp) Map() map[string]any {
	r.T.Helper()
	var m map[string]any
	r.JSON(&m)
	return m
}

// Str returns a top-level string field.
func (r *Resp) Str(key string) string {
	r.T.Helper()
	v, _ := r.Map()[key].(string)
	return v
}

// Items returns the items of a page.
func (r *Resp) Items() []map[string]any {
	r.T.Helper()
	var p struct {
		Items []map[string]any `json:"items"`
	}
	r.JSON(&p)
	return p.Items
}

// List decodes a JSON array of objects.
func (r *Resp) List() []map[string]any {
	r.T.Helper()
	var l []map[string]any
	r.JSON(&l)
	return l
}

// Code returns the error code of a problem response.
func (r *Resp) Code() string { return r.Str("code") }

// Setup creates the first account and returns a signed-in client bound to its workspace.
func (e *Env) Setup() *Client {
	e.T.Helper()
	c := e.NewClient()
	me := c.Post("/auth/setup", map[string]any{"setup_token": e.Cfg.SetupToken, "email": "owner@example.com", "name": "Owner",
		"password": "correct horse battery", "workspace_name": "Acme"}).Want(200).Map()
	c.Workspace = me["workspaces"].([]any)[0].(map[string]any)["id"].(string)
	return c
}

// Eventually polls fn until it returns true or the timeout elapses.
func Eventually(t testing.TB, timeout time.Duration, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if fn() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for: %s", timeout, what)
		}
		time.Sleep(25 * time.Millisecond)
	}
}
