package delivery

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apet97/wrongendpoint/internal/metrics"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/redact"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

type Config struct {
	WorkerID                    string
	Concurrency                 int
	PollInterval                time.Duration
	ReapInterval                time.Duration
	LeaseMargin                 time.Duration
	ShutdownGrace               time.Duration
	ResponseCapture             int
	AfterPublicationReservation func(context.Context, *store.ClaimedDelivery)
	AfterAutomationReservation  func(context.Context, *store.ClaimedDelivery)
	AfterDeliveryReservation    func(context.Context, *store.ClaimedDelivery)
}

func (c *Config) defaults() {
	if c.Concurrency <= 0 {
		c.Concurrency = 32
	}
	if c.PollInterval <= 0 {
		c.PollInterval = time.Second
	}
	if c.ReapInterval <= 0 {
		c.ReapInterval = 5 * time.Second
	}
	if c.LeaseMargin <= 0 {
		c.LeaseMargin = 30 * time.Second
	}
	if c.ShutdownGrace <= 0 {
		c.ShutdownGrace = 25 * time.Second
	}
	if c.ResponseCapture <= 0 {
		c.ResponseCapture = 64 << 10
	}
}

type Engine struct {
	cfg    Config
	store  *store.Store
	client *outbound.Client
	log    *slog.Logger

	wake         chan struct{}
	inFlight     atomic.Int64
	preparing    atomic.Int64
	maxPreparing int
	lastScan     atomic.Int64
	wg           sync.WaitGroup

	WorkflowConnectors *WorkflowConnectors
	ObserveAttempt     func(time.Time)
	OnAttempt          func(workspaceID, deliveryID, status string)
	CrashBeforeRecord  func(*store.ClaimedDelivery) bool
}

func NewEngine(cfg Config, st *store.Store, client *outbound.Client, log *slog.Logger) *Engine {
	cfg.defaults()
	// Bound work leased ahead of the database preparation stage and leave
	// pool capacity for settlement, claims and the reaper.
	return &Engine{cfg: cfg, store: st, client: client, log: log.With("component", "delivery", "worker_id", cfg.WorkerID),
		wake: make(chan struct{}, 1), maxPreparing: max(1, int(st.Pool.Stat().MaxConns())/2)}
}

func (e *Engine) Wake() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

func (e *Engine) InFlight() int { return int(e.inFlight.Load()) }

func (e *Engine) Healthy() bool {
	last := e.lastScan.Load()
	return last != 0 && time.Since(time.Unix(0, last)) <= 2*max(e.cfg.PollInterval, e.cfg.ReapInterval)+time.Second
}

func (e *Engine) Run(ctx context.Context) error {
	attemptCtx, cancelAttempts := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelAttempts()
	defer e.lastScan.Store(0)

	poll := time.NewTicker(e.cfg.PollInterval)
	defer poll.Stop()
	reap := time.NewTicker(e.cfg.ReapInterval)
	defer reap.Stop()
	e.log.Info("delivery engine started", "concurrency", e.cfg.Concurrency)
	e.reap(ctx)
	e.Wake()

loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-reap.C:
			e.reap(ctx)
		case <-poll.C:
			e.poll(ctx, attemptCtx)
		case <-e.wake:
			e.poll(ctx, attemptCtx)
		}
	}

	e.log.Info("delivery engine stopping", "in_flight", e.InFlight(), "grace", e.cfg.ShutdownGrace.String())
	done := make(chan struct{})
	go func() { e.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(e.cfg.ShutdownGrace):
		e.log.Warn("grace period elapsed; cancelling in-flight attempts", "in_flight", e.InFlight())
		cancelAttempts()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}
	e.log.Info("delivery engine stopped")
	return nil
}

