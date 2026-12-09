package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"reflect"
	"runtime/debug"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/ingest"
	"github.com/apet97/wrongendpoint/internal/live"
	"github.com/apet97/wrongendpoint/internal/metrics"
	"github.com/apet97/wrongendpoint/internal/mock"
	"github.com/apet97/wrongendpoint/internal/netutil"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/store"
)

const APIVersion = "1.0.0"

type Server struct {
	oidc     issuerRuntime
	cfg      *config.Config
	store    *store.Store
	hub      *live.Hub
	notifier *live.Notifier
	ingest   *ingest.Service
	mocks    *mock.Service
	outbound *outbound.Client
	log      *slog.Logger
	static   fs.FS

	connectorDrivers []connectors.Driver
	listenerAddr     netip.AddrPort
	api              huma.API
	ops              []OperationInfo
	loginLimiter     *netutil.KeyedLimiter
	demoLimiter      *netutil.KeyedLimiter
	apiLimiter       *netutil.KeyedLimiter
	ready            func(context.Context) error
	telemetry        *metrics.Telemetry
}

type OperationInfo struct {
	preview bool
	ID      string
	Method  string
	Path    string
	Perm    auth.Permission
}

func readOnlyComputation(op *huma.Operation) bool {
	if offline, _ := op.Metadata["offline"].(bool); offline {
		return true
	}
	switch op.OperationID {
	case "preview-route", "infer-event-schema", "verify-mock-requests", "validate-schema", "preview-replay", "preview-delivery-request":
		return true
	}
	return false
}

func approvalWrite(method string, preview bool) bool {
	return method != http.MethodGet && method != http.MethodHead && !preview
}

func (op OperationInfo) allows(p *auth.Principal) bool {
	if p == nil || !p.Allows(op.Perm) {
		return false
	}
	return !p.ApprovalRequired || !approvalWrite(op.Method, op.preview) || approvable(op.ID)
}

type Deps struct {
	Config    *config.Config
	Store     *store.Store
	Hub       *live.Hub
	Notifier  *live.Notifier
	Ingest    *ingest.Service
	Mocks     *mock.Service
	Outbound  *outbound.Client
	Log       *slog.Logger
	Static    fs.FS
	Telemetry *metrics.Telemetry
}

