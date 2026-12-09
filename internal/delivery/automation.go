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
		contentType := c.AutomationContentType
		if contentType == "" {
			contentType = "application/json"
		}
		render := &rules.OutRequest{Method: http.MethodPost, URL: c.Dest.URL, Body: c.BodyOverride,
			Headers: [][2]string{{"Content-Type", contentType}}}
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
	response, wireErr, started := e.writeReserved(ctx, c, prepared, outbound.Request{Method: http.MethodPost, URL: c.Dest.URL,
		Headers: headers, Body: c.BodyOverride, Timeout: time.Duration(c.Dest.TimeoutMs) * time.Millisecond, MaxResponseBytes: 1},
		func(ctx context.Context) error { return e.store.GuardAutomationWrite(ctx, c, e.cfg.WorkerID) })
	if !started {
		if errors.Is(wireErr, store.ErrExecutionApproval) || errors.Is(wireErr, store.ErrDestinationBinding) {
			return o, nil
		}
		return o, wireErr
	}
	o = receiverOutcome(response, wireErr, true)
	if c.Trigger == "workflow" {
		var tlsError *outbound.Error
		switch {
		case wireErr == nil:
			o.CertificateExpiresAt = response.CertificateExpiresAt
		case errors.As(wireErr, &tlsError) && tlsError.ExpiredCertificateAt != nil:
			o.NextStatus, o.ErrorKind = "dead", "tls_expired"
			o.CertificateExpiresAt = tlsError.ExpiredCertificateAt
		}
	}
	o.PublisherDispatched = true
	if c.ReceiverDedup && wireErr == nil && (response.Status == 429 || response.Status == 503) {
		now := time.Now()
		var requested time.Duration
		for _, header := range response.Headers {
			if http.CanonicalHeaderKey(header[0]) == "Retry-After" {
				requested, _ = RetryAfter(header[1], now)
				break
			}
		}
		decision := Decide(c.Dest.RetryPolicy, c.Attempt, c.MaxAttempts, c.DeadlineAt, now, response.Status, "", requested, 0.5)
		if decision.NextStatus == "pending" {
			o.NextStatus, o.NextAttemptAt = decision.NextStatus, decision.NextAt
		}
	}
	return o, nil
}

// Keep the guard transaction alive through the physical write, then release
// its locks while the worker waits for the receiver's response.
func (e *Engine) writeReserved(ctx context.Context, c *store.ClaimedDelivery, prepared func(), req outbound.Request, guard func(context.Context) error) (*outbound.Response, error, bool) {
	return e.writeReservedBefore(ctx, c, prepared, req, func(ctx context.Context) (time.Time, error) {
		return time.Time{}, guard(ctx)
	})
}

func (e *Engine) writeReservedBefore(ctx context.Context, c *store.ClaimedDelivery, prepared func(), req outbound.Request, guard func(context.Context) (time.Time, error)) (*outbound.Response, error, bool) {
	wireCtx, cancel := context.WithDeadline(ctx, c.LeaseExpiresAt)
	defer cancel()
	type wireResult struct {
		response *outbound.Response
		err      error
	}
	var done chan wireResult
	err := e.store.Atomic(wireCtx, func(ctx context.Context) error {
		deadline, err := guard(ctx)
		if err != nil {
			return err
		}
		if !time.Now().Before(c.SendBy) {
			return store.ErrDestinationBinding
		}
		requestCtx := wireCtx
		cancelRequest := func() {}
		if !deadline.IsZero() {
			req.WriteDeadline = deadline
			if !time.Now().Before(deadline) {
				return store.ErrExecutionApproval
			}
			requestCtx, cancelRequest = context.WithDeadline(wireCtx, deadline)
		}
		written := make(chan struct{})
		req.WriteFinished = sync.OnceFunc(func() { close(written) })
		done = make(chan wireResult, 1)
		go func() {
			defer req.WriteFinished()
			defer cancelRequest()
			response, err := e.client.Do(requestCtx, req)
			done <- wireResult{response, err}
		}()
		<-written
		return nil
	})
	prepared()
	if done == nil {
		return nil, err, false
	}
	if err != nil {
		cancel()
	}
	result := <-done
	return result.response, result.err, true
}
