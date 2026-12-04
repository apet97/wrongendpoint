// Package ingest receives webhook requests, stores them durably and schedules deliveries.
//
// Durability contract: a request is acknowledged with the endpoint's configured response
// only after the event row and all of its delivery rows have been committed by PostgreSQL
// in a single transaction. If the commit fails, the sender receives 503 and should retry.
package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/wrongendpoint/wrongendpoint/internal/config"
	"github.com/wrongendpoint/wrongendpoint/internal/delivery"
	"github.com/wrongendpoint/wrongendpoint/internal/ids"
	"github.com/wrongendpoint/wrongendpoint/internal/live"
	"github.com/wrongendpoint/wrongendpoint/internal/metrics"
	"github.com/wrongendpoint/wrongendpoint/internal/redact"
	"github.com/wrongendpoint/wrongendpoint/internal/rules"
	"github.com/wrongendpoint/wrongendpoint/internal/schema"
	"github.com/wrongendpoint/wrongendpoint/internal/signature"
	"github.com/wrongendpoint/wrongendpoint/internal/store"
	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

// Service is the ingest pipeline.
type Service struct {
	cfg      *config.Config
	store    *store.Store
	notifier *live.Notifier
	log      *slog.Logger
	Usage    *UsageTracker

	mu      sync.RWMutex
	byToken map[string]*endpointConfig
	misses  map[string]time.Time
}

// New builds the ingest service.
func New(cfg *config.Config, st *store.Store, notifier *live.Notifier, log *slog.Logger) *Service {
	return &Service{cfg: cfg, store: st, notifier: notifier, log: log.With("component", "ingest"),
		Usage: NewUsageTracker(st, log), byToken: map[string]*endpointConfig{}, misses: map[string]time.Time{}}
}

type compiledRoute struct {
	store.IngestRoute
	filter *rules.CompiledFilter
}

// endpointConfig is the cached, precompiled configuration of one endpoint.
type endpointConfig struct {
	store.IngestEndpoint
	secrets   []signature.Secret
	routes    []compiledRoute
	schema    *schema.Schema
	schemaErr string
	limiter   *rate.Limiter
	maxBody   int
	loadedAt  time.Time
}

const (
	configTTL   = 30 * time.Second
	missTTL     = 10 * time.Second
	maxMissKeys = 50_000
)

// Invalidate drops cached configuration. key is "endpoint:<id>", "workspace:<id>" or "*".
func (s *Service) Invalidate(key string) {
	kind, id, _ := strings.Cut(key, ":")
	s.mu.Lock()
	defer s.mu.Unlock()
	for token, c := range s.byToken {
		if key == "*" || (kind == "endpoint" && c.ID == id) || (kind == "workspace" && c.WorkspaceID == id) {
			delete(s.byToken, token)
		}
	}
	if key == "*" {
		s.misses = map[string]time.Time{}
	}
}

var errUnknownEndpoint = errors.New("unknown endpoint")

func (s *Service) config(ctx context.Context, token string) (*endpointConfig, error) {
	now := time.Now()
	s.mu.RLock()
	c := s.byToken[token]
	missUntil, missed := s.misses[token]
	s.mu.RUnlock()
	if c != nil && now.Sub(c.loadedAt) < configTTL {
		return c, nil
	}
	if missed && now.Before(missUntil) {
		return nil, errUnknownEndpoint
	}
	c, err := s.load(ctx, token)
	s.mu.Lock()
	defer s.mu.Unlock()
	if errors.Is(err, store.ErrNotFound) {
		if len(s.misses) > maxMissKeys {
			s.misses = map[string]time.Time{}
		}
		s.misses[token] = now.Add(missTTL)
		return nil, errUnknownEndpoint
	}
	if err != nil {
		return nil, err
	}
	// Keep the limiter of the previous configuration so reloads do not reset the bucket.
	if old := s.byToken[token]; old != nil && old.limiter.Limit() == c.limiter.Limit() {
		c.limiter = old.limiter
	}
	s.byToken[token] = c
	return c, nil
}