func New(d Deps) *Server {
	s := &Server{telemetry: d.Telemetry,
		cfg: d.Config, store: d.Store, hub: d.Hub, notifier: d.Notifier, ingest: d.Ingest, mocks: d.Mocks,
		outbound: d.Outbound, log: d.Log.With("component", "http"), static: d.Static,
		loginLimiter: netutil.NewKeyedLimiter(0.2, 10, 100_000),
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

func (s *Server) Operations() []OperationInfo { return s.ops }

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
(up to 200 characters). A repeated request with the same key and request returns the stored response
for up to 24 hours. The same key with a different request returns ` + "`409 idempotency_key_reused`" + `.
A replay key stays reserved while its deliveries are open and for at least 24 hours after they complete.
If the response has expired, the reserved key returns ` + "`409 idempotency_response_unavailable`" + `.

## Limits

API requests are limited per client address (default 50 per second, burst 200; operators can change it). Request bodies are limited
to 1 MiB unless an operation documents otherwise. Rate-limited requests receive ` + "`429`" + ` with ` + "`Retry-After`" + `.
`

func (s *Server) Handler(listener net.Addr) http.Handler {
	if tcp, ok := listener.(*net.TCPAddr); ok {
		s.listenerAddr = tcp.AddrPort()
	}
	apiMux := http.NewServeMux()
	hc := huma.DefaultConfig("WrongEndpoint API", APIVersion)
	hc.CreateHooks = nil
	hc.DocsPath = ""
	hc.OpenAPIPath = "/openapi"
	hc.SchemasPath = ""
	hc.Info.Description = apiDescription
	hc.Info.License = &huma.License{Name: "Apache-2.0", Identifier: "Apache-2.0"}
	hc.Servers = []*huma.Server{{URL: "/api/v1", Description: "This installation"}}
	hc.Components.Schemas = huma.NewMapRegistry("#/components/schemas/", schemaNamer)
	hc.Components.SecuritySchemes = map[string]*huma.SecurityScheme{
		"subscriberCapability": {Type: "apiKey", In: "header", Name: "Authorization", Description: "Subscriber followed by a customer portal credential."},
		"tunnelEnrollment":     {Type: "apiKey", In: "header", Name: "Authorization", Description: "Tunnel-Enrollment followed by a named tunnel enrollment credential."},
		"tunnelSession":        {Type: "apiKey", In: "header", Name: "Authorization", Description: "Tunnel-Session followed by a current named tunnel session credential."},
		"bearerAuth":           {Type: "http", Scheme: "bearer", Description: "API token (we_...)."},
		"sessionCookie":        {Type: "apiKey", In: "cookie", Name: sessionCookie, Description: "Browser session. Requires the X-WrongEndpoint-Workspace header for workspace operations."},
	}
	s.api = humago.NewWithPrefix(apiMux, "/api/v1", hc)
	s.api.UseMiddleware(s.authorize, s.idempotency)
	s.registerAll()
	compact, guide := s.agentDocs()
	apiMux.HandleFunc("GET /api/v1/stream", s.handleStream)
	apiMux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, r, newError(http.StatusNotFound, "", "No such API operation."))
	})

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
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/openapi.json" && r.URL.Query().Get("compact") == "true" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(compact)
			return
		}
		if r.Header.Get("Authorization") != "" {
			apiMux.ServeHTTP(w, r)
			return
		}
		cop.Handler(apiMux).ServeHTTP(w, r)
	})

	root := &RouteMux{}
	root.Handle("GET /llms.txt", appPolicy("guide"), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, guide)
	}))
	root.Handle("/api/", appPolicy("api"), apiHandler)
	root.Handle("/in/", publicPolicy("capture"), s.ingest.Handler(requestTransport, func(ctx context.Context, trailer http.Header) int {
		info := infoFrom(ctx)
		return info.OmittedHeaders + stripPlatformHeaders(info.DataCredentials.WithCookies(trailer.Values("Cookie")), trailer)
	}))
	root.Handle("/heartbeat/{capability}", publicPolicy("heartbeat"), http.HandlerFunc(s.handleHeartbeat))
	root.Handle("/status/{capability}", publicPolicy("status-page"), http.HandlerFunc(s.handleStatusPage))
	root.Handle("/mock/", publicPolicy("mock"), s.mocks.Handler(requestTransport))
	root.Handle("/api/v1/proxy/{id}/forward", proxyPolicy, http.HandlerFunc(s.handleProxy))
	root.Handle("GET /healthz", probePolicy, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok"}`)) //nolint:errcheck
	}))
	root.Handle("GET /readyz", probePolicy, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	}))
	root.Handle("GET /metrics", appPolicy("metrics"), s.metricsHandler())
	sink := http.NotFoundHandler()
	if s.cfg.Demo {
		sink = demoSink()
	}
	root.Handle("/demo/sink/", publicPolicy("demo-sink"), sink)
	root.Handle("/internal/", closedPolicy, http.NotFoundHandler())
	root.Handle("/internal/return/{endpoint}", returnPolicy, http.HandlerFunc(s.handleSelfReturn))
	root.Handle("/", appPolicy("spa"), s.spaHandler())
	return s.outer(root)
}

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

func (s *Server) metricsHandler() http.Handler {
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
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		snapshot, err := s.store.DeliveryMetrics(ctx)
		if err != nil {
			http.Error(w, "cluster metrics unavailable", http.StatusServiceUnavailable)
			return
		}
		cluster := prometheus.NewRegistry()
		cluster.MustRegister(clusterDeliveryCollector{snapshot})
		promhttp.HandlerFor(prometheus.Gatherers{metrics.Registry, cluster}, promhttp.HandlerOpts{}).ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status       int
	sandbox      bool
	proxyFraming bool
	fence        func() error
}

