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
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/apet97/wrongendpoint/internal/app"
	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/httpapi"
	"github.com/apet97/wrongendpoint/internal/testutil/fixture"
)

// NewDatabase gives each test a private schema in the supplied fixture DB.
func NewDatabase(t testing.TB) string {
	t.Helper()
	raw := os.Getenv("WE_TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("integration test requires an allocated WE_TEST_DATABASE_URL")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	uri, cleanup, err := fixture.Schema(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := cleanup(ctx); err != nil {
			t.Error(err)
		}
	})
	return uri
}

type Env struct {
	T       testing.TB
	App     *app.App
	Cfg     *config.Config
	BaseURL string
	DBURL   string
	// ControlServer marks an external server built from another revision.
	// Its responses are not checked against this revision's OpenAPI contract.
	ControlServer bool
	stop          context.CancelFunc
	done          chan struct{}
}

type Options struct {
	DBURL  string
	Config func(*config.Config)
	Engine delivery.Config
	Quiet  bool
	Log    *slog.Logger
	// DetachedRuntime shares continuity with a serve subprocess started by the test.
	DetachedRuntime bool
	// HandlerOnly serves the API without application background tasks.
	HandlerOnly bool
}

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

func Start(t testing.TB, o Options) *Env {
	t.Helper()
	if o.DBURL == "" {
		o.DBURL = NewDatabase(t)
	}
	cfg := BaseConfig(o.DBURL)
	if o.DetachedRuntime {
		cfg.ContinuityDirectory = t.TempDir()
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base, _ := url.Parse("http://" + ln.Addr().String())
	cfg.BaseURL, cfg.IngestBaseURL = base, base
	if o.Config != nil {
		o.Config(cfg)
	}
	if o.HandlerOnly {
		cfg.Role = "api"
	}
	cfg.DatabaseURL, err = fixture.ApplicationURL(t.Context(), cfg.DatabaseURL)
	if err != nil {
		ln.Close()
		t.Fatal(err)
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
	if o.Log != nil {
		log = o.Log
	}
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
	env := &Env{T: t, App: a, Cfg: cfg, BaseURL: base.String(), DBURL: cfg.DatabaseURL, stop: cancel, done: make(chan struct{})}
	if o.HandlerOnly {
		server := &httptest.Server{Listener: ln, Config: &http.Server{Handler: a.Server.Handler(ln.Addr())}}
		server.Start()
		env.stop = func() {
			cancel()
			server.Close()
			close(env.done)
		}
		t.Cleanup(env.Stop)
		return env
	}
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

var (
	contractOnce sync.Once
	contractDoc  map[string]any
	contractC    *jsonschema.Compiler
	contractErr  error
	contractMu   sync.Mutex
	contractSch  = map[string]*jsonschema.Schema{}
	Covered      sync.Map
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

func validateContract(t testing.TB, method, path string, status int, contentType string, body []byte) string {
	contractOnce.Do(loadContract)
	if contractErr != nil {
		t.Fatalf("load OpenAPI contract: %v", contractErr)
	}
	tpl, op := matchOperation(method, path)
	if op == nil {
		t.Errorf("contract: %s request not described by the OpenAPI document", method)
		return method
	}
	opID, _ := op["operationId"].(string)
	Covered.Store(fmt.Sprintf("%s %d", opID, status), true)
	responses, _ := op["responses"].(map[string]any)
	code := fmt.Sprint(status)
	if _, ok := responses[code]; !ok {
		if _, ok := responses["default"]; !ok {
			t.Errorf("contract: %s returned undocumented status %d", opID, status)
			return opID
		}
		code = "default"
	}
	resp, _ := responses[code].(map[string]any)
	content, _ := resp["content"].(map[string]any)
	mt := strings.TrimSpace(strings.Split(contentType, ";")[0])
	if len(body) == 0 || !strings.Contains(mt, "json") || mt == "application/x-ndjson" {
		return opID
	}
	if _, ok := content[mt]; !ok {
		t.Errorf("contract: %s %d returned undocumented content type", opID, status)
		return opID
	}
	ptr := specURL + "#/paths/" + escapePointer(tpl) + "/" + strings.ToLower(method) + "/responses/" + code + "/content/" + escapePointer(mt) + "/schema"
	contractMu.Lock()
	sch := contractSch[ptr]
	if sch == nil {
		var err error
		if sch, err = contractC.Compile(ptr); err != nil {
			contractMu.Unlock()
			t.Errorf("contract: compile schema for %s %d: %v", opID, status, err)
			return opID
		}
		contractSch[ptr] = sch
	}
	contractMu.Unlock()
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		t.Errorf("contract: %s %d returned invalid JSON", opID, status)
		return opID
	}
	if err := sch.Validate(inst); err != nil {
		t.Errorf("contract: response of %s %d violates the OpenAPI schema", opID, status)
	}
	return opID
}

type Client struct {
	T         testing.TB
	Base      string
	HTTP      *http.Client
	Workspace string
	Token     string
	Headers   map[string]string
	control   bool
}

func (e *Env) NewClient() *Client {
	jar, _ := cookiejar.New(nil)
	return &Client{T: e.T, Base: e.BaseURL, control: e.ControlServer, HTTP: &http.Client{Jar: jar, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (c *Client) WithToken(token string) *Client {
	return &Client{T: c.T, Base: c.Base, HTTP: &http.Client{Timeout: 30 * time.Second}, Token: token, control: c.control}
}

type Resp struct {
	T      testing.TB
	Status int
	Header http.Header
	Raw    []byte
	what   string
}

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
		c.T.Fatal("invalid fixture request")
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
		c.T.Fatalf("%s fixture request failed", method)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	plain := path
	if i := strings.IndexByte(plain, '?'); i >= 0 {
		plain = plain[:i]
	}
	operation := method + " control server request"
	if !c.control {
		operation = validateContract(c.T, method, plain, resp.StatusCode, resp.Header.Get("Content-Type"), raw)
	}
	return &Resp{T: c.T, Status: resp.StatusCode, Header: resp.Header, Raw: raw, what: operation}
}

func (c *Client) Get(path string) *Resp             { c.T.Helper(); return c.Do("GET", path, nil) }
func (c *Client) Post(path string, body any) *Resp  { c.T.Helper(); return c.Do("POST", path, body) }
func (c *Client) Patch(path string, body any) *Resp { c.T.Helper(); return c.Do("PATCH", path, body) }
func (c *Client) Delete(path string) *Resp          { c.T.Helper(); return c.Do("DELETE", path, nil) }

func (r *Resp) Want(status int) *Resp {
	r.T.Helper()
	if r.Status != status {
		r.T.Fatalf("%s: status %d, want %d", r.what, r.Status, status)
	}
	return r
}

func (r *Resp) JSON(v any) *Resp {
	r.T.Helper()
	if err := json.Unmarshal(r.Raw, v); err != nil {
		r.T.Fatalf("%s: invalid JSON response", r.what)
	}
	return r
}

func (r *Resp) Map() map[string]any {
	r.T.Helper()
	var m map[string]any
	r.JSON(&m)
	return m
}

func (r *Resp) Str(key string) string {
	r.T.Helper()
	v, _ := r.Map()[key].(string)
	return v
}

func (r *Resp) Items() []map[string]any {
	r.T.Helper()
	var p struct {
		Items []map[string]any `json:"items"`
	}
	r.JSON(&p)
	return p.Items
}

func (r *Resp) List() []map[string]any {
	r.T.Helper()
	var l []map[string]any
	r.JSON(&l)
	return l
}

func (r *Resp) Code() string { return r.Str("code") }

func (e *Env) Setup() *Client {
	e.T.Helper()
	c := e.NewClient()
	me := c.Post("/auth/setup", map[string]any{"setup_token": e.Cfg.SetupToken, "email": "owner@example.com", "name": "Owner",
		"password": "correct horse battery", "workspace_name": "Acme"}).Want(200).Map()
	c.Workspace = me["workspaces"].([]any)[0].(map[string]any)["id"].(string)
	return c
}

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
