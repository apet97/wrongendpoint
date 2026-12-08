package delivery

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/store"
)

func (e *Engine) executePublication(ctx context.Context, c *store.ClaimedDelivery) error {
	var req outbound.Request
	var wire *store.PublisherWire
	reserve, cancel := context.WithDeadline(ctx, c.SendBy)
	err := e.store.Atomic(reserve, func(ctx context.Context) error {
		ok, err := e.store.ReserveRenderedDeliveryTransmission(ctx, c, e.cfg.WorkerID, true, c.Dest.URL, http.MethodPost)
		if err != nil {
			return err
		}
		if !ok {
			return store.ErrDestinationBinding
		}
		// Budget reservation may wait. Read current keys, authority and body
		// after that wait, while the transaction can still abort the charge.
		wire, err = e.store.PublisherWire(ctx, c)
		if err != nil {
			return err
		}
		headers, err := PublisherSignature(wire.Body, c.ID, wire.Secrets, time.Now())
		if err != nil {
			return err
		}
		req = outbound.Request{URL: c.Dest.URL, Method: http.MethodPost, Headers: headers, Body: wire.Body,
			Timeout: time.Duration(c.Dest.TimeoutMs) * time.Millisecond, MaxResponseBytes: 1}
		return nil
	})
	cancel()
	o := store.AttemptOutcome{Status: "failed", NextStatus: "cancelled", ErrorKind: "config", ProtectedRequest: true}
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrExecutionApproval), errors.Is(err, store.ErrDestinationBinding):
	case errors.Is(err, store.ErrTransmissionBudget):
		o.ErrorKind = "budget"
	case err != nil:
		return err
	default:
		if time.Now().Before(c.SendBy) {
			wireCtx, stop := context.WithDeadline(ctx, c.SendBy.Add(req.Timeout))
			resp, sendErr := e.client.Do(wireCtx, req)
			stop()
			o = receiverOutcome(resp, sendErr, true)
			if sendErr == nil && wire.Deduplicates && (resp.Status == 429 || resp.Status == 503) && c.Attempt < c.MaxAttempts {
				now := time.Now()
				delay := time.Second
				for _, h := range resp.Headers {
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
		}
	}
	settle, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	applied, err := e.store.CompleteAttempt(settle, c, e.cfg.WorkerID, o)
	if err != nil || !applied {
		return ErrEffectSettlement
	}
	return nil
}
