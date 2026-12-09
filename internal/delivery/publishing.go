package delivery

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/store"
)

func (e *Engine) executePublication(ctx context.Context, c *store.ClaimedDelivery, prepared func()) error {
	reserve, cancel := context.WithDeadline(ctx, c.SendBy)
	err := e.store.Atomic(reserve, func(ctx context.Context) error {
		ok, err := e.store.ReserveRenderedDeliveryTransmission(ctx, c, e.cfg.WorkerID, true, c.Dest.URL, http.MethodPost)
		if err == nil && !ok {
			return store.ErrDestinationBinding
		}
		if err != nil {
			return err
		}
		wire, err := e.store.PublisherWire(ctx, c)
		if err != nil {
			return err
		}
		return e.store.ArmPublisherWrite(ctx, c, wire.KeyIDs)
	})
	cancel()
	o := store.AttemptOutcome{Status: "failed", NextStatus: "cancelled", ErrorKind: "config", ProtectedRequest: true}
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrExecutionApproval), errors.Is(err, store.ErrDestinationBinding):
	case errors.Is(err, store.ErrTransmissionBudget), errors.Is(err, store.ErrRootBudget):
		o.ErrorKind = "budget"
	case err != nil:
		return err
	default:
		if e.cfg.AfterPublicationReservation != nil {
			e.cfg.AfterPublicationReservation(ctx, c)
		}
		if time.Now().Before(c.SendBy) {
			o, err = e.writePublication(ctx, c, prepared)
			if err != nil {
				return err
			}
		}
	}

	prepared()
	settle, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	applied, err := e.store.CompleteAttempt(settle, c, e.cfg.WorkerID, o)
	if err != nil || !applied {
		return ErrEffectSettlement
	}
	return nil
}

// The reservation is durable before any I/O. Re-read live authority after that
// commit and retain its row locks through the HTTP/1 request write. A mutation
// that wins first changes the validation snapshot. A mutation that loses can
// acknowledge only after the guarded request has crossed the write boundary.
func (e *Engine) writePublication(ctx context.Context, c *store.ClaimedDelivery, prepared func()) (store.AttemptOutcome, error) {
	o := store.AttemptOutcome{Status: "failed", NextStatus: "cancelled", ErrorKind: "config", ProtectedRequest: true}
	wireCtx, stop := context.WithDeadline(ctx, c.LeaseExpiresAt)
	defer stop()
	type result struct {
		response *outbound.Response
		err      error
	}
	var done chan result
	var dedup bool
	err := e.store.Atomic(wireCtx, func(ctx context.Context) error {
		wire, err := e.store.PublisherWire(ctx, c)
		if err != nil {
			return err
		}
		if err := e.store.GuardPublisherAttempt(ctx, c, e.cfg.WorkerID, wire.KeyIDs); err != nil {
			return err
		}
		if !time.Now().Before(c.SendBy) {
			return store.ErrDestinationBinding
		}
		headers, err := PublisherSignature(wire.Body, c.ID, wire.Secrets, time.Now())
		if err != nil {
			return err
		}
		dedup = wire.Deduplicates
		written := make(chan struct{})
		release := sync.OnceFunc(func() { close(written) })
		done = make(chan result, 1)
		req := outbound.Request{URL: c.Dest.URL, Method: http.MethodPost, Headers: headers, Body: wire.Body,
			Timeout: time.Duration(c.Dest.TimeoutMs) * time.Millisecond, MaxResponseBytes: 1, WriteFinished: release}
		go func() {
			defer release()
			r, err := e.client.Do(wireCtx, req)
			done <- result{r, err}
		}()
		<-written // The transport and transaction share the bounded wire deadline.
		return e.store.FinishPublisherWrite(ctx, c)
	})
	prepared()
	if done == nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrExecutionApproval) || errors.Is(err, store.ErrDestinationBinding) {
			return o, nil
		}
		return o, err
	}
	if err != nil {
		stop()
	}
	r := <-done
	o = receiverOutcome(r.response, r.err, true)
	o.PublisherDispatched = true
	if r.err == nil && dedup && (r.response.Status == 429 || r.response.Status == 503) && c.Attempt < c.MaxAttempts {
		now := time.Now()
		delay := time.Second
		for _, h := range r.response.Headers {
			if http.CanonicalHeaderKey(h[0]) == "Retry-After" {
				requested, _ := RetryAfter(h[1], now)
				delay = max(delay, requested)
				break
			}
		}
		next := now.Add(delay)
		if next.Before(c.DeadlineAt) {
			o.NextStatus, o.NextAttemptAt = "pending", next
		}
	}
	return o, nil
}
