package delivery

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/store"
)

func (e *Engine) executeAutomation(ctx context.Context, c *store.ClaimedDelivery, prepared func()) error {
	start := time.Now()
	outcome := store.AttemptOutcome{Status: "failed", NextStatus: "cancelled", ErrorKind: "config", ProtectedRequest: true}
	if c.Dest.VerificationMethod != "operator_test" && c.Dest.VerificationMethod != "local_enrollment" && start.Before(c.DeadlineAt) {
		render := &rules.OutRequest{Method: http.MethodPost, URL: c.Dest.URL, Body: c.BodyOverride,
			Headers: [][2]string{{"Content-Type", "application/json"}}}
		headers, display, err := Finalize(render, DeliveryIdentity{DeliveryID: c.ID, Attempt: c.Attempt}, c.Auth, start)
		if err == nil {
			reserve, cancel := context.WithDeadline(ctx, c.SendBy)
			ok, reserveErr := e.store.ReserveRenderedDeliveryTransmission(reserve, c, e.cfg.WorkerID, true, render.URL, render.Method)
			cancel()
			switch {
			case errors.Is(reserveErr, store.ErrExecutionApproval), errors.Is(reserveErr, store.ErrDestinationBinding), errors.Is(reserveErr, store.ErrRootBudget):
			case errors.Is(reserveErr, store.ErrTransmissionBudget):
				outcome.ErrorKind = "budget"
			case reserveErr != nil:
				return reserveErr
			case ok:
				if e.cfg.AfterAutomationReservation != nil {
					e.cfg.AfterAutomationReservation(ctx, c)
				}
				outcome, err = e.writeAutomation(ctx, c, prepared, headers)
				if err != nil {
					return err
				}
			}
		}
		outcome.RequestMethod, outcome.RequestHeaders = http.MethodPost, display
	}
	prepared()
	outcome.Duration = time.Since(start)
	if e.CrashBeforeRecord != nil && e.CrashBeforeRecord(c) {
		return nil
	}
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	applied, err := e.store.CompleteAttempt(settle, c, e.cfg.WorkerID, outcome)
	if err != nil {
		return err
	}
	if applied && e.OnAttempt != nil {
		e.OnAttempt(c.WorkspaceID, c.ID, outcome.NextStatus)
	}
	return nil
}

func (e *Engine) writeAutomation(ctx context.Context, c *store.ClaimedDelivery, prepared func(), headers [][2]string) (store.AttemptOutcome, error) {
	o := store.AttemptOutcome{Status: "failed", NextStatus: "cancelled", ErrorKind: "config", ProtectedRequest: true}
	wireCtx, cancel := context.WithDeadline(ctx, c.LeaseExpiresAt)
	defer cancel()
	type wireResult struct {
		response *outbound.Response
		err      error
	}
	var done chan wireResult
	err := e.store.Atomic(wireCtx, func(ctx context.Context) error {
		if err := e.store.GuardAutomationWrite(ctx, c, e.cfg.WorkerID); err != nil {
			return err
		}
		if !time.Now().Before(c.SendBy) {
			return store.ErrDestinationBinding
		}
		written := make(chan struct{})
		release := sync.OnceFunc(func() { close(written) })
		done = make(chan wireResult, 1)
		go func() {
			defer release()
			r, err := e.client.Do(wireCtx, outbound.Request{Method: http.MethodPost, URL: c.Dest.URL, Headers: headers, Body: c.BodyOverride,
				Timeout: time.Duration(c.Dest.TimeoutMs) * time.Millisecond, MaxResponseBytes: 1, WriteFinished: release})
			done <- wireResult{r, err}
		}()
		<-written
		return nil
	})
	prepared()
	if done == nil {
		if errors.Is(err, store.ErrExecutionApproval) || errors.Is(err, store.ErrDestinationBinding) {
			return o, nil
		}
		return o, err
	}
	if err != nil {
		cancel()
	}
	result := <-done
	o = receiverOutcome(result.response, result.err, true)
	o.PublisherDispatched = true
	if c.ReceiverDedup && result.err == nil && (result.response.Status == 429 || result.response.Status == 503) {
		now := time.Now()
		var requested time.Duration
		for _, header := range result.response.Headers {
			if http.CanonicalHeaderKey(header[0]) == "Retry-After" {
				requested, _ = RetryAfter(header[1], now)
				break
			}
		}
		decision := Decide(c.Dest.RetryPolicy, c.Attempt, c.MaxAttempts, c.DeadlineAt, now, result.response.Status, "", requested, 0.5)
		if decision.NextStatus == "pending" {
			o.NextStatus, o.NextAttemptAt = decision.NextStatus, decision.NextAt
		}
	}
	return o, nil
}