func (s *Service) load(ctx context.Context, token string) (*endpointConfig, error) {
	ep, err := s.store.IngestEndpointByToken(ctx, token)
	if err != nil {
		return nil, err
	}
	c := &endpointConfig{IngestEndpoint: *ep, loadedAt: time.Now()}
	if ep.Verification.Provider != "" && ep.Verification.Provider != signature.None {
		if c.secrets, err = s.store.ActiveEndpointSecrets(ctx, ep.WorkspaceID, ep.ID); err != nil {
			return nil, err
		}
	}
	routes, err := s.store.IngestRoutes(ctx, ep.WorkspaceID, ep.ID, s.cfg.DestinationVerification == "required")
	if err != nil {
		return nil, err
	}
	for _, r := range routes {
		f, err := rules.CompileFilter(r.Filter)
		if err != nil {
			// Saved routes are validated on write; a route that no longer compiles is skipped.
			s.log.Warn("route filter does not compile; route skipped", "route_id", r.ID, "error", err)
			continue
		}
		c.routes = append(c.routes, compiledRoute{IngestRoute: r, filter: f})
	}
	if ep.RequestSchema != nil {
		if c.schema, err = schema.Compile(ep.RequestSchema); err != nil {
			c.schemaErr = err.Error()
		}
	}
	perSec := ep.WsIngestRate
	if ep.RateLimitPerSec != nil && *ep.RateLimitPerSec < perSec {
		perSec = *ep.RateLimitPerSec
	}
	c.limiter = rate.NewLimiter(rate.Limit(perSec), max(perSec, 10))
	c.maxBody = min(ep.WsMaxBodyBytes, s.cfg.MaxBodyBytes)
	if ep.MaxBodyBytes != nil && *ep.MaxBodyBytes < c.maxBody {
		c.maxBody = *ep.MaxBodyBytes
	}
	return c, nil
}

// Request is an inbound request in transport-independent form.
type Request struct {
	Method     string
	Path       string // path below the endpoint URL, escaped as received
	RawQuery   string
	Headers    []api.Header
	Body       []byte
	RemoteAddr string
	Host       string
	Proto      string
	TLS        bool
	Origin     string // ingest | api | test | demo
	RequestID  string
}

// HeaderValue returns the first value of a request header (case-insensitive).
func (r *Request) HeaderValue(name string) string { return r.header(name) }

func (r *Request) header(name string) string {
	for _, h := range r.Headers {
		if strings.EqualFold(h.Name, name) {
			return h.Value
		}
	}
	return ""
}

// Result is what the sender receives.
type Result struct {
	EventID      string
	Status       int
	Headers      map[string]string
	Body         string
	DelayMs      int
	Verification string
	SchemaStatus string
	Accepted     bool
	RouteCount   int
	// ErrorCode is set when the request was refused by WrongEndpoint itself.
	ErrorCode  string
	RetryAfter int
}

func refuse(status int, code, message string) Result {
	return Result{Status: status, ErrorCode: code, Body: fmt.Sprintf(`{"error":{"code":%q,"message":%q}}`, code, message),
		Headers: map[string]string{"Content-Type": "application/json"}}
}

// Lookup resolves an endpoint token and returns the body size limit for it, or a refusal.
func (s *Service) Lookup(ctx context.Context, token string) (maxBody int, refusal *Result) {
	c, err := s.config(ctx, token)
	if errors.Is(err, errUnknownEndpoint) {
		r := refuse(http.StatusNotFound, "endpoint_not_found", "No endpoint exists at this URL.")
		return 0, &r
	}
	if err != nil {
		s.log.Error("load endpoint configuration", "error", err)
		r := refuse(http.StatusServiceUnavailable, "unavailable", "The service is temporarily unavailable. Retry the request.")
		r.RetryAfter = 5
		return 0, &r
	}
	return c.maxBody, nil
}

