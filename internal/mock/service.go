package mock

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/wrongendpoint/wrongendpoint/internal/config"
	"github.com/wrongendpoint/wrongendpoint/internal/ids"
	"github.com/wrongendpoint/wrongendpoint/internal/ingest"
	"github.com/wrongendpoint/wrongendpoint/internal/live"
	"github.com/wrongendpoint/wrongendpoint/internal/metrics"
	"github.com/wrongendpoint/wrongendpoint/internal/netutil"
	"github.com/wrongendpoint/wrongendpoint/internal/redact"
	"github.com/wrongendpoint/wrongendpoint/internal/rules"
	"github.com/wrongendpoint/wrongendpoint/internal/store"
	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

// Service serves mock endpoints.
type Service struct {
	cfg      *config.Config
	store    *store.Store
	notifier *live.Notifier
	usage    *ingest.UsageTracker
	log      *slog.Logger

	mu      sync.RWMutex
	byToken map[string]*mockConfig
	misses  map[string]time.Time
}

type mockConfig struct {
	store.ServeMock
	rules    []*compiledRule
	limiter  *rate.Limiter
	loadedAt time.Time
}

// New builds the mock service.
func New(cfg *config.Config, st *store.Store, notifier *live.Notifier, usage *ingest.UsageTracker, log *slog.Logger) *Service {
	return &Service{cfg: cfg, store: st, notifier: notifier, usage: usage, log: log.With("component", "mock"),
		byToken: map[string]*mockConfig{}, misses: map[string]time.Time{}}
}

const configTTL = 30 * time.Second

// Invalidate drops cached configuration. key is "mock:<id>", "workspace:<id>" or "*".
func (s *Service) Invalidate(key string) {
	kind, id, _ := strings.Cut(key, ":")
	s.mu.Lock()
	defer s.mu.Unlock()
	for token, c := range s.byToken {
		if key == "*" || (kind == "mock" && c.ID == id) || (kind == "workspace" && c.WorkspaceID == id) {
			delete(s.byToken, token)
		}
	}
	if key == "*" {
		s.misses = map[string]time.Time{}
	}
}

var errUnknownMock = errors.New("unknown mock")

func (s *Service) config(ctx context.Context, token string) (*mockConfig, error) {
	now := time.Now()
	s.mu.RLock()
	c := s.byToken[token]
	missUntil, missed := s.misses[token]
	s.mu.RUnlock()
	if c != nil && now.Sub(c.loadedAt) < configTTL {
		return c, nil
	}
	if missed && now.Before(missUntil) {
		return nil, errUnknownMock
	}
	m, ruleRows, err := s.store.ServeMockByToken(ctx, token)
	s.mu.Lock()
	defer s.mu.Unlock()
	if errors.Is(err, store.ErrNotFound) {
		if len(s.misses) > 50_000 {
			s.misses = map[string]time.Time{}
		}
		s.misses[token] = now.Add(10 * time.Second)
		return nil, errUnknownMock
	}
	if err != nil {
		return nil, err
	}
	c = &mockConfig{ServeMock: *m, loadedAt: now, limiter: rate.NewLimiter(rate.Limit(m.WsIngestRate), max(m.WsIngestRate, 10))}
	for _, row := range ruleRows {
		cr, err := compileRule(row)
		if err != nil {
			s.log.Warn("mock rule does not compile; rule skipped", "rule_id", row.ID, "error", err)
			continue
		}
		c.rules = append(c.rules, cr)
	}
	sortRules(c.rules)
	if old := s.byToken[token]; old != nil && old.limiter.Limit() == c.limiter.Limit() {
		c.limiter = old.limiter
	}
	s.byToken[token] = c
	return c, nil
}

// Response is a rendered mock response.
type Response struct {
	Status  int
	Headers map[string]string
	Body    []byte
	Delay   time.Duration
	Fault   string
	EventID string
	RuleID  string
	Matched bool
}

func jsonError(status int, code, message string) *Response {
	body, _ := json.Marshal(map[string]any{"error": map[string]string{"code": code, "message": message}})
	return &Response{Status: status, Headers: map[string]string{"Content-Type": "application/json"}, Body: body}
}

// MaxBody returns the request body limit of a mock, or a refusal.
func (s *Service) MaxBody(ctx context.Context, token string) (int, *Response) {
	c, err := s.config(ctx, token)
	if errors.Is(err, errUnknownMock) {
		return 0, jsonError(http.StatusNotFound, "mock_not_found", "No mock endpoint exists at this URL.")
	}
	if err != nil {
		s.log.Error("load mock configuration", "error", err)
		return 0, jsonError(http.StatusServiceUnavailable, "unavailable", "The service is temporarily unavailable.")
	}
	return min(c.WsMaxBodyBytes, s.cfg.MaxBodyBytes), nil
}