func (w *statusWriter) WriteHeader(code int) {
	if w.fence != nil && w.fence() != nil {
		panic(http.ErrAbortHandler)
	}
	if w.sandbox {
		headers := w.Header()
		trailers, length := headers.Values("Trailer"), headers.Get("Content-Length")
		ingest.ProtectResponse(headers)
		if w.proxyFraming {
			if len(trailers) > 0 {
				headers["Trailer"] = trailers
			}
			if length != "" {
				headers.Set("Content-Length", length)
			}
		}
	}
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.fence != nil {
		if err := w.fence(); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Flush() { _ = w.FlushError() }

func (w *statusWriter) FlushError() error {
	if w.fence != nil && w.fence() != nil {
		panic(http.ErrAbortHandler)
	}
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func requestTransport(ctx context.Context) (ip string, secure bool) {
	info := infoFrom(ctx)
	return info.IP, info.Secure
}

func metricMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions:
		return method
	default:
		return "OTHER"
	}
}

func (s *Server) outer(routes *RouteMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		route, pattern := routes.resolve(r)
		reqID := "req_" + ids.Token(10)
		w.Header().Set("X-Request-Id", reqID)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		sw := &statusWriter{ResponseWriter: w, sandbox: true}
		if s.store != nil && s.store.RuntimeFence != nil {
			if err := s.store.RuntimeFence.Check(); err != nil {
				http.Error(sw, "primary authority unavailable", http.StatusServiceUnavailable)
				return
			}
			sw.fence = s.store.RuntimeFence.Check
		}
		omitted := 0
		defer func() {
			if rec := recover(); rec != nil {
				if rec == http.ErrAbortHandler {
					panic(rec)
				}
				s.log.Error("panic in handler", "stack", string(debug.Stack()), "request_id", reqID)
				if sw.status == 0 {
					writeError(sw, r, newError(http.StatusInternalServerError, "", "An internal error occurred."))
				}
			}
			level := slog.LevelDebug
			if route != nil && route.policy.Action == "api" {
				level = slog.LevelInfo
				metrics.HTTPRequests.WithLabelValues(metricMethod(r.Method), fmt.Sprintf("%dxx", sw.status/100)).Inc()
				s.telemetry.Observe("http.request", start)
			}
			// Only the registered pattern is loggable. Even trusted URLs can contain invitations.
			s.log.Log(r.Context(), level, "request", "route", pattern, "status", sw.status,
				"duration_ms", time.Since(start).Milliseconds(), "request_id", reqID, "omitted_fields", omitted)
		}()
		if route == nil || !route.policy.allowsHost(s.cfg, r.Host) || route.policy == closedPolicy {
			http.NotFound(sw, r)
			return
		}
		info := &requestInfo{ID: reqID, IP: netutil.ClientIP(r, s.cfg.TrustedProxies), Secure: netutil.ForwardedTLS(r, s.cfg.TrustedProxies)}
		p := route.policy
		if p == returnPolicy {
			info.ReturnEnvelope = r.Header.Values(outbound.HeaderSelfReturn)
			r.Header.Del(outbound.HeaderSelfReturn)
		}
		if p.Credentials == "strip" {
			credentials := s.cfg.DataCredentials().WithCookies(r.Header.Values("Cookie"))
			if p.Action == "heartbeat" || p.Action == "status-page" {
				if r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.RawPath != "" || legacyReturn(r) {
					http.NotFound(sw, r)
					return
				}
				if !s.apiLimiter.Allow(info.IP) {
					sw.WriteHeader(http.StatusTooManyRequests)
					return
				}
			} else if credentials.ProtectedTarget(r.URL) {
				http.Error(sw, "protected request target", http.StatusBadRequest)
				return
			}
			if p.Action == "mock" && (len(r.Header.Values(outbound.HeaderSelfReturn)) != 0 || (s.requireVerified() && legacyReturn(r))) {
				http.NotFound(sw, r)
				return
			}
			if p.Action == "capture" && legacyReturn(r) {
				http.Error(sw, "forwarded capture refused", http.StatusLoopDetected)
				return
			}
			omitted = stripPlatformHeaders(credentials, r.Header)
			info.DataCredentials, info.OmittedHeaders = credentials, omitted
		}
		sw.sandbox = p.Response == "sandbox"
		sw.proxyFraming = p == proxyPolicy
		info.UserAgent = r.UserAgent()
		r = r.WithContext(context.WithValue(r.Context(), infoKey, info))
		if !sw.sandbox {
			h := sw.Header()
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("X-Frame-Options", "DENY")
			h.Set("Cross-Origin-Opener-Policy", "same-origin")
			h.Set("Cross-Origin-Embedder-Policy", "require-corp")
			h.Set("Cross-Origin-Resource-Policy", "same-origin")
			h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
			h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data: blob:; font-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'; object-src 'none'")
			if info.Secure {
				h.Set("Strict-Transport-Security", "max-age=31536000")
			}
		}
		// ServeMux supplies PathValue and Pattern to the selected handler.
		routes.mux.ServeHTTP(sw, r)
		if sw.status == 0 {
			sw.WriteHeader(http.StatusOK)
		}
	})
}