// sanitize makes a string storable as PostgreSQL text: valid UTF-8 without NUL.
func sanitize(s string) string {
	if strings.IndexByte(s, 0) >= 0 {
		s = strings.ReplaceAll(s, "\x00", "\uFFFD")
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

// Capture runs the pipeline for one request: limits, verification, validation, routing,
// durable storage. It never returns an error; refusals are expressed in the Result.
func (s *Service) Capture(ctx context.Context, token string, req *Request) Result {
	start := time.Now()
	res := s.capture(ctx, token, req, start)
	result := "accepted"
	switch {
	case res.ErrorCode != "":
		result = res.ErrorCode
	case !res.Accepted:
		result = "rejected"
	}
	metrics.IngestRequests.WithLabelValues(result).Inc()
	if res.EventID != "" {
		metrics.IngestDuration.Observe(time.Since(start).Seconds())
		metrics.IngestBytes.Add(float64(len(req.Body)))
	}
	return res
}

func (s *Service) capture(ctx context.Context, token string, req *Request, now time.Time) Result {
	c, err := s.config(ctx, token)
	if errors.Is(err, errUnknownEndpoint) {
		return refuse(http.StatusNotFound, "endpoint_not_found", "No endpoint exists at this URL.")
	}
	if err != nil {
		s.log.Error("load endpoint configuration", "error", err)
		r := refuse(http.StatusServiceUnavailable, "unavailable", "The service is temporarily unavailable. Retry the request.")
		r.RetryAfter = 5
		return r
	}
	switch {
	case c.WorkspaceExpired:
		return refuse(http.StatusGone, "workspace_expired", "This workspace has expired.")
	case c.ArchivedAt != nil:
		return refuse(http.StatusGone, "endpoint_archived", "This endpoint is archived.")
	case c.Paused:
		r := refuse(http.StatusServiceUnavailable, "endpoint_paused", "This endpoint is paused.")
		r.RetryAfter = 60
		return r
	case len(req.Body) > c.maxBody:
		return refuse(http.StatusRequestEntityTooLarge, "payload_too_large", fmt.Sprintf("The request body exceeds the limit of %d bytes.", c.maxBody))
	case !c.limiter.Allow():
		r := refuse(http.StatusTooManyRequests, "rate_limited", "This endpoint is receiving requests too quickly.")
		r.RetryAfter = 1
		return r
	case !s.Usage.Allow(ctx, c.WorkspaceID, c.WsMaxEvents, c.WsMaxStorage, len(req.Body)):
		return refuse(http.StatusInsufficientStorage, "quota_exceeded", "The workspace storage quota is exhausted. Delete events or raise the quota.")
	}

	ev := &store.EventRow{WorkspaceID: c.WorkspaceID, Headers: req.Headers, Body: req.Body}
	ev.ID = ids.New()
	ev.Source = "endpoint"
	ev.EndpointID = &c.ID
	ev.Origin = req.Origin
	if ev.Origin == "" {
		ev.Origin = "ingest"
	}
	ev.ReceivedAt = now.UTC()
	ev.Method = sanitize(req.Method)
	ev.Path = sanitize(req.Path)
	ev.Query = sanitize(req.RawQuery)
	ev.ContentType = sanitize(req.header("Content-Type"))
	ev.BodySize = len(req.Body)
	ev.RemoteAddr = req.RemoteAddr
	ev.Host = sanitize(req.Host)
	ev.Proto = req.Proto
	ev.TLS = req.TLS
	ev.UserAgent = sanitize(req.header("User-Agent"))
	ev.RequestID = req.RequestID
	for i := range ev.Headers {
		ev.Headers[i].Name = sanitize(ev.Headers[i].Name)
		ev.Headers[i].Value = sanitize(ev.Headers[i].Value)
	}
	if ev.Body == nil {
		ev.Body = []byte{}
	}

	res := Result{EventID: ev.ID, Status: c.ResponseStatus, Headers: c.ResponseHeaders, Body: c.ResponseBody, DelayMs: c.ResponseDelayMs, Accepted: true}

	// 1. Signature verification on the original bytes.
	ev.VerificationStatus = signature.StatusNone
	if c.Verification.Provider != "" && c.Verification.Provider != signature.None {
		out := signature.Verify(c.Verification, c.secrets, signature.Request{Header: req.header, Body: req.Body}, now)
		ev.Verification, ev.VerificationStatus = &out, out.Status
		if c.RejectInvalid && out.Status != signature.StatusValid {
			res.Accepted = false
			res.Status = http.StatusUnauthorized
			res.Headers = map[string]string{"Content-Type": "application/json"}
			res.Body = `{"error":{"code":"signature_verification_failed","message":"The request signature could not be verified."}}`
		}
	}

	// 2. Schema validation of JSON bodies.
	ev.SchemaStatus = "none"
	switch {
	case c.schemaErr != "":
		ev.SchemaStatus, ev.SchemaErrors = "skipped", []string{"the endpoint schema does not compile: " + c.schemaErr}
	case c.schema != nil:
		mt, _, _ := mime.ParseMediaType(ev.ContentType)
		if len(req.Body) == 0 || !(mt == "application/json" || strings.HasSuffix(mt, "+json") || mt == "") {
			ev.SchemaStatus, ev.SchemaErrors = "skipped", []string{"the body is not JSON"}
		} else if violations := c.schema.ValidateBytes(req.Body); len(violations) > 0 {
			ev.SchemaStatus, ev.SchemaErrors = "invalid", violations
		} else {
			ev.SchemaStatus = "valid"
		}
	}

	// 3. Routing. Loop protection: a request that already travelled through too many
	// WrongEndpoint hops is recorded but not forwarded again.
	var deliveries []store.NewDelivery
	if hops := delivery.Hops(req.header); hops >= delivery.MaxHops {
		res.Accepted = false
		res.Status = http.StatusLoopDetected
		res.Headers = map[string]string{"Content-Type": "application/json"}
		res.Body = `{"error":{"code":"loop_detected","message":"The request was forwarded through too many WrongEndpoint endpoints."}}`
	} else if res.Accepted && len(c.routes) > 0 {
		in := ev.Input()
		for _, r := range c.routes {
			if !r.filter.Match(ctx, in, nil) {
				continue
			}
			for _, d := range r.Destinations {
				if !d.Usable {
					continue
				}
				nd := store.NewDelivery{
					ID: ids.New(), EventID: ev.ID, DestinationID: d.ID, RouteID: &r.ID, Trigger: "route",
					MaxAttempts: d.RetryPolicy.MaxAttempts,
					DeadlineAt:  now.Add(time.Duration(d.RetryPolicy.MaxAgeSeconds) * time.Second),
				}
				if nd.MaxAttempts < 1 {
					nd.MaxAttempts = 1
				}
				if !r.Transform.IsZero() {
					t := r.Transform
					nd.Transform = &t
				}
				deliveries = append(deliveries, nd)
			}
		}
	}
	ev.Accepted = res.Accepted
	ev.ResponseStatus = res.Status
	ev.ResponseDelayMs = res.DelayMs
	ev.RouteCount = len(deliveries)
	res.Verification, res.SchemaStatus, res.RouteCount = ev.VerificationStatus, ev.SchemaStatus, len(deliveries)

	// 4. Durable commit: event and deliveries in one transaction.
	ev.SearchText = redact.SearchText(ev.Path, ev.Query, ev.Headers, ev.Body)
	if err := s.store.InsertEventWithDeliveries(ctx, ev, deliveries); err != nil {
		s.log.Error("store event", "error", err, "endpoint_id", c.ID, "workspace_id", c.WorkspaceID)
		r := refuse(http.StatusServiceUnavailable, "unavailable", "The event could not be stored. Retry the request.")
		r.RetryAfter = 5
		return r
	}

	// 5. Post-commit, best-effort notifications.
	s.Usage.Add(c.WorkspaceID, 1, int64(len(req.Body)))
	s.notifier.EventCommitted(c.WorkspaceID, ev.ID)
	if len(deliveries) > 0 {
		s.notifier.JobsQueued()
	}
	return res
}

// blockedResponseHeaders can never be set by endpoint or mock configuration because they
// would affect the browser security state of the origin that serves them.
var blockedResponseHeaders = map[string]bool{
	"Set-Cookie": true, "Set-Cookie2": true, "Content-Security-Policy": true, "Content-Security-Policy-Report-Only": true,
	"Strict-Transport-Security": true, "Clear-Site-Data": true, "Service-Worker-Allowed": true, "X-Frame-Options": true,
	"Content-Length": true, "Transfer-Encoding": true, "Connection": true, "Keep-Alive": true, "Upgrade": true, "Trailer": true,
	"Public-Key-Pins": true, "Alt-Svc": true, "Nel": true, "Report-To": true, "Reporting-Endpoints": true, "Origin-Agent-Cluster": true,
	"Cross-Origin-Opener-Policy": true, "Cross-Origin-Embedder-Policy": true, "Permissions-Policy": true, "Date": true,
}

// ResponseHeaderAllowed reports whether a user-configured response header may be served.
func ResponseHeaderAllowed(name string) bool {
	return rules.ValidHeaderName(name) && !blockedResponseHeaders[http.CanonicalHeaderKey(name)]
}

// WriteUntrusted writes a user-configured response with the headers that isolate it from
// the application origin: it can never run script with access to the UI's cookies.
func WriteUntrusted(w http.ResponseWriter, status int, headers map[string]string, body []byte, extra map[string]string) {
	h := w.Header()
	for name, value := range headers {
		if ResponseHeaderAllowed(name) && rules.ValidHeaderValue(value) {
			h.Set(name, value)
		}
	}
	for name, value := range extra {
		h.Set(name, value)
	}
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cross-Origin-Resource-Policy", "cross-origin")
	if h.Get("Cache-Control") == "" {
		h.Set("Cache-Control", "no-store")
	}
	if h.Get("Content-Type") == "" && len(body) > 0 {
		h.Set("Content-Type", "text/plain; charset=utf-8")
	}
	if status < 100 || status > 599 {
		status = 200
	}
	w.WriteHeader(status)
	if status != http.StatusNoContent && status != http.StatusNotModified && status >= 200 {
		w.Write(body) //nolint:errcheck
	}
}