// Serve resolves the rule for a request, renders its response and records the request.
func (s *Service) Serve(ctx context.Context, token string, req *ingest.Request) *Response {
	resp := s.serve(ctx, token, req)
	result := "matched"
	switch {
	case resp.Status == http.StatusTooManyRequests && !resp.Matched:
		result = "rate_limited"
	case !resp.Matched:
		result = "unmatched"
	}
	metrics.MockRequests.WithLabelValues(result).Inc()
	return resp
}

func (s *Service) serve(ctx context.Context, token string, req *ingest.Request) *Response {
	c, err := s.config(ctx, token)
	if errors.Is(err, errUnknownMock) {
		return jsonError(http.StatusNotFound, "mock_not_found", "No mock endpoint exists at this URL.")
	}
	if err != nil {
		s.log.Error("load mock configuration", "error", err)
		return jsonError(http.StatusServiceUnavailable, "unavailable", "The service is temporarily unavailable.")
	}
	switch {
	case c.WorkspaceExpired:
		return jsonError(http.StatusGone, "workspace_expired", "This workspace has expired.")
	case !c.Enabled:
		return jsonError(http.StatusServiceUnavailable, "mock_disabled", "This mock endpoint is disabled.")
	case len(req.Body) > min(c.WsMaxBodyBytes, s.cfg.MaxBodyBytes):
		return jsonError(http.StatusRequestEntityTooLarge, "payload_too_large", "The request body is too large.")
	case !c.limiter.Allow():
		r := jsonError(http.StatusTooManyRequests, "rate_limited", "This mock endpoint is receiving requests too quickly.")
		r.Headers["Retry-After"] = "1"
		return r
	}

	now := time.Now().UTC()
	ev := &store.EventRow{WorkspaceID: c.WorkspaceID, Headers: req.Headers, Body: req.Body}
	ev.ID = ids.New()
	ev.Source, ev.MockID = "mock", &c.ID
	ev.Origin = req.Origin
	if ev.Origin == "" {
		ev.Origin = "ingest"
	}
	ev.ReceivedAt, ev.Method, ev.Path, ev.Query = now, clean(req.Method), clean(req.Path), clean(req.RawQuery)
	ev.BodySize, ev.RemoteAddr, ev.Host, ev.Proto, ev.TLS, ev.RequestID = len(req.Body), req.RemoteAddr, clean(req.Host), req.Proto, req.TLS, req.RequestID
	for i := range ev.Headers {
		ev.Headers[i].Name, ev.Headers[i].Value = clean(ev.Headers[i].Name), clean(ev.Headers[i].Value)
		switch strings.ToLower(ev.Headers[i].Name) {
		case "content-type":
			ev.ContentType = ev.Headers[i].Value
		case "user-agent":
			ev.UserAgent = ev.Headers[i].Value
		}
	}
	if ev.Body == nil {
		ev.Body = []byte{}
	}
	ev.VerificationStatus, ev.SchemaStatus, ev.Accepted = "none", "none", true

	in := ev.Input()
	rule, _ := resolve(ctx, c.rules, in)
	var resp *Response
	switch {
	case rule != nil:
		resp = s.render(ctx, c, rule, in)
		resp.Matched, resp.RuleID = true, rule.ID
		ev.MockRuleID = &rule.ID
	case req.Method == http.MethodOptions && req.HeaderValue("Access-Control-Request-Method") != "":
		// Automatic CORS preflight so browser applications can call mocks during development.
		resp = &Response{Status: http.StatusNoContent, Headers: map[string]string{
			"Access-Control-Allow-Methods": "GET, POST, PUT, PATCH, DELETE, HEAD, OPTIONS",
			"Access-Control-Allow-Headers": orDefault(req.HeaderValue("Access-Control-Request-Headers"), "*"),
			"Access-Control-Max-Age":       "600",
		}}
	default:
		resp = jsonError(http.StatusNotFound, "no_matching_rule", "No mock rule matches "+req.Method+" "+req.Path+".")
		ev.Accepted = false
	}
	if _, ok := lookupHeader(resp.Headers, "Access-Control-Allow-Origin"); !ok {
		resp.Headers["Access-Control-Allow-Origin"] = "*"
	}
	ev.ResponseStatus, ev.ResponseDelayMs = resp.Status, int(resp.Delay.Milliseconds())
	resp.EventID = ev.ID

	if c.RecordRequests && s.usage.Allow(ctx, c.WorkspaceID, c.WsMaxEvents, c.WsMaxStorage, len(req.Body)) {
		ev.SearchText = redact.SearchText(ev.Path, ev.Query, ev.Headers, ev.Body)
		if err := s.store.InsertEventWithDeliveries(ctx, ev, nil); err != nil {
			// A mock keeps answering even when history cannot be written.
			s.log.Error("record mock request", "error", err, "mock_id", c.ID)
			resp.EventID = ""
		} else {
			s.usage.Add(c.WorkspaceID, 1, int64(len(req.Body)))
			s.notifier.EventCommitted(c.WorkspaceID, ev.ID)
		}
	} else {
		resp.EventID = ""
	}
	return resp
}