func (e *Engine) reap(ctx context.Context) {
	for {
		reaped, err := e.store.ReapExpiredLeases(ctx, 200)
		if err != nil {
			if ctx.Err() == nil {
				e.log.Error("reap expired leases", "error", err)
			}
			return
		}
		e.lastScan.Store(time.Now().UnixNano())
		for _, r := range reaped {
			metrics.DeliveryLeasesReaped.Inc()
			metrics.DeliveryAttempts.WithLabelValues("lost").Inc()
			if r.Status == "dead" {
				metrics.DeliveriesCompleted.WithLabelValues("dead").Inc()
			}
			e.log.Warn("recovered delivery with expired lease", "delivery_id", r.ID, "workspace_id", r.WorkspaceID, "status", r.Status)
			if e.OnAttempt != nil && !r.Connector {
				e.OnAttempt(r.WorkspaceID, r.ID, r.Status)
			}
		}
		if len(reaped) < 200 {
			if len(reaped) > 0 {
				e.Wake()
			}
			return
		}
	}
}

func (e *Engine) poll(ctx, attemptCtx context.Context) {
	free := min(e.cfg.Concurrency-e.InFlight(), e.maxPreparing-int(e.preparing.Load()))
	if free <= 0 || ctx.Err() != nil {
		return
	}
	dests, err := e.store.DueDestinations(ctx, 500, e.WorkflowConnectors != nil)
	if err != nil {
		if ctx.Err() == nil {
			e.log.Error("list due destinations", "error", err)
		}
		return
	}
	e.lastScan.Store(time.Now().UnixNano())
	rand.Shuffle(len(dests), func(i, j int) { dests[i], dests[j] = dests[j], dests[i] })
	perDest := free
	if len(dests) > 1 {
		perDest = max(1, free/min(len(dests), free))
	}
	claimedAny := false
	for _, dest := range dests {
		if free <= 0 || ctx.Err() != nil {
			break
		}
		if dest == store.ConnectorQueue {
			if e.reserveWorkflowConnector(ctx, attemptCtx) {
				free--
				claimedAny = true
			}
			continue
		}
		claimed, err := e.store.ClaimForDestination(ctx, dest, e.cfg.WorkerID, min(free, perDest), e.cfg.LeaseMargin)
		if err != nil {
			if ctx.Err() == nil {
				e.log.Error("claim deliveries", "destination_id", dest, "error", err)
			}
			continue
		}
		for i := range claimed {
			c := &claimed[i]
			free--
			claimedAny = true
			e.launch(func(prepared func()) { e.execute(attemptCtx, c, prepared) })
		}
	}

	if claimedAny && free > 0 {
		e.Wake()
	}
}

func (e *Engine) launch(run func(func())) {
	e.inFlight.Add(1)
	e.preparing.Add(1)
	metrics.DeliveryInFlight.Inc()
	e.wg.Add(1)
	go func() {
		defer func() {
			e.inFlight.Add(-1)
			metrics.DeliveryInFlight.Dec()
			e.wg.Done()
			e.Wake()
		}()
		prepared := sync.OnceFunc(func() {
			e.preparing.Add(-1)
			e.Wake()
		})
		defer prepared()
		run(prepared)
	}()
}

type Decision struct {
	NextStatus string
	NextAt     time.Time
	Reason     string
}

func Decide(p api.RetryPolicy, attempt, maxAttempts int, deadline, now time.Time, status int, errKind string, retryAfter time.Duration, rnd float64) Decision {
	if errKind == "" && status >= 200 && status < 300 {
		return Decision{NextStatus: "succeeded"}
	}
	retryable := false
	switch errKind {
	case "":
		retryable = status != 508 && StatusMatches(p.RetryOnStatus, status)
	case outbound.KindDNS, outbound.KindConnect, outbound.KindTLS, outbound.KindTimeout, outbound.KindProtocol:
		retryable = p.RetryOnNetwork
	case outbound.KindCanceled:
		retryable = true
	default:
		retryable = false
	}
	if !retryable {
		return Decision{NextStatus: "dead", Reason: "the failure is not retryable under the retry policy"}
	}
	if attempt >= maxAttempts {
		return Decision{NextStatus: "dead", Reason: "the maximum number of attempts was reached"}
	}
	delay := Backoff(p, attempt, rnd)
	if errKind == outbound.KindCanceled {
		delay = 0
	}
	if retryAfter > 0 {
		capped := min(retryAfter, time.Duration(p.MaxBackoffMs)*time.Millisecond)
		delay = max(delay, capped)
	}
	next := now.Add(delay)
	if next.After(deadline) {
		return Decision{NextStatus: "dead", Reason: "the next retry would be after the maximum delivery age"}
	}
	return Decision{NextStatus: "pending", NextAt: next}
}

