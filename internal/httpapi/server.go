// Package httpapi serves the public REST API, the live stream, the ingest and mock
// endpoints and the embedded web application.
package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"reflect"
	"runtime/debug"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/wrongendpoint/wrongendpoint/internal/auth"
	"github.com/wrongendpoint/wrongendpoint/internal/config"
	"github.com/wrongendpoint/wrongendpoint/internal/db"
	"github.com/wrongendpoint/wrongendpoint/internal/ids"
	"github.com/wrongendpoint/wrongendpoint/internal/ingest"
	"github.com/wrongendpoint/wrongendpoint/internal/live"
	"github.com/wrongendpoint/wrongendpoint/internal/metrics"
	"github.com/wrongendpoint/wrongendpoint/internal/mock"
	"github.com/wrongendpoint/wrongendpoint/internal/netutil"
	"github.com/wrongendpoint/wrongendpoint/internal/outbound"
	"github.com/wrongendpoint/wrongendpoint/internal/store"
)

// APIVersion is the version of the REST contract.
const APIVersion = "1.0.0"

// Server holds the dependencies of the HTTP layer.
type Server struct {
	cfg      *config.Config
	store    *store.Store
	hub      *live.Hub
	notifier *live.Notifier
	ingest   *ingest.Service
	mocks    *mock.Service
	outbound *outbound.Client
	log      *slog.Logger
	static   fs.FS

	api          huma.API
	ops          []OperationInfo
	loginLimiter *netutil.KeyedLimiter
	demoLimiter  *netutil.KeyedLimiter
	apiLimiter   *netutil.KeyedLimiter
	ready        func(context.Context) error
}

// OperationInfo describes a registered API operation (used by tests and documentation).
type OperationInfo struct {
	ID     string
	Method string
	Path   string
	Perm   auth.Permission
}

// Deps are the collaborators of the server.
type Deps struct {
	Config   *config.Config
	Store    *store.Store
	Hub      *live.Hub
	Notifier *live.Notifier
	Ingest   *ingest.Service
	Mocks    *mock.Service
	Outbound *outbound.Client
	Log      *slog.Logger
	Static   fs.FS // built web application; nil serves the API only
}

// New builds a server and registers every operation.
func New(d Deps) *Server {
	s := &Server{
		cfg: d.Config, store: d.Store, hub: d.Hub, notifier: d.Notifier, ingest: d.Ingest, mocks: d.Mocks,
		outbound: d.Outbound, log: d.Log.With("component", "http"), static: d.Static,
		loginLimiter: netutil.NewKeyedLimiter(0.2, 10, 100_000), // 10 attempts, then one per 5 s
		demoLimiter:  netutil.NewKeyedLimiter(1.0/60, 3, 100_000),
	}
	rate := d.Config.APIRatePerSec
	if rate <= 0 {
		rate = 50
	}
	s.apiLimiter = netutil.NewKeyedLimiter(float64(rate), 4*rate, 100_000)
	s.ready = func(ctx context.Context) error {
		cur, want, err := db.SchemaVersion(ctx, s.store.Pool)
		if err != nil {
			return err
		}
		if cur != want {
			return fmt.Errorf("schema version %d, expected %d", cur, want)
		}
		return nil
	}
	return s
}

// Operations lists every registered API operation.
func (s *Server) Operations() []OperationInfo { return s.ops }

// OpenAPI returns the generated OpenAPI document.
func (s *Server) OpenAPI() *huma.OpenAPI { return s.api.OpenAPI() }

const workspaceHeader = "X-Wrongendpoint-Workspace"

const apiDescription = `REST API of WrongEndpoint, a webhook engineering and API debugging platform.

## Authentication

Send an API token as a bearer credential: ` + "`Authorization: Bearer we_...`" + `. A token belongs to one
workspace and carries scopes; its permissions never exceed the current role of the user who created it.
The web application uses a session cookie together with the ` + "`X-WrongEndpoint-Workspace`" + ` header.

## Errors

Errors use ` + "`application/problem+json`" + ` (RFC 9457) with a stable ` + "`code`" + ` and the ` + "`request_id`" + ` of the request.
Resources that belong to another workspace are reported as ` + "`404 not_found`" + `.

## Pagination

Collections are ordered newest first and use cursor pagination: pass ` + "`next_cursor`" + ` of one page as
` + "`cursor`" + ` to get the next page. ` + "`limit`" + ` accepts 1 to 200 (default 50).

## Idempotency

POST operations that create resources or trigger deliveries accept an ` + "`Idempotency-Key`" + ` header
(up to 200 characters). A repeated request with the same key and body returns the stored response
for 24 hours; the same key with a different body is rejected with ` + "`409 idempotency_key_reused`" + `.

## Limits

API requests are limited per client address (default 50 per second, burst 200; operators can change it). Request bodies are limited
to 1 MiB unless an operation documents otherwise. Rate-limited requests receive ` + "`429`" + ` with ` + "`Retry-After`" + `.
`