func clean(s string) string {
	if strings.IndexByte(s, 0) >= 0 {
		s = strings.ReplaceAll(s, "\x00", "\uFFFD")
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func lookupHeader(h map[string]string, name string) (string, bool) {
	for k, v := range h {
		if strings.EqualFold(k, name) {
			return v, true
		}
	}
	return "", false
}

func (s *Service) render(ctx context.Context, c *mockConfig, rule *compiledRule, in *rules.Input) *Response {
	idx := 0
	if n := len(rule.responses); n > 1 {
		switch rule.SequenceMode {
		case "random":
			idx = rand.IntN(n) //nolint:gosec
		default:
			hit, err := s.store.NextMockHit(ctx, c.WorkspaceID, rule.ID)
			if err != nil {
				s.log.Warn("advance mock sequence", "error", err, "rule_id", rule.ID)
			}
			if rule.SequenceMode == "hold_last" {
				idx = int(min(hit, int64(n-1)))
			} else {
				idx = int(hit % int64(n))
			}
		}
	}
	r := rule.responses[idx]
	resp := &Response{Status: r.Status, Headers: map[string]string{}, Delay: time.Duration(r.DelayMs) * time.Millisecond, Fault: r.Fault}
	if resp.Fault == "none" {
		resp.Fault = ""
	}
	var vars map[string]any
	getVars := func() map[string]any {
		if vars == nil {
			vars = in.Vars()
		}
		return vars
	}
	fail := func(what string, err error) *Response {
		out := jsonError(http.StatusInternalServerError, "template_error", "The mock response template failed: "+what+": "+err.Error())
		out.Delay = resp.Delay
		return out
	}
	for name, value := range r.Headers {
		if tpl := r.headers[name]; tpl != nil {
			v, err := tpl.Render(ctx, getVars())
			if err != nil {
				return fail("header "+name, err)
			}
			value = v
		}
		resp.Headers[name] = value
	}
	switch {
	case r.json != nil:
		v, err := r.json.Render(ctx, getVars())
		if err != nil {
			return fail("json", err)
		}
		resp.Body, _ = json.Marshal(v)
	case r.JSON != nil:
		resp.Body, _ = json.Marshal(r.JSON)
	case r.body != nil:
		v, err := r.body.Render(ctx, getVars())
		if err != nil {
			return fail("body", err)
		}
		resp.Body = []byte(v)
	default:
		resp.Body = []byte(r.Body)
	}
	if _, ok := lookupHeader(resp.Headers, "Content-Type"); !ok && len(resp.Body) > 0 {
		if r.JSON != nil || json.Valid(resp.Body) {
			resp.Headers["Content-Type"] = "application/json"
		} else {
			resp.Headers["Content-Type"] = "text/plain; charset=utf-8"
		}
	}
	return resp
}

// MaxFaultHold bounds how long a "timeout" fault keeps a connection open.
const MaxFaultHold = 30 * time.Second

// Handler serves ANY /mock/{token}/...
func (s *Service) Handler() http.Handler {
	scanLimiter := netutil.NewKeyedLimiter(2, 20, 100_000)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, rest := ingest.SplitTokenPath(r.URL.EscapedPath(), "/mock/")
		ip := netutil.ClientIP(r, s.cfg.TrustedProxies)
		write := func(resp *Response) {
			extra := map[string]string{}
			if resp.EventID != "" {
				extra["X-Wrongendpoint-Event-Id"] = resp.EventID
			}
			if resp.RuleID != "" {
				extra["X-Wrongendpoint-Mock-Rule"] = resp.RuleID
			}
			ingest.WriteUntrusted(w, resp.Status, resp.Headers, resp.Body, extra)
		}
		if len(token) < 8 || len(token) > 64 {
			write(jsonError(http.StatusNotFound, "mock_not_found", "No mock endpoint exists at this URL."))
			return
		}
		maxBody, refusal := s.MaxBody(r.Context(), token)
		if refusal != nil {
			if refusal.Status == http.StatusNotFound && !scanLimiter.Allow(ip) {
				refusal = jsonError(http.StatusTooManyRequests, "rate_limited", "Too many requests to unknown mock endpoints.")
				refusal.Headers["Retry-After"] = "30"
			}
			write(refusal)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(maxBody)))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				write(jsonError(http.StatusRequestEntityTooLarge, "payload_too_large", "The request body exceeds the limit of "+strconv.Itoa(maxBody)+" bytes."))
				return
			}
			write(jsonError(http.StatusBadRequest, "bad_request", "The request body could not be read."))
			return
		}
		resp := s.Serve(r.Context(), token, &ingest.Request{
			Method: r.Method, Path: rest, RawQuery: r.URL.RawQuery, Headers: ingest.HeadersFromRequest(r), Body: body,
			RemoteAddr: ip, Host: r.Host, Proto: r.Proto, TLS: netutil.ForwardedTLS(r, s.cfg.TrustedProxies),
			Origin: "ingest", RequestID: w.Header().Get("X-Request-Id"),
		})
		if resp.Delay > 0 {
			select {
			case <-time.After(min(resp.Delay, ingest.MaxResponseDelay)):
			case <-r.Context().Done():
				return
			}
		}
		switch resp.Fault {
		case "close_connection":
			panic(http.ErrAbortHandler) // net/http closes the connection without a response
		case "timeout":
			select {
			case <-time.After(MaxFaultHold):
			case <-r.Context().Done():
			}
			panic(http.ErrAbortHandler)
		}
		write(resp)
	})
}

