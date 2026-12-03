package delivery

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wrongendpoint/wrongendpoint/internal/metrics"
	"github.com/wrongendpoint/wrongendpoint/internal/outbound"
	"github.com/wrongendpoint/wrongendpoint/internal/store"
	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

// Delivery semantics
//
// A delivery is one event addressed to one destination. Its states are:
//
//	pending   -> running                (claim: lease + attempt_count++ in one transaction)
//	running   -> succeeded              (2xx response)
//	running   -> pending                (retryable failure, attempts and time remain)
//	running   -> dead                   (permanent failure, or retry budget exhausted)
//	running   -> pending | dead         (lease expired: the worker vanished; attempt marked "lost")
//	pending | running -> cancelled      (user action)
//	dead | cancelled  -> pending        (manual retry: same delivery, fresh budget)
//
// Guarantee: at-least-once. A delivery whose event was acknowledged is attempted until it
// succeeds, exhausts its retry budget, or is cancelled. A destination can receive the same
// delivery more than once: when the destination processes a request but the worker stops
// before the outcome is committed, the lease expires and the delivery is attempted again.
// Destinations de-duplicate with the stable X-WrongEndpoint-Delivery-Id header.
// Exactly-once delivery to an arbitrary HTTP endpoint is not possible and is not claimed.