// Handler builds the root HTTP handler.
func (s *Server) Handler() http.Handler {
	apiMux := http.NewServeMux()
	hc := huma.DefaultConfig("WrongEndpoint API", APIVersion)
	hc.CreateHooks = nil // no $schema links in response bodies
	hc.DocsPath = ""     // the web application renders the interactive reference
	hc.OpenAPIPath = "/openapi"
	hc.SchemasPath = ""
	hc.Info.Description = apiDescription
	hc.Info.License = &huma.License{Name: "Apache-2.0", Identifier: "Apache-2.0"}
	hc.Servers = []*huma.Server{{URL: "/api/v1", Description: "This installation"}}
	hc.Components.Schemas = huma.NewMapRegistry("#/components/schemas/", schemaNamer)
	hc.Components.SecuritySchemes = map[string]*huma.SecurityScheme{
		"bearerAuth":    {Type: "http", Scheme: "bearer", Description: "API token (we_...)."},
		"sessionCookie": {Type: "apiKey", In: "cookie", Name: sessionCookie, Description: "Browser session. Requires the X-WrongEndpoint-Workspace header for workspace operations."},
	}
	s.api = humago.NewWithPrefix(apiMux, "/api/v1", hc)
	s.api.UseMiddleware(s.authorize, s.idempotency)
	s.registerAll()
	apiMux.HandleFunc("GET /api/v1/stream", s.handleStream)
	apiMux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, r, newError(http.StatusNotFound, "", "No such API operation."))
	})

	// Cross-origin protection for cookie-authenticated requests (Sec-Fetch-Site / Origin).
	// Requests that carry an Authorization header have no ambient credentials and are exempt.
	cop := http.NewCrossOriginProtection()
	_ = cop.AddTrustedOrigin(s.cfg.BaseURL.Scheme + "://" + s.cfg.BaseURL.Host)
	cop.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeError(w, r, newError(http.StatusForbidden, "cross_origin_request", "Cross-origin requests with cookies are not allowed."))
	}))
	apiHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := infoFrom(r.Context())
		if !s.apiLimiter.Allow(info.IP) {
			w.Header().Set("Retry-After", "1")
			writeError(w, r, newError(http.StatusTooManyRequests, "", "Too many requests. Slow down."))
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if r.Header.Get("Authorization") != "" {
			apiMux.ServeHTTP(w, r)
			return
		}
		cop.Handler(apiMux).ServeHTTP(w, r)
	})

	root := http.NewServeMux()
	root.Handle("/api/", apiHandler)
	root.Handle("/in/", s.ingest.Handler())
	root.Handle("/mock/", s.mocks.Handler())
	root.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok"}`)) //nolint:errcheck
	})
	root.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		w.Header().Set("Content-Type", "application/json")
		if err := s.ready(ctx); err != nil {
			s.log.Warn("readiness check failed", "error", err)
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"status":"unavailable"}`)) //nolint:errcheck
			return
		}
		w.Write([]byte(`{"status":"ready"}`)) //nolint:errcheck
	})
	root.Handle("GET /metrics", s.metricsHandler())
	if s.cfg.Demo {
		root.Handle("/demo/sink/", demoSink())
	}
	root.Handle("/", s.spaHandler())
	return s.outer(root)
}

// schemaNames gives public names to types whose Go names are too generic for an API contract.
var schemaNames = map[string]string{
	"Policy": "VerificationPolicy", "Outcome": "VerificationOutcome", "Filter": "RouteFilter", "Transform": "RouteTransform",
	"Conditions": "MockConditions", "TestOut": "DestinationTestResult", "BulkDeleteOut": "DeleteEventsResult",
	"CreateWsInBody": "CreateWorkspaceRequest", "PatchWsInBody": "UpdateWorkspaceRequest", "InviteInBody": "CreateInvitationRequest",
	"PatchMemberInBody": "UpdateMemberRequest", "ProjectInBody": "CreateProjectRequest", "PatchProjectInBody": "UpdateProjectRequest",
	"BulkDeleteInBody": "DeleteEventsRequest", "VerifyInBody": "VerifyEventRequest", "RunInBody": "RunTestCaseRequest",
	"ResetInBody": "ResetMockRequest", "AddSecretInBody": "AddEndpointSecretRequest",
}

func schemaNamer(t reflect.Type, hint string) string {
	name := huma.DefaultSchemaNamer(t, hint)
	if renamed, ok := schemaNames[name]; ok {
		return renamed
	}
	if strings.HasSuffix(name, "InBody") {
		return strings.TrimSuffix(name, "InBody") + "Request"
	}
	return name
}

// metricsHandler serves Prometheus metrics. With WE_METRICS_TOKEN set, the token is
// required; otherwise only loopback clients may scrape.
func (s *Server) metricsHandler() http.Handler {
	h := promhttp.HandlerFor(metrics.Registry, promhttp.HandlerOpts{})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.MetricsToken != "" {
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.cfg.MetricsToken)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		} else if ip := netutil.ClientIP(r, nil); ip != "127.0.0.1" && ip != "::1" {
			http.Error(w, "metrics are available from loopback only; set WE_METRICS_TOKEN to scrape remotely", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// outer is the outermost middleware: request identifiers, panic recovery, host separation,
// security headers and access logging.
func (s *Server) outer(next http.Handler) http.Handler {
	ingestHost := strings.ToLower(s.cfg.IngestBaseURL.Host)
	separate := s.cfg.SeparateIngestOrigin()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		reqID := r.Header.Get("X-Request-Id")
		if len(reqID) < 8 || len(reqID) > 64 || strings.ContainsAny(reqID, " \r\n\"") {
			reqID = "req_" + ids.Token(10)
		}
		w.Header().Set("X-Request-Id", reqID)
		info := &requestInfo{ID: reqID, IP: netutil.ClientIP(r, s.cfg.TrustedProxies), UserAgent: r.UserAgent(), Secure: netutil.ForwardedTLS(r, s.cfg.TrustedProxies)}
		r = r.WithContext(context.WithValue(r.Context(), infoKey, info))
		sw := &statusWriter{ResponseWriter: w}

		defer func() {
			if rec := recover(); rec != nil {
				if rec == http.ErrAbortHandler {
					panic(rec)
				}
				s.log.Error("panic in handler", "panic", fmt.Sprint(rec), "stack", string(debug.Stack()), "request_id", reqID)
				if sw.status == 0 {
					writeError(sw, r, newError(http.StatusInternalServerError, "", "An internal error occurred."))
				}
			}
			untrusted := strings.HasPrefix(r.URL.Path, "/in/") || strings.HasPrefix(r.URL.Path, "/mock/")
			if strings.HasPrefix(r.URL.Path, "/api/") {
				class := fmt.Sprintf("%dxx", sw.status/100)
				metrics.HTTPRequests.WithLabelValues(r.Method, class).Inc()
			}
			if !untrusted || s.log.Enabled(r.Context(), slog.LevelDebug) {
				lvl := slog.LevelInfo
				if untrusted || r.URL.Path == "/healthz" || r.URL.Path == "/readyz" || r.URL.Path == "/metrics" || !strings.HasPrefix(r.URL.Path, "/api/") {
					lvl = slog.LevelDebug
				}
				// Paths can contain endpoint tokens; log the route group only for untrusted traffic.
				path := r.URL.Path
				if untrusted {
					path = path[:strings.Index(path[1:], "/")+2] + "…"
				}
				s.log.Log(r.Context(), lvl, "request", "method", r.Method, "path", path, "status", sw.status,
					"duration_ms", time.Since(start).Milliseconds(), "request_id", reqID, "ip", info.IP)
			}
		}()

		untrusted := strings.HasPrefix(r.URL.Path, "/in/") || strings.HasPrefix(r.URL.Path, "/mock/") || strings.HasPrefix(r.URL.Path, "/demo/sink/")
		if separate {
			onIngestHost := strings.EqualFold(r.Host, ingestHost)
			probe := r.URL.Path == "/healthz" || r.URL.Path == "/readyz"
			if onIngestHost != untrusted && !probe {
				http.NotFound(sw, r)
				return
			}
		}
		if !untrusted {
			h := sw.Header()
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("Referrer-Policy", "same-origin")
			h.Set("X-Frame-Options", "DENY")
			h.Set("Cross-Origin-Opener-Policy", "same-origin")
			h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'; object-src 'none'")
			if info.Secure {
				h.Set("Strict-Transport-Security", "max-age=31536000")
			}
		}
		next.ServeHTTP(sw, r)
	})
}

// writeError writes an API error outside of Huma handlers.
func writeError(w http.ResponseWriter, r *http.Request, e *Error) {
	if info := infoFrom(r.Context()); info != nil {
		e.RequestID = info.ID
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(e.Status)
	json.NewEncoder(w).Encode(e) //nolint:errcheck
}

// spaHandler serves the embedded web application with history-API fallback.
func (s *Server) spaHandler() http.Handler {
	if s.static == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			fmt.Fprintln(w, "WrongEndpoint API server. The web application is not embedded in this build.")
		})
	}
	files := http.FileServerFS(s.static)
	index, _ := fs.ReadFile(s.static, "index.html")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		p := strings.TrimPrefix(r.URL.Path, "/")
		if p != "" && p != "index.html" {
			if st, err := fs.Stat(s.static, p); err == nil && !st.IsDir() {
				if strings.HasPrefix(p, "assets/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				}
				files.ServeHTTP(w, r)
				return
			}
			if strings.HasPrefix(p, "assets/") || strings.Contains(p[strings.LastIndex(p, "/")+1:], ".") {
				http.NotFound(w, r)
				return
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(index) //nolint:errcheck
	})
}

// ---------------------------------------------------------------- registration helpers

type opOption func(*huma.Operation)

func status(code int) opOption      { return func(o *huma.Operation) { o.DefaultStatus = code } }
func describe(text string) opOption { return func(o *huma.Operation) { o.Description = text } }
func maxBody(n int64) opOption      { return func(o *huma.Operation) { o.MaxBodyBytes = n } }
func idempotent() opOption          { return func(o *huma.Operation) { o.Metadata["idempotent"] = true } }

var (
	permPublic  = auth.Permission{Public: true}
	permAccount = auth.Permission{Account: true}
)

func perm(role, scope string) auth.Permission { return auth.Permission{Role: role, Scope: scope} }

// reg registers one operation. Every operation must declare its permission; the
// authorization middleware refuses operations without one.
func reg[I, O any](s *Server, method, path, id, tag, summary string, p auth.Permission, h func(context.Context, *I) (*O, error), opts ...opOption) {
	op := huma.Operation{
		OperationID: id, Method: method, Path: path, Summary: summary, Tags: []string{tag},
		Metadata: map[string]any{"perm": p}, Extensions: map[string]any{},
	}
	permText := ""
	switch {
	case p.Public:
		op.Security = []map[string][]string{}
	case p.Account:
		op.Security = []map[string][]string{{"sessionCookie": {}}}
		permText = "Requires a signed-in user session."
	default:
		op.Security = []map[string][]string{{"bearerAuth": {}}, {"sessionCookie": {}}}
		permText = fmt.Sprintf("Requires workspace role `%s` or higher. API tokens need the `%s` scope.", p.Role, p.Scope)
		if p.Scope == "" {
			permText = fmt.Sprintf("Requires workspace role `%s` or higher. Any API token of the workspace can call it.", p.Role)
		}
		op.Extensions["x-required-role"] = p.Role
		op.Extensions["x-required-scope"] = p.Scope
	}
	for _, o := range opts {
		o(&op)
	}
	switch {
	case op.Description == "":
		op.Description = permText
	case permText != "":
		op.Description += "\n\n" + permText
	}
	if _, ok := op.Metadata["idempotent"]; ok {
		op.Parameters = append(op.Parameters, &huma.Param{Name: "Idempotency-Key", In: "header",
			Description: "Makes the request safe to retry. See the Idempotency section.", Schema: &huma.Schema{Type: "string", MaxLength: ptr(200)}})
	}
	s.ops = append(s.ops, OperationInfo{ID: id, Method: method, Path: path, Perm: p})
	huma.Register(s.api, op, h)
}

func ptr[T any](v T) *T { return &v }

// Out is a response with a JSON body.
type Out[T any] struct {
	Body T
}

func out[T any](v T) *Out[T] { return &Out[T]{Body: v} }

// IDIn addresses one resource.
type IDIn struct {
	ID string `path:"id" format:"uuid" doc:"Resource identifier."`
}

// PageIn carries the pagination parameters.
type PageIn struct {
	Cursor string `query:"cursor" format:"uuid" doc:"Cursor returned as next_cursor by the previous page."`
	Limit  int    `query:"limit" minimum:"1" maximum:"200" default:"50" doc:"Maximum number of items."`
}

func (p PageIn) params() store.PageParams { return store.PageParams{Cursor: p.Cursor, Limit: p.Limit} }