func writeError(w http.ResponseWriter, r *http.Request, e *Error) {
	if info := infoFrom(r.Context()); info != nil {
		e.RequestID = info.ID
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(e.Status)
	json.NewEncoder(w).Encode(e) //nolint:errcheck
}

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
		w.Header().Set("Cache-Control", "no-store")
		w.Write(index) //nolint:errcheck
	})
}

type opOption func(*huma.Operation)

func status(code int) opOption      { return func(o *huma.Operation) { o.DefaultStatus = code } }
func describe(text string) opOption { return func(o *huma.Operation) { o.Description = text } }
func maxBody(n int64) opOption      { return func(o *huma.Operation) { o.MaxBodyBytes = n } }
func idempotent() opOption          { return func(o *huma.Operation) { o.Metadata["idempotent"] = true } }

var (
	permPublic  = auth.Permission{Public: true}
	permAccount = auth.Permission{Account: true}
)

func sessionPerm(role, scope string) auth.Permission {
	return auth.Permission{Role: role, Scope: scope, Principal: auth.UserPrincipal}
}

func perm(role, scope string) auth.Permission { return auth.Permission{Role: role, Scope: scope} }

func reg[I, O any](s *Server, method, path, id, tag, summary string, p auth.Permission, h func(context.Context, *I) (*O, error), opts ...opOption) {
	op := huma.Operation{
		OperationID: id, Method: method, Path: path, Summary: summary, Tags: []string{tag},
		Metadata: map[string]any{"perm": p}, Extensions: map[string]any{},
	}
	permText := ""
	switch {
	case p.Capability != "":
		op.Security = []map[string][]string{{p.Capability: {}}}
		op.Extensions["x-capability-auth"] = p.Capability
	case p.Public:
		op.Security = []map[string][]string{}
	case p.Account:
		op.Security = []map[string][]string{{"sessionCookie": {}}}
		permText = "Requires a signed-in user session."
		if p.InstanceAdmin {
			permText = "Requires the instance administrator's user session."
			op.Extensions["x-instance-admin"] = true
		}
	default:
		op.Security = []map[string][]string{{"bearerAuth": {}}, {"sessionCookie": {}}}
		permText = fmt.Sprintf("Requires workspace role `%s` or higher. API tokens need the `%s` scope.", p.Role, p.Scope)
		if p.Scope == "" {
			permText = fmt.Sprintf("Requires workspace role `%s` or higher. Any API token of the workspace can call it.", p.Role)
		}
		if p.Principal == auth.UserPrincipal {
			op.Security = []map[string][]string{{"sessionCookie": {}}}
			permText = fmt.Sprintf("Requires a signed-in user with workspace role `%s` or higher.", p.Role)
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
	if approvable(id) {
		op.Parameters = append(op.Parameters, &huma.Param{Name: approvalHeader, In: "header", Description: "Single-use independent approval for this exact request. Required for agent writes and bulk replay.", Schema: &huma.Schema{Type: "string"}})
	}
	s.ops = append(s.ops, OperationInfo{ID: id, Method: method, Path: path, Perm: p, preview: readOnlyComputation(&op)})
	huma.Register(s.api, op, h)
}

func ptr[T any](v T) *T { return &v }

type Out[T any] struct {
	Body T
}

func out[T any](v T) *Out[T] { return &Out[T]{Body: v} }

type IDIn struct {
	ID string `path:"id" format:"uuid" doc:"Resource identifier."`
}

type PageIn struct {
	Cursor string `query:"cursor" format:"uuid" doc:"Cursor returned as next_cursor by the previous page."`
	Limit  int    `query:"limit" minimum:"1" maximum:"200" default:"50" doc:"Maximum number of items."`
}

func (p PageIn) params() store.PageParams { return store.PageParams{Cursor: p.Cursor, Limit: p.Limit} }