// VerifyRequests counts recorded requests that satisfy the criteria (request verification).
func (s *Service) VerifyRequests(ctx context.Context, ws, mockID string, in api.MockVerifyInput) (*api.MockVerifyResult, error) {
	const examineLimit = 5000
	var pattern *Pattern
	var err error
	if in.Path != "" {
		if pattern, err = ParsePattern(in.Path); err != nil {
			return nil, err
		}
	}
	conds, err := compileOptional(in.Conditions)
	if err != nil {
		return nil, err
	}
	events, err := s.store.MockEvents(ctx, ws, mockID, in.Since, examineLimit+1)
	if err != nil {
		return nil, err
	}
	res := &api.MockVerifyResult{EventIDs: []string{}}
	if len(events) > examineLimit {
		events, res.Incomplete = events[:examineLimit], true
	}
	res.Examined = len(events)
	method := strings.ToUpper(in.Method)
	for i := range events {
		ev := &events[i]
		if method != "" && method != "*" && ev.Method != method {
			continue
		}
		if in.RuleID != "" && (ev.MockRuleID == nil || *ev.MockRuleID != in.RuleID) {
			continue
		}
		input := ev.Input()
		if pattern != nil {
			params, ok := pattern.Match(ev.Path)
			if !ok {
				continue
			}
			input.Params = params
		}
		if conds != nil && !conds.Match(ctx, input, nil) {
			continue
		}
		res.Count++
		if len(res.EventIDs) < 20 {
			res.EventIDs = append(res.EventIDs, ev.ID)
		}
	}
	switch {
	case in.Exactly != nil:
		res.Passed, res.Expected = res.Count == *in.Exactly, "exactly "+strconv.Itoa(*in.Exactly)
	case in.AtLeast != nil || in.AtMost != nil:
		res.Passed = true
		var parts []string
		if in.AtLeast != nil {
			res.Passed = res.Passed && res.Count >= *in.AtLeast
			parts = append(parts, "at least "+strconv.Itoa(*in.AtLeast))
		}
		if in.AtMost != nil {
			res.Passed = res.Passed && res.Count <= *in.AtMost
			parts = append(parts, "at most "+strconv.Itoa(*in.AtMost))
		}
		res.Expected = strings.Join(parts, " and ")
	default:
		res.Passed, res.Expected = res.Count >= 1, "at least 1"
	}
	return res, nil
}

func compileOptional(c *rules.Conditions) (*rules.CompiledConditions, error) {
	if c == nil {
		return nil, nil
	}
	return rules.CompileConditions(*c)
}