// Config configures an Engine.
type Config struct {
	WorkerID        string
	Concurrency     int           // maximum attempts in flight in this process
	PollInterval    time.Duration // fallback polling period; Wake() triggers immediate polls
	ReapInterval    time.Duration
	LeaseMargin     time.Duration // lease = destination timeout + margin
	ShutdownGrace   time.Duration // how long in-flight attempts may finish after shutdown starts
	ResponseCapture int           // bytes of response body to keep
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

// Engine claims due deliveries and executes them.
type Engine struct {
	cfg    Config
	store  *store.Store
	client *outbound.Client
	log    *slog.Logger

	wake     chan struct{}
	inFlight atomic.Int64
	wg       sync.WaitGroup

	// OnAttempt, when set, is called after every recorded attempt (tests and live updates).
	OnAttempt func(workspaceID, deliveryID, status string)
	// CrashBeforeRecord is a fault-injection hook for tests: when it returns true the
	// attempt result is discarded, which simulates a worker that dies after the destination
	// responded but before the outcome was committed.
	CrashBeforeRecord func(*store.ClaimedDelivery) bool
}

// NewEngine builds an engine.
func NewEngine(cfg Config, st *store.Store, client *outbound.Client, log *slog.Logger) *Engine {
	cfg.defaults()
	return &Engine{cfg: cfg, store: st, client: client, log: log.With("component", "delivery", "worker_id", cfg.WorkerID), wake: make(chan struct{}, 1)}
}

// Wake requests an immediate poll. It never blocks.
func (e *Engine) Wake() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// InFlight returns the number of attempts currently executing.
func (e *Engine) InFlight() int { return int(e.inFlight.Load()) }

// Run executes deliveries until ctx is cancelled, then shuts down gracefully: it stops
// claiming, lets in-flight attempts finish for up to ShutdownGrace, and then cancels the
// remaining requests. Attempts that cannot record an outcome are recovered by lease expiry.
func (e *Engine) Run(ctx context.Context) error {
	// Attempts run on a context that outlives ctx by the grace period.
	attemptCtx, cancelAttempts := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelAttempts()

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
		for _, r := range reaped {
			metrics.DeliveryLeasesReaped.Inc()
			metrics.DeliveryAttempts.WithLabelValues("lost").Inc()
			if r.Status == "dead" {
				metrics.DeliveriesCompleted.WithLabelValues("dead").Inc()
			}
			e.log.Warn("recovered delivery with expired lease", "delivery_id", r.ID, "workspace_id", r.WorkspaceID, "status", r.Status)
			if e.OnAttempt != nil {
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

// poll claims as many due deliveries as there are free slots.
func (e *Engine) poll(ctx, attemptCtx context.Context) {
	free := e.cfg.Concurrency - e.InFlight()
	if free <= 0 || ctx.Err() != nil {
		return
	}
	dests, err := e.store.DueDestinations(ctx, 500)
	if err != nil {
		if ctx.Err() == nil {
			e.log.Error("list due destinations", "error", err)
		}
		return
	}
	// Random order gives every destination a fair share of the worker pool.
	rand.Shuffle(len(dests), func(i, j int) { dests[i], dests[j] = dests[j], dests[i] })
	// Spread slots so one busy destination cannot take the whole pool in a round.
	perDest := free
	if len(dests) > 1 {
		perDest = max(1, free/min(len(dests), free))
	}
	claimedAny := false
	for _, dest := range dests {
		if free <= 0 || ctx.Err() != nil {
			break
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
			e.inFlight.Add(1)
			metrics.DeliveryInFlight.Inc()
			e.wg.Add(1)
			go func() {
				defer func() {
					e.inFlight.Add(-1)
					metrics.DeliveryInFlight.Dec()
					e.wg.Done()
					e.Wake() // a slot and possibly destination capacity became free
				}()
				e.execute(attemptCtx, c)
			}()
		}
	}
	if claimedAny && free > 0 {
		e.Wake() // more work may be due; poll again without waiting for the ticker
	}
}

// Decision is the outcome of evaluating the retry policy after an attempt.
type Decision struct {
	NextStatus string // succeeded | pending | dead
	NextAt     time.Time
	Reason     string
}

// Decide applies the retry policy. It is a pure function of its inputs.
//
//   - 2xx                                  -> succeeded
//   - retryable failure, budget remaining  -> pending at now + backoff (or Retry-After when longer)
//   - anything else                        -> dead
//
// "Budget remaining" means attempt < maxAttempts and the next attempt time is not after
// the deadline (delivery creation + max_age).
func Decide(p api.RetryPolicy, attempt, maxAttempts int, deadline, now time.Time, status int, errKind string, retryAfter time.Duration, rnd float64) Decision {
	if errKind == "" && status >= 200 && status < 300 {
		return Decision{NextStatus: "succeeded"}
	}
	retryable := false
	switch errKind {
	case "":
		// 508 Loop Detected is deterministic by definition; retrying would only extend the loop.
		retryable = status != 508 && StatusMatches(p.RetryOnStatus, status)
	case outbound.KindDNS, outbound.KindConnect, outbound.KindTLS, outbound.KindTimeout, outbound.KindProtocol:
		retryable = p.RetryOnNetwork
	case outbound.KindCanceled:
		retryable = true // interrupted by shutdown, not by the destination
	default:
		retryable = false // blocked by policy, invalid URL, transformation error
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

func (e *Engine) execute(ctx context.Context, c *store.ClaimedDelivery) {
	log := e.log.With("delivery_id", c.ID, "workspace_id", c.WorkspaceID, "destination_id", c.Dest.ID, "attempt", c.Attempt)
	start := time.Now()
	o := store.AttemptOutcome{Status: "failed"}
	var retryAfter time.Duration
	status := 0

	fail := func(kind, msg string) {
		o.ErrorKind, o.ErrorMessage = kind, msg
	}

	ev, err := e.store.GetEvent(ctx, c.WorkspaceID, c.EventID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		fail("internal", "the event no longer exists")
	case err != nil:
		// Database trouble: leave the lease to expire so the attempt is retried.
		log.Error("load event for delivery", "error", err)
		return
	default:
		req, err := BuildRequest(ctx, ev, c.Transform, c.Override, c.BodyOverride, c.Dest.URL)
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
		o.RequestMethod, o.RequestURL, o.RequestHeaders, o.RequestBodySize = req.Method, req.URL, display, len(req.Body)
		resp, err := e.client.Do(ctx, outbound.Request{
			Method: req.Method, URL: req.URL, Headers: send, Body: req.Body,
			Timeout: time.Duration(c.Dest.TimeoutMs) * time.Millisecond, MaxResponseBytes: e.cfg.ResponseCapture,
		})
		if err != nil {
			var oe *outbound.Error
			if errors.As(err, &oe) {
				fail(oe.Kind, oe.Err.Error())
				if oe.Kind == outbound.KindBlocked {
					metrics.OutboundBlocked.Inc()
				}
			} else {
				fail(outbound.KindProtocol, err.Error())
			}
			break
		}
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
	o.Duration = time.Since(start)

	if e.CrashBeforeRecord != nil && e.CrashBeforeRecord(c) {
		return // simulated crash: nothing is recorded; the lease will expire
	}

	kind := o.ErrorKind
	if kind == "http" {
		kind = ""
	}
	d := Decide(c.Dest.RetryPolicy, c.Attempt, c.MaxAttempts, c.DeadlineAt, time.Now(), status, kind, retryAfter, rand.Float64())
	if o.Status == "succeeded" {
		d = Decision{NextStatus: "succeeded"}
	}
	o.NextStatus, o.NextAttemptAt = d.NextStatus, d.NextAt
	if d.NextStatus == "dead" && d.Reason != "" {
		o.ErrorMessage += " (" + d.Reason + ")"
	}

	// The outcome write must not be tied to the request context: after a shutdown cancel
	// we still want to record what happened. Retry briefly on database errors; if the
	// write cannot be made, lease expiry recovers the delivery.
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
	metrics.DeliveryDuration.Observe(o.Duration.Seconds())
	if applied {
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