func (e *Engine) execute(ctx context.Context, c *store.ClaimedDelivery, prepared func()) {
	log := e.log.With("delivery_id", c.ID, "workspace_id", c.WorkspaceID, "destination_id", c.Dest.ID, "attempt", c.Attempt)
	if c.Sequence {
		if err := e.executeSequence(ctx, c, prepared); err != nil {
			log.Warn("sequence attempt deferred", "error", err)
		}
		return
	}
	if c.Automation() {
		if err := e.executeAutomation(ctx, c, prepared); err != nil {
			log.Warn("automation delivery deferred", "error", err)
		}
		return
	}
	if c.Trigger == "publish" {
		if err := e.executePublication(ctx, c, prepared); err != nil {
			log.Warn("publication delivery deferred", "error", err)
		}
		return
	}
	if c.Trigger == "effect" {
		if _, err := executeProfileEffect(ctx, e.store, e.client, c, e.cfg.WorkerID, prepared); err != nil {
			log.Warn("profile effect execution deferred", "error", err)
		}
		return
	}
	start := time.Now()
	o := store.AttemptOutcome{Status: "failed", ProtectedRequest: c.OriginalReplay || c.Auth.Type != "none"}
	var retryAfter time.Duration
	var ambiguousOrderedWrite bool
	status := 0

	fail := func(kind, msg string) {
		o.ErrorKind, o.ErrorMessage = kind, msg
	}

	ev, err := e.store.GetEvent(ctx, c.WorkspaceID, c.EventID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		fail("internal", "the event no longer exists")
	case errors.Is(err, store.ErrProtectedCapture):
		fail("config", store.ErrProtectedCapture.Error())
	case err != nil:
		log.Error("load event for delivery", "error", err)
		return
	default:
		override, body := c.Override, c.BodyOverride
		if c.ReplayProjection != nil {
			live, err := e.store.CapturedTestRedaction(ctx, c.WorkspaceID, c.EventID)
			if err != nil {
				fail("config", "the source policy could not be loaded")
				break
			}
			ev = ProjectRequest(ev, override, c.BodyOverride, *c.ReplayProjection)
			ev.Project(live)
			override, body = nil, nil
		} else if c.Transform != nil && !c.OriginalReplay {
			// A route transform can copy protected material into an ordinary
			// field or branch on it. Evaluate the same projected input in
			// either case, including when rendering returns an error.
			verified := ev.VerificationStatus
			ev = ProjectRequest(ev, override, body, ev.Redaction)
			ev.VerificationStatus = verified
			override, body = nil, nil
		}
		if c.Transform != nil && c.Transform.Mapping != nil {
			// Mapped content can carry derived values in arbitrary fields.
			o.ProtectedRequest = true
		}
		render := func() (*rules.OutRequest, error) {
			return BuildRequestWithMapping(ctx, e.store, ev, c.Transform, override, body, c.Dest.URL, o.ProtectedRequest)
		}
		var req *rules.OutRequest
		var err error
		if c.Transform != nil && (c.GatewayManaged || rules.TransformUsesLegacyCEL(*c.Transform)) {
			req, err = e.store.PinRenderedTransform(ctx, c, e.cfg.WorkerID, ev.Redaction, render)
			if errors.Is(err, store.ErrUpgradeDeliveryHeld) {
				log.Warn("volatile transform held for reconciliation")
				return
			}
		} else {
			req, err = render()
		}
		if err == nil && c.Override != nil && c.Override.HasBody {
			req.BodyModified = true
		}
		if err != nil {
			fail("transform", err.Error())
			break
		}
		header := func(name string) string { v, _ := ev.Input().Header(name); return v }
		send, display, err := Finalize(req, DeliveryIdentity{EventID: c.EventID, DeliveryID: c.ID, Attempt: c.Attempt, Hops: Hops(header)}, c.Auth, start)
		if err != nil {
			fail("config", err.Error())
			break
		}
		if c.Transform == nil && c.ReplayProjection == nil && !o.ProtectedRequest {
			// The authorized wire body remains intact. Classify the response
			// using the original source fields the receiver could echo.
			_, _, bodyProtected := redact.Body(req.Body, ev.Redaction)
			var headerProtected bool
			for _, h := range send {
				for _, name := range ev.Redaction.Headers {
					if strings.EqualFold(h[0], strings.TrimSpace(name)) {
						headerProtected = true
						break
					}
				}
				if headerProtected {
					break
				}
			}
			o.ProtectedRequest = bodyProtected || headerProtected
		}
		o.FilteredRequest = true
		o.ProtectedRequest = o.ProtectedRequest || req.Protected || e.store.ProtectedDispatch(req.URL, send)
		o.RequestMethod, o.RequestURL, o.RequestHeaders, o.RequestBodySize = req.Method, req.URL, display, len(req.Body)
		if !time.Now().Before(c.SendBy) {
			log.Warn("claim no longer has time for the request; leaving it for lease recovery")
			return
		}
		reserveCtx, cancelReserve := context.WithDeadline(ctx, c.SendBy)
		var envelope string
		var reserved bool
		if c.Dest.VerificationMethod == "local_enrollment" {
			var contentType string
			for _, h := range send {
				if strings.EqualFold(h[0], "Content-Type") {
					contentType = strings.TrimSpace(h[1])
					break
				}
			}
			send = [][2]string{{"Content-Type", contentType}}
			o.ProtectedRequest = true
			envelope, err = e.store.ReserveReturnTransmission(reserveCtx, c, e.cfg.WorkerID, req.URL, req.Method, contentType, req.Body)
			reserved = envelope != ""
		} else {
			reserved, err = e.store.ReserveRenderedDeliveryTransmission(reserveCtx, c, e.cfg.WorkerID, o.ProtectedRequest, req.URL, req.Method)
		}
		cancelReserve()
		if errors.Is(err, store.ErrOrderedWriteStopped) || errors.Is(err, store.ErrReturnDenied) || errors.Is(err, store.ErrRootBudget) || errors.Is(err, store.ErrDestinationBinding) || errors.Is(err, store.ErrExecutionApproval) {
			fail("config", err.Error())
			break
		}
		if err != nil {
			log.Error("reserve delivery transmission", "error", err)
			return
		}
		if !reserved {
			// The lease may already have been reaped or the destination may
			// have changed. Let the claim/reaper lifecycle handle either.
			return
		}
		if e.cfg.AfterDeliveryReservation != nil {
			e.cfg.AfterDeliveryReservation(ctx, c)
		}
		wire := outbound.Request{
			Method: req.Method, URL: req.URL, Headers: send, Body: req.Body,
			Timeout: time.Duration(c.Dest.TimeoutMs) * time.Millisecond, MaxResponseBytes: e.cfg.ResponseCapture, ReturnEnvelope: envelope,
		}
		var resp *outbound.Response
		if c.GatewayOrdered {
			if e.cfg.AfterAutomationReservation != nil {
				e.cfg.AfterAutomationReservation(ctx, c)
			}
			var started bool
			resp, err, started = e.writeReserved(ctx, c, prepared, wire, func(ctx context.Context) error {
				return e.store.GuardOrderedWrite(ctx, c, e.cfg.WorkerID, req.URL, req.Method, envelope != "")
			})
			if err != nil && !started {
				fail("config", "the ordered delivery could not begin its write")
				break
			}
		} else {
			prepared()
			requestCtx, cancel := context.WithDeadline(ctx, c.LeaseExpiresAt)
			resp, err = e.client.Do(requestCtx, wire)
			cancel()
		}
		if err != nil {
			var oe *outbound.Error
			ambiguousOrderedWrite = c.GatewayOrdered
			if errors.As(err, &oe) {
				switch oe.Kind {
				case outbound.KindBlocked, outbound.KindInvalidURL, outbound.KindDNS:
					ambiguousOrderedWrite = false
				}
				fail(oe.Kind, oe.Err.Error())
				if oe.Kind == outbound.KindBlocked {
					metrics.OutboundBlocked.Inc()
				}
			} else {
				fail(outbound.KindProtocol, err.Error())
			}
			break
		}
		o.Duration, o.DurationMeasured = resp.Duration, true
		status = resp.Status
		o.ResponseStatus = &status
		o.ResponseBody, o.Truncated, o.RemoteAddr = resp.Body, resp.Truncated, resp.RemoteAddr
		for _, h := range resp.Headers {
			o.ResponseHeaders = append(o.ResponseHeaders, api.Header{Name: h[0], Value: h[1]})
			if h[0] == "Retry-After" && (status == 429 || status == 503) {
				retryAfter, _ = RetryAfter(h[1], time.Now())
			}
		}
		if status >= 200 && status < 300 {
			o.Status = "succeeded"
		} else {
			o.ErrorMessage = "the destination responded with HTTP " + httpStatus(status)
			o.ErrorKind = "http"
		}
	}

	if e.CrashBeforeRecord != nil && e.CrashBeforeRecord(c) {
		return
	}

	kind := o.ErrorKind
	if kind == "http" {
		kind = ""
	}
	d := Decide(c.Dest.RetryPolicy, c.Attempt, c.MaxAttempts, c.DeadlineAt, time.Now(), status, kind, retryAfter, rand.Float64())
	if o.Status == "succeeded" {
		d = Decision{NextStatus: "succeeded"}
	}
	if ambiguousOrderedWrite {
		d = Decision{NextStatus: "held"}
		o.ErrorKind = "ambiguous"
	}
	o.NextStatus, o.NextAttemptAt = d.NextStatus, d.NextAt
	if d.NextStatus == "dead" && d.Reason != "" {
		o.ErrorMessage += " (" + d.Reason + ")"
	}

	var applied bool
	for i := 0; ; i++ {
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		applied, err = e.store.CompleteAttempt(wctx, c, e.cfg.WorkerID, o)
		cancel()
		if err == nil {
			break
		}
		if i == 3 {
			log.Error("record attempt outcome; the delivery will be recovered when its lease expires", "error", err)
			return
		}
		time.Sleep(time.Duration(200*(i+1)) * time.Millisecond)
	}

	metrics.DeliveryAttempts.WithLabelValues(o.Status).Inc()
	if o.DurationMeasured {
		metrics.DeliveryDuration.Observe(o.Duration.Seconds())
	}
	if applied {
		if e.ObserveAttempt != nil {
			e.ObserveAttempt(start)
		}
		switch d.NextStatus {
		case "pending":
			metrics.DeliveryRetries.Inc()
		case "succeeded", "dead":
			metrics.DeliveriesCompleted.WithLabelValues(d.NextStatus).Inc()
		}
	}
	lvl := slog.LevelDebug
	if o.Status != "succeeded" {
		lvl = slog.LevelInfo
	}
	if c.CancelledAtSettlement {
		d.NextStatus = "cancelled"
	}
	if o.ProtectedRequest {
		status = 0
	}
	log.Log(ctx, lvl, "delivery attempt finished", "outcome", o.Status, "next_status", d.NextStatus, "httpStatus", status,
		"error_kind", o.ErrorKind, "duration_ms", o.Duration.Milliseconds(), "lease_held", applied)
	if e.OnAttempt != nil {
		e.OnAttempt(c.WorkspaceID, c.ID, d.NextStatus)
	}
}

func httpStatus(code int) string {
	const digits = "0123456789"
	if code < 100 || code > 999 {
		return "???"
	}
	return string([]byte{digits[code/100], digits[code/10%10], digits[code%10]})
}
