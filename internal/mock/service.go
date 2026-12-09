package mock

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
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

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/ingest"
	"github.com/apet97/wrongendpoint/internal/live"
	"github.com/apet97/wrongendpoint/internal/metrics"
	"github.com/apet97/wrongendpoint/internal/netutil"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

type Service struct {
	cfg      *config.Config
	store    *store.Store
	notifier *live.Notifier
	usage    *ingest.UsageTracker
	log      *slog.Logger

	mu             sync.RWMutex
	byToken        map[string]*mockConfig
	misses         map[string]time.Time
	compiled       map[mockRuleKey]*mockRuleSet
	compiledWeight int64
	compiler       chan struct{}
}

type mockConfig struct {
	store.ServeMock
	limiter  *rate.Limiter
	loadedAt time.Time
}

func New(cfg *config.Config, st *store.Store, notifier *live.Notifier, usage *ingest.UsageTracker, log *slog.Logger) *Service {
	return &Service{cfg: cfg, store: st, notifier: notifier, usage: usage, log: log.With("component", "mock"),
		byToken: map[string]*mockConfig{}, misses: map[string]time.Time{},
		compiled: map[mockRuleKey]*mockRuleSet{}, compiler: make(chan struct{}, 1)}
}

const configTTL = 30 * time.Second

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
	m, err := s.store.ServeMockByToken(ctx, token, false)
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
	if old := s.byToken[token]; old != nil && old.limiter.Limit() == c.limiter.Limit() {
		c.limiter = old.limiter
	}
	if len(s.byToken) >= 50_000 {
		s.byToken = map[string]*mockConfig{}
	}
	s.byToken[token] = c
	return c, nil
}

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

func (s *Service) Serve(ctx context.Context, token string, req *ingest.Request) *Response {
	resp, _ := s.ServeAuthorized(ctx, token, req, nil)
	return resp
}

// ServeAuthorized commits selected scenario state before releasing the reply.
func (s *Service) ServeAuthorized(ctx context.Context, token string, req *ingest.Request, authorize func(context.Context) error) (*Response, error) {
	c, loadErr := s.config(ctx, token)
	if loadErr != nil {
		if errors.Is(loadErr, errUnknownMock) {
			return jsonError(http.StatusNotFound, "mock_not_found", "No mock endpoint exists at this URL."), nil
		}
		return jsonError(http.StatusServiceUnavailable, "unavailable", "The service is temporarily unavailable."), nil
	}
	if !c.limiter.Allow() {
		r := jsonError(http.StatusTooManyRequests, "rate_limited", "This mock endpoint is receiving requests too quickly.")
		r.Headers["Retry-After"] = "1"
		metrics.MockRequests.WithLabelValues("rate_limited").Inc()
		return r, nil
	}

	var resp *Response
	var event *store.EventRow
	var authorityErr error
	var current *store.ServeMock
	selectCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	selectResponse := func(txCtx context.Context) error {
		var err error
		current, err = s.store.ServeMockByToken(txCtx, token, true)
		if err != nil {
			return err
		}
		switch {
		case current.WorkspaceExpired:
			resp = jsonError(http.StatusGone, "workspace_expired", "This workspace has expired.")
		case !current.Enabled:
			resp = jsonError(http.StatusServiceUnavailable, "mock_disabled", "This mock endpoint is disabled.")
		case len(req.Body) > min(current.WsMaxBodyBytes, s.cfg.MaxBodyBytes):
			resp = jsonError(http.StatusRequestEntityTooLarge, "payload_too_large", "The request body is too large.")
		}
		if resp != nil {
			return nil
		}
		compiled := s.cachedRules(rulesKey(current))
		if compiled == nil && current.RulesBytes <= store.MaxMockRulesBytes {
			return errMockSnapshot
		}
		if authorize != nil {
			authorityErr = authorize(txCtx)
			if authorityErr != nil {
				return authorityErr
			}
		}
		env, err := s.store.LockMockEnvironment(txCtx, current.WorkspaceID, current.ID, current.EnvironmentID)
		if err != nil {
			return err
		}

		evalCtx, cancel := context.WithTimeout(txCtx, time.Second)
		defer cancel()
		resp, event, err = s.serve(evalCtx, req, current, env, compiled)
		if err == nil && event != nil && current.RecordRequests &&
			s.usage.Allow(txCtx, current.WorkspaceID, current.WsMaxEvents, current.WsMaxStorage, len(event.Body)) {
			if captureErr := s.store.InsertEventWithDeliveries(txCtx, event, nil); captureErr == nil {
				resp.EventID = event.ID
			} else if !errors.Is(captureErr, store.ErrCaptureBudget) {
				s.log.Error("record mock request", "error", captureErr, "mock_id", current.ID)
			}
		}
		return err
	}
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		err = s.store.Atomic(selectCtx, selectResponse)
		if !errors.Is(err, errMockSnapshot) || attempt == 2 {
			break
		}
		if err = s.loadRules(selectCtx, current); err != nil {
			break
		}
	}
	if authorityErr != nil {
		return nil, authorityErr
	}
	if errors.Is(err, store.ErrNotFound) {
		return jsonError(http.StatusNotFound, "mock_not_found", "No mock endpoint exists at this URL."), nil
	}
	if err != nil {
		s.log.Warn("select mock response", "mock_id", c.ID, "error", err)
		return jsonError(http.StatusServiceUnavailable, "unavailable", "The service is temporarily unavailable."), nil
	}
	if resp.EventID != "" {
		s.usage.Add(current.WorkspaceID, 1, int64(len(event.Body)))
		s.notifier.EventCommitted(current.WorkspaceID, resp.EventID)
	}
	result := "matched"
	if !resp.Matched {
		result = "unmatched"
	}
	metrics.MockRequests.WithLabelValues(result).Inc()
	return resp, nil
}

