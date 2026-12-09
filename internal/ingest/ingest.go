package ingest

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/time/rate"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/live"
	"github.com/apet97/wrongendpoint/internal/metrics"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/schema"
	"github.com/apet97/wrongendpoint/internal/signature"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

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

func New(cfg *config.Config, st *store.Store, notifier *live.Notifier, log *slog.Logger) *Service {
	return &Service{cfg: cfg, store: st, notifier: notifier, log: log.With("component", "ingest"),
		Usage: NewUsageTracker(st, log), byToken: map[string]*endpointConfig{}, misses: map[string]time.Time{}}
}

type compiledRoute struct {
	store.IngestRoute
	filter *rules.CompiledFilter
}

type endpointConfig struct {
	store.IngestEndpoint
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

func (s *Service) config(ctx context.Context, token string, fresh bool) (*endpointConfig, error) {
	now := time.Now()
	s.mu.RLock()
	c := s.byToken[token]
	missUntil, missed := s.misses[token]
	s.mu.RUnlock()
	if !fresh && c != nil && now.Sub(c.loadedAt) < configTTL {
		return c, nil
	}
	if !fresh && missed && now.Before(missUntil) {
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
	routes, err := s.store.IngestRoutes(ctx, ep.WorkspaceID, ep.ID, s.cfg.DestinationVerification == "required")
	if err != nil {
		return nil, err
	}
	s.compileRoutes(c, routes)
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

func (s *Service) compileRoutes(c *endpointConfig, routes []store.IngestRoute) {
	for _, r := range routes {
		profile := r.CELMode
		if r.Gateway.Active() {
			profile = rules.StrictCEL
		}
		f, err := rules.CompileFilterProfile(r.Filter, profile)
		if err != nil {
			s.log.Warn("route filter does not compile; route skipped", "route_id", r.ID, "error", err)
			continue
		}
		c.routes = append(c.routes, compiledRoute{IngestRoute: r, filter: f})
	}
}

type Request struct {
	InternalWorkflow bool
	HasBody          bool
	AfterCommit      func(func())
	Trailers         []api.Header
	OmittedFields    int
	ForceQuery       bool
	TokenOnlyPath    bool
	PublicResponse   bool
	WireURI          string
	Method           string
	Path             string
	RawQuery         string
	Headers          []api.Header
	Body             []byte
	RemoteAddr       string
	Host             string
	Proto            string
	TLS              bool
	Origin           string
	RequestID        string
	ActorUserID      string
	ActorKind        string
	ActorID          string
	Return           *store.ReturnRequest
}

func (r *Request) HeaderValue(name string) string { return r.header(name) }

func (r *Request) header(name string) string {
	for _, h := range r.Headers {
		if strings.EqualFold(h.Name, name) {
			return h.Value
		}
	}
	return ""
}

type Result struct {
	settleBy     *time.Time
	prepared     *preparedResponse
	workspaceID  string
	EventID      string
	Status       int
	Headers      map[string]string
	Body         string
	DelayMs      int
	Verification string
	SchemaStatus string
	Accepted     bool
	RouteCount   int
	ErrorCode    string
	RetryAfter   int
}

func refuse(status int, code, message string) Result {
	return Result{Status: status, ErrorCode: code, Body: fmt.Sprintf(`{"error":{"code":%q,"message":%q}}`, code, message),
		Headers: map[string]string{"Content-Type": "application/json"}}
}

func addressDenied() Result {
	return refuse(http.StatusForbidden, "ip_not_allowed", "The client address is not in the endpoint IP allowlist.")
}
func (s *Service) checkAddress(ctx context.Context, c *endpointConfig, token, ip string) *Result {
	err := s.store.CheckEndpointIP(ctx, c.WorkspaceID, c.ID, token, ip)
	if err == nil {
		return nil
	}
	var r Result
	switch {
	case errors.Is(err, store.ErrIPDenied):
		r = addressDenied()
	case errors.Is(err, store.ErrNotFound):
		r = refuse(http.StatusNotFound, "endpoint_not_found", "No endpoint exists at this URL.")
	default:
		r = refuse(http.StatusServiceUnavailable, "unavailable", "The endpoint IP policy is unavailable.")
		r.RetryAfter = 5
	}
	return &r
}

func (s *Service) Lookup(ctx context.Context, token, ip string) (maxBody int, refusal *Result) {
	c, err := s.config(ctx, token, false)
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
	if denied := s.checkAddress(ctx, c, token, ip); denied != nil {
		return 0, denied
	}
	return c.maxBody, nil
}

func sanitize(s string) string {
	if strings.IndexByte(s, 0) >= 0 {
		s = strings.ReplaceAll(s, "\x00", "\uFFFD")
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

func (s *Service) Capture(ctx context.Context, token string, req *Request) Result {
	res, _ := s.CaptureAuthorized(ctx, token, req, nil)
	return res
}

// CaptureAuthorized loads a fresh configuration before the final approval
// check. The capture uses that same configuration after authorization.
func (s *Service) CaptureAuthorized(ctx context.Context, token string, req *Request, authorize func(context.Context) error) (Result, error) {
	start := time.Now()
	c, loadErr := s.config(ctx, token, authorize != nil)
	if authorize != nil {
		if err := authorize(ctx); err != nil {
			return Result{}, err
		}
	}
	res := s.capture(ctx, token, req, start, c, loadErr, authorize != nil)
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
	return res, nil
}

func (s *Service) capture(ctx context.Context, token string, req *Request, now time.Time, c *endpointConfig, err error, pinDestinations bool) Result {
	if errors.Is(err, errUnknownEndpoint) {
		return refuse(http.StatusNotFound, "endpoint_not_found", "No endpoint exists at this URL.")
	}
	if err != nil {
		s.log.Error("load endpoint configuration", "error", err)
		r := refuse(http.StatusServiceUnavailable, "unavailable", "The service is temporarily unavailable. Retry the request.")
		r.RetryAfter = 5
		return r
	}
	if req.WireURI == "" {
		if denied := s.checkAddress(ctx, c, token, req.RemoteAddr); denied != nil {
			return *denied
		}
	}
	switch {
	case c.WorkspaceExpired:
		return refuse(http.StatusGone, "workspace_expired", "This workspace has expired.")
	case c.ExpiresAt != nil && !c.ExpiresAt.After(now):
		return refuse(http.StatusGone, "endpoint_expired", "This endpoint has expired.")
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

	ev := &store.EventRow{WorkspaceID: c.WorkspaceID, Headers: req.Headers, Body: req.Body, ActorUserID: req.ActorUserID, ActorKind: req.ActorKind, ActorID: req.ActorID, CaptureToken: token}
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

	res := Result{EventID: ev.ID, workspaceID: c.WorkspaceID, Status: c.ResponseStatus, Headers: c.ResponseHeaders, Body: c.ResponseBody, DelayMs: c.ResponseDelayMs, Accepted: true}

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

	var revision *int64
	if pinDestinations {
		revision = &c.ApprovalRevision
	}
	initial := res
	err = s.store.AdmitEndpointCapture(ctx, ev, revision, req.Return, func(txCtx context.Context, verification store.CaptureVerification) ([]store.NewDelivery, error) {
		if verification.Revision != c.ApprovalRevision {
			current := *c
			current.routes = nil
			routes, err := s.store.IngestRoutes(txCtx, c.WorkspaceID, c.ID, s.cfg.DestinationVerification == "required")
			if err != nil {
				return nil, err
			}
			s.compileRoutes(&current, routes)
			c = &current
		}
		res = initial
		deliveries := s.planCapture(txCtx, token, req, c, ev, &res, verification, pinDestinations)
		res.prepared = res.prepare(req.Method, req.RequestID)
		captureExchange(req, ev, res)
		return deliveries, nil
	})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrWorkspaceExpired):
			return refuse(http.StatusGone, "workspace_expired", "This workspace has expired.")
		case errors.Is(err, store.ErrEndpointArchived):
			return refuse(http.StatusGone, "endpoint_archived", "This endpoint is archived.")
		case errors.Is(err, store.ErrEndpointPaused):
			r := refuse(http.StatusServiceUnavailable, "endpoint_paused", "This endpoint is paused.")
			r.RetryAfter = 60
			return r
		}
		if errors.Is(err, store.ErrEndpointExpired) {
			return refuse(http.StatusGone, "endpoint_expired", "This endpoint has expired.")
		}
		if errors.Is(err, store.ErrReturnDenied) || errors.Is(err, store.ErrNotFound) {
			return refuse(http.StatusNotFound, "endpoint_not_found", "No endpoint exists at this URL.")
		}
		if errors.Is(err, store.ErrGatewayCapacity) {
			r := refuse(http.StatusTooManyRequests, "gateway_capacity", "The gateway is at capacity.")
			r.RetryAfter = 5
			return r
		}
		if errors.Is(err, store.ErrCaptureBudget) {
			return refuse(http.StatusInsufficientStorage, "quota_exceeded", "The workspace storage quota is exhausted. Delete events or raise the quota.")
		}
		if errors.Is(err, store.ErrConflict) {
			return refuse(http.StatusConflict, "precondition_failed", "The reviewed configuration changed before capture.")
		}
		if errors.Is(err, store.ErrIPDenied) {
			return addressDenied()
		}
		s.log.Error("store event", "error", err, "endpoint_id", c.ID, "workspace_id", c.WorkspaceID)
		r := refuse(http.StatusServiceUnavailable, "unavailable", "The event could not be stored. Retry the request.")
		r.RetryAfter = 5
		return r
	}

	res.settleBy = ev.ResponseSettleBy
	res.RouteCount = ev.RouteCount
	committed := func() {
		s.Usage.Add(c.WorkspaceID, 1, int64(len(req.Body)+ev.ExchangeBytes))
		s.notifier.EventCommitted(c.WorkspaceID, ev.ID)
		if res.RouteCount > 0 {
			s.notifier.JobsQueued()
		}
	}
	if req.AfterCommit != nil {
		req.AfterCommit(committed)
	} else {
		committed()
	}
	return res
}

func (s *Service) planCapture(ctx context.Context, token string, req *Request, c *endpointConfig, ev *store.EventRow, res *Result,
	verification store.CaptureVerification, pinDestinations bool) []store.NewDelivery {
	ev.VerificationStatus = signature.StatusNone
	policy := verification.Policy
	unsigned := policy.Provider == "" || policy.Provider == signature.None
	signatureAllowsRouting := ev.Origin == "ingest"
	if !unsigned {
		rawURL := ""
		if signature.URLBound(policy.Provider) {
			uri := req.WireURI
			if uri == "" {
				uri = "/in/" + token + req.Path
				if req.RawQuery != "" {
					uri += "?" + req.RawQuery
				}
			}
			rawURL = s.cfg.IngestBaseURL.String() + uri
		}
		out := signature.Verify(policy, verification.Keys, signature.Request{URL: rawURL, Header: req.header, Body: req.Body}, verification.At)
		ev.Verification, ev.VerificationStatus = &out, out.Status
		// Test keys can exercise signature verification but cannot establish
		// that a request came from a production producer.
		signatureAllowsRouting = out.Status == signature.StatusValid && out.MatchedSecretUseClass == "verification_only" && ev.Origin == "ingest"
		if verification.RejectInvalid && out.Status != signature.StatusValid {
			res.Accepted = false
			res.Status = http.StatusUnauthorized
			res.Headers = map[string]string{"Content-Type": "application/json"}
			res.Body = `{"error":{"code":"signature_verification_failed","message":"The request signature could not be verified."}}`
		}
	}

	var deliveries []store.NewDelivery
	if hops := delivery.Hops(req.header); hops >= delivery.MaxHops {
		res.Accepted = false
		res.Status = http.StatusLoopDetected
		res.Headers = map[string]string{"Content-Type": "application/json"}
		res.Body = `{"error":{"code":"loop_detected","message":"The request was forwarded through too many WrongEndpoint endpoints."}}`
	} else if res.Accepted && !verification.DiagnosticOnly && len(c.routes) > 0 && (req.Return == nil || !req.Return.Diagnostic) {
		in := ev.Input()
		var visible *rules.Input
		// The authenticated API action may reach an enrolled local receiver.
		// A consumed return envelope continues that same bounded lineage.
		localDispatch := unsigned && (ev.Origin == "api" && ev.ActorID != "" ||
			ev.Origin == "self_return" && req.Return != nil && ev.ExecutionRootID != "" &&
				(ev.ExecutionRootOrigin == "api" || ev.ExecutionRootOrigin == "ingest"))
		for _, r := range c.routes {
			// Compatibility deployments explicitly enable the legacy
			// unsigned API-send path through a route on a policy-free endpoint.
			routingAllowed := signatureAllowsRouting || ev.Origin == "api" && unsigned &&
				r.CELMode == rules.LegacyRouteCEL && s.cfg.DestinationVerification != "required"
			if !routingAllowed && !localDispatch && ev.Origin != "demo" {
				continue
			}
			input := in
			if r.Gateway.Active() {
				if visible == nil {
					projected := *ev
					projected.Headers = append([]api.Header(nil), ev.Headers...)
					projected.Project(verification.Redaction)
					projected.VerificationStatus = ev.VerificationStatus
					visible = projected.Input()
				}
				input = visible
			}
			if !r.filter.Match(ctx, input, nil) {
				continue
			}
			var gateway *store.GatewayAdmission
			if r.Gateway.Active() {
				key, keyOK := store.GatewayKey(ctx, r.Gateway.Key, input)
				if ref := r.Gateway.GroupMapping; ref != nil {
					projected, pins := store.CaptureMappingInput(ev, &verification.Redaction)
					mapped, err := s.store.EvaluateMapping(ctx, ev.WorkspaceID, *ref, projected.Body, projected.Vars(), pins, false)
					key, keyOK = store.GatewayKeyDigest(mapped.GroupingKey)
					keyOK = keyOK && err == nil
				}
				dedup, dedupOK := store.GatewayKey(ctx, r.Gateway.DedupKey, input)
				gateway = &store.GatewayAdmission{
					Policy: r.Gateway, Revision: r.Revision, Key: key, DedupKey: dedup, InvalidKey: !keyOK || !dedupOK,
				}
			}
			for _, d := range r.Destinations {
				// Server-seeded demonstrations may exercise the built-in sink.
				// A diagnostic signature never authorizes an external receiver.
				local := localDispatch && d.VerificationMethod == "local_enrollment"
				demo := ev.Origin == "demo" && d.VerificationMethod == "built_in_sink"
				if !d.Usable || !routingAllowed && !local && !demo {
					continue
				}
				nd := store.NewDelivery{
					ID: ids.New(), EventID: ev.ID, DestinationID: d.ID, RouteID: &r.ID, Trigger: "route",
					MaxAttempts: d.RetryPolicy.MaxAttempts,
					DeadlineAt:  ev.ReceivedAt.Add(time.Duration(d.RetryPolicy.MaxAgeSeconds) * time.Second),
				}
				if r.Gateway.Active() {
					if r.Gateway.Mode != "single" && (!signatureAllowsRouting || local || demo || d.VerificationMethod == "local_enrollment") {
						continue
					}
					nd.Gateway = gateway
				}
				if pinDestinations || r.Gateway.Active() {
					nd.DestinationVersion = &d.DispatchVersion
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
	eligibility := "diagnostic"
	switch {
	case !ev.Accepted:
		eligibility = "rejected"
	case ev.Origin != "ingest" || verification.DiagnosticOnly:
	case ev.VerificationStatus == signature.StatusNone:
		eligibility = "unsigned"
	case ev.VerificationStatus != signature.StatusValid:
		eligibility = "indeterminate"
	case signatureAllowsRouting:
		eligibility = "signed"
	}
	ev.CaptureEligibility = &eligibility
	ev.InternalWorkflow = req.InternalWorkflow && !verification.DiagnosticOnly && ev.Accepted && ev.ActorID != "" &&
		(ev.Origin == "api" || ev.Origin == "test") && (unsigned || ev.VerificationStatus == signature.StatusValid)
	return deliveries
}

func captureExchange(req *Request, ev *store.EventRow, res Result) {
	ev.ExchangeBytes = 0
	trailers := make([]api.Header, 0, len(req.Trailers))
	for _, h := range req.Trailers {
		trailers = append(trailers, api.Header{Name: sanitize(h.Name), Value: sanitize(h.Value)})
		ev.ExchangeBytes += len(h.Name) + len(h.Value)
	}
	ex := &api.CaptureExchange{RequestTrailers: trailers, OmittedFields: req.OmittedFields, ForceQuery: req.ForceQuery, TokenOnlyPath: req.TokenOnlyPath,
		RequestBodyState: "missing", ResponseBodyState: "missing"}
	if len(req.Body) > 0 || req.HasBody {
		ex.RequestBodyState = "available"
	}
	state := "available"
	if req.PublicResponse {
		state = "pending"
	}
	if req.Origin == "self_return" {
		if res.Accepted {
			ev.ResponseStatus = http.StatusNoContent
		}
	} else if res.Status >= 200 {
		ex.ResponseHeadersVersion = 1
		ex.ResponseDefaultType = res.prepared.defaultType
		for _, name := range sortedHeaderNames(res.prepared.configured) {
			for _, value := range res.prepared.configured[name] {
				ev.ExchangeBytes += len(name) + len(value)
				ex.ResponseHeaders = append(ex.ResponseHeaders, api.Header{Name: name, Value: value})
			}
		}
		if res.prepared.hasBody {
			data := api.EventBody{Size: len(res.prepared.body), Encoding: "utf8", Data: string(res.prepared.body)}
			if !utf8.Valid(res.prepared.body) {
				data.Data, data.Encoding = base64.StdEncoding.EncodeToString(res.prepared.body), "base64"
			}
			ex.ResponseBody = &data
			ex.ResponseBodyState = "available"
			ev.ExchangeBytes += len(data.Data)
		}
	} else {
		state = "unknown"
	}
	ev.Exchange, ev.ExchangeResponseState = ex, &state
}

func (s *Service) recordResponse(ctx context.Context, res Result, complete bool) {
	if res.EventID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	if err := s.store.SettleCaptureResponse(ctx, res.workspaceID, res.EventID, complete); err != nil {
		s.log.Warn("save capture response disposition", "event_id", res.EventID, "error", err)
	}
}

var blockedResponseHeaders = map[string]bool{
	"Location": true, "Content-Location": true, "Refresh": true, "Link": true,
	"X-Content-Type-Options": true, "Cross-Origin-Resource-Policy": true,
	"Cache-Control": true, "Cdn-Cache-Control": true, "Surrogate-Control": true, "Expires": true, "Referrer-Policy": true,
	"Access-Control-Allow-Credentials": true, "Set-Cookie": true, "Set-Cookie2": true, "Content-Security-Policy": true, "Content-Security-Policy-Report-Only": true,
	"Strict-Transport-Security": true, "Clear-Site-Data": true, "Service-Worker-Allowed": true, "X-Frame-Options": true,
	"Content-Length": true, "Transfer-Encoding": true, "Connection": true, "Keep-Alive": true, "Upgrade": true, "Trailer": true,
	"Public-Key-Pins": true, "Alt-Svc": true, "Nel": true, "Report-To": true, "Reporting-Endpoints": true, "Origin-Agent-Cluster": true,
	"Cross-Origin-Opener-Policy": true, "Cross-Origin-Embedder-Policy": true, "Permissions-Policy": true, "Date": true,
}

func ResponseHeaderAllowed(name string) bool {
	return rules.ValidHeaderName(name) && !blockedResponseHeaders[http.CanonicalHeaderKey(name)]
}

// ProtectResponse enforces the public response policy at the point of disclosure,
// including previously stored configurations and handler-generated errors.
func ProtectResponse(h http.Header) {
	for name := range h {
		if !ResponseHeaderAllowed(name) {
			delete(h, name)
		}
	}
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cross-Origin-Resource-Policy", "cross-origin")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
}

type preparedResponse struct {
	configured  http.Header
	defaultType bool
	status      int
	headers     http.Header
	body        []byte
	hasBody     bool
}

func (res Result) prepare(method, requestID string) *preparedResponse {
	extra := map[string]string{}
	if res.EventID != "" {
		extra["X-Wrongendpoint-Event-Id"] = res.EventID
	}
	if requestID != "" {
		extra["X-Request-Id"] = requestID
	}
	if res.RetryAfter > 0 {
		extra["Retry-After"] = strconv.Itoa(res.RetryAfter)
	}
	prepared := prepareResponse(res.Status, res.Headers, []byte(res.Body), extra)
	if method == http.MethodHead {
		prepared.hasBody = false
	}
	return prepared
}

// ResponseEvidence restores the fixed policy and correlation headers from
// their version and owning event, without storing a second copy per exchange.
func ResponseEvidence(ex api.CaptureExchange, eventID, requestID string) []api.Header {
	if ex.ResponseHeadersVersion != 1 {
		return ex.ResponseHeaders
	}
	h := make(http.Header, len(ex.ResponseHeaders)+7)
	for _, field := range ex.ResponseHeaders {
		h.Add(field.Name, field.Value)
	}
	ProtectResponse(h)
	if eventID != "" {
		h.Set("X-Wrongendpoint-Event-Id", eventID)
	}
	if requestID != "" {
		h.Set("X-Request-Id", requestID)
	}
	if ex.ResponseDefaultType {
		h.Set("Content-Type", "text/plain; charset=utf-8")
	}
	fields := make([]api.Header, 0, len(h))
	for _, name := range sortedHeaderNames(h) {
		for _, value := range h[name] {
			fields = append(fields, api.Header{Name: name, Value: value})
		}
	}
	return fields
}

func sortedHeaderNames(h http.Header) []string {
	names := make([]string, 0, len(h))
	for name := range h {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func prepareResponse(status int, headers map[string]string, body []byte, extra map[string]string) *preparedResponse {
	configured := make(http.Header, len(headers))
	for name, value := range headers {
		if ResponseHeaderAllowed(name) && rules.ValidHeaderValue(value) {
			configured.Set(name, value)
		}
	}
	h := configured.Clone()
	for name, value := range extra {
		configured.Del(name)
		h.Set(name, value)
	}
	ProtectResponse(h)
	if status < 100 || status > 599 {
		status = 200
	}
	hasBody := status >= 200 && status != http.StatusNoContent && status != http.StatusNotModified
	defaultType := hasBody && h.Get("Content-Type") == "" && len(body) > 0
	if defaultType {
		h.Set("Content-Type", "text/plain; charset=utf-8")
	}
	return &preparedResponse{status: status, headers: h, body: body, hasBody: hasBody,
		configured: configured, defaultType: defaultType}
}

func (r *preparedResponse) write(w http.ResponseWriter) bool {
	h := w.Header()
	ProtectResponse(h)
	for name, values := range r.headers {
		h[name] = values
	}
	w.WriteHeader(r.status)
	if r.hasBody {
		n, err := w.Write(r.body)
		return n == len(r.body) && err == nil
	}
	return r.status >= 200
}

func WriteUntrusted(w http.ResponseWriter, status int, headers map[string]string, body []byte, extra map[string]string) bool {
	return prepareResponse(status, headers, body, extra).write(w)
}