func (s *Service) serve(ctx context.Context, req *ingest.Request, c *store.ServeMock, env *store.MockEnvironment, compiled *mockRuleSet) (*Response, *store.EventRow, error) {
	now := time.Now().UTC()
	ev := &store.EventRow{WorkspaceID: c.WorkspaceID, Headers: req.Headers, Body: req.Body, ActorKind: req.ActorKind, ActorID: req.ActorID}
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
	strict := c.Profile == "strict"
	if strict {
		in.EventID, in.ReceivedAt = env.PinnedID, env.PinnedClock
	}
	eligible := func(rule *compiledRule) bool {
		if strict {
			in.Pinned = map[string]any{"id": env.PinnedID, "clock": env.PinnedClock.UTC().Format(time.RFC3339Nano),
				"seed": int64(env.Seed), "draw": mockDraw(env.Seed, env.Sequences[rule.ID])}
		}
		if rule.Transition == nil {
			return true
		}
		return orDefault(env.Scenarios[rule.Transition.Scenario], "started") == rule.Transition.From
	}
	var rule *compiledRule
	if compiled == nil {
		var err error
		rule, compiled, err = s.resolveLegacy(ctx, c, in, eligible)
		if err != nil {
			return nil, nil, err
		}
	} else {
		rule, _ = resolveWhen(ctx, compiled.compiled, in, eligible)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	var resp *Response
	switch {
	case rule != nil:
		hit := env.Sequences[rule.ID]
		var rendered bool
		resp, rendered = s.render(ctx, rule, in, hit, strict, env.Seed)
		if rendered {
			count := hit + 1
			// Prune deleted rules and renamed scenarios whenever we persist state.

			for id := range env.Sequences {
				if !compiled.rules[id] {
					delete(env.Sequences, id)
				}
			}
			for name := range env.Scenarios {
				if !compiled.scenarios[name] {
					delete(env.Scenarios, name)
				}
			}
			env.Sequences[rule.ID] = count
			if transition := rule.Transition; transition != nil {
				env.Scenarios[transition.Scenario] = transition.To
			}
			if err := s.store.SaveMockState(ctx, c.WorkspaceID, c.ID, env, rule.ID, count); err != nil {
				return nil, nil, err
			}
		}
		resp.Matched, resp.RuleID = true, rule.ID
		ev.MockRuleID = &rule.ID
	case req.Method == http.MethodOptions && req.HeaderValue("Access-Control-Request-Method") != "":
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
	return resp, ev, nil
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

func mockDraw(seed int32, hit int64) int64 {
	var input [12]byte
	binary.BigEndian.PutUint32(input[:4], uint32(seed))
	binary.BigEndian.PutUint64(input[4:], uint64(hit))
	result := sha256.Sum256(input[:])
	return int64(binary.BigEndian.Uint64(result[:8]) >> 1)
}

func (s *Service) render(ctx context.Context, rule *compiledRule, in *rules.Input, hit int64, strict bool, seed int32) (*Response, bool) {
	idx := 0
	if n := len(rule.responses); n > 1 {
		switch rule.SequenceMode {
		case "random":
			if strict {
				idx = int(mockDraw(seed, hit) % int64(n))
			} else {
				idx = rand.IntN(n) //nolint:gosec
			}
		case "hold_last":
			idx = int(min(hit, int64(n-1)))
		default:
			idx = int(hit % int64(n))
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
	fail := func() (*Response, bool) {
		out := jsonError(http.StatusInternalServerError, "template_error", "The mock response could not be rendered within its configured limits.")
		return out, false
	}
	for name, value := range r.Headers {
		if tpl := r.headers[name]; tpl != nil {
			v, err := tpl.Render(ctx, getVars())
			if err != nil {
				return fail()
			}
			value = v
		}
		if len(value) > 4096 || !rules.ValidHeaderValue(value) {
			return fail()
		}
		resp.Headers[name] = value
	}
	switch {
	case r.json != nil:
		v, err := r.json.Render(ctx, getVars())
		if err != nil {
			return fail()
		}
		resp.Body, _ = json.Marshal(v)
	case r.JSON != nil:
		resp.Body, _ = json.Marshal(r.JSON)
	case r.body != nil:
		v, err := r.body.Render(ctx, getVars())
		if err != nil {
			return fail()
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
	if len(resp.Body) > maxMockResponseBytes {
		return fail()
	}
	return resp, true
}

const MaxFaultHold = 30 * time.Second

func (s *Service) Handler(transport func(context.Context) (string, bool)) http.Handler {
	scanLimiter := netutil.NewKeyedLimiter(2, 20, 100_000)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, rest := ingest.SplitTokenPath(r.URL.EscapedPath(), "/mock/")
		ip, secure := transport(r.Context())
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
			RemoteAddr: ip, Host: r.Host, Proto: r.Proto, TLS: secure,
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
			panic(http.ErrAbortHandler)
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
		ev.Project(api.Redaction{})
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
	return rules.CompileConditionsProfile(*c, rules.DynamicMockCEL)
}
