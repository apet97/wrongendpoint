package delivery

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/store"
)

func (e *Engine) executeSequence(ctx context.Context, c *store.ClaimedDelivery, prepared func()) error {
	start := time.Now()
	outcome, err := e.sendSequence(ctx, c, prepared)
	if err != nil {
		return err
	}
	prepared()
	if e.CrashBeforeRecord != nil && e.CrashBeforeRecord(c) {
		return nil
	}
	outcome.Duration = time.Since(start)
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	applied, err := e.store.CompleteAttempt(settle, c, e.cfg.WorkerID, outcome)
	if applied && e.OnAttempt != nil {
		e.OnAttempt(c.WorkspaceID, c.ID, outcome.NextStatus)
	}
	return err
}

func (e *Engine) sendSequence(ctx context.Context, c *store.ClaimedDelivery, prepared func()) (store.AttemptOutcome, error) {
	o := store.AttemptOutcome{Status: "failed", NextStatus: "dead", ErrorKind: "config", ProtectedRequest: true}
	ev, err := e.store.GetEvent(ctx, c.WorkspaceID, c.EventID)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrProtectedCapture) {
		o.ErrorKind = "evidence_unavailable"
		return o, nil
	}
	if err != nil {
		return o, err
	}
	if !SequenceMethod(ev.Method) || c.ReplayProjection == nil || c.Auth.Type != "none" {
		return o, nil
	}
	ev.Project(*c.ReplayProjection)
	ev.Project(ev.Redaction)
	if len(ev.Body) > rules.MaxTransformedBody || e.store.ProtectedOutput(string(ev.Body)) {
		return o, nil
	}
	// Use only the approved receiver. Captured paths, queries, routing and
	// credential headers have no authority to select or configure the send.
	req := rules.OutRequest{Method: ev.Method, URL: c.Dest.URL, Body: ev.Body}
	for _, h := range ev.Headers {
		name := http.CanonicalHeaderKey(h.Name)
		if (name == "Content-Type" || name == "Accept") && !e.store.ProtectedOutput(h.Value) {
			req.Headers = append(req.Headers, [2]string{name, h.Value})
		}
	}
	headers, _, err := Finalize(&req, DeliveryIdentity{EventID: ev.ID, DeliveryID: c.ID, Attempt: c.Attempt}, nil, time.Now())
	if err != nil {
		return o, nil
	}
	o.RequestMethod = ev.Method
	reserve, cancel := context.WithDeadline(ctx, c.SendBy)
	ok, err := e.store.ReserveSequenceTransmission(reserve, c, e.cfg.WorkerID, req.URL, req.Method, len(req.Body))
	cancel()
	if errors.Is(err, store.ErrExecutionApproval) || errors.Is(err, store.ErrDestinationBinding) || errors.Is(err, store.ErrSequenceChanged) ||
		errors.Is(err, store.ErrRootBudget) || errors.Is(err, store.ErrOrderedWriteStopped) || errors.Is(err, store.ErrTransmissionBudget) {
		return o, nil
	}
	if err != nil || !ok {
		return o, err
	}
	if e.cfg.AfterAutomationReservation != nil {
		e.cfg.AfterAutomationReservation(ctx, c)
	}
	resp, wireErr, started := e.writeReservedBefore(ctx, c, prepared, outbound.Request{
		Method: req.Method, URL: req.URL, Headers: headers, Body: req.Body,
		Timeout: time.Duration(c.Dest.TimeoutMs) * time.Millisecond, MaxResponseBytes: 1,
	}, func(ctx context.Context) (time.Time, error) {
		return e.store.GuardSequenceWrite(ctx, c, e.cfg.WorkerID, req.URL)
	})
	if !started {
		if errors.Is(wireErr, store.ErrSequenceEvidence) {
			o.ErrorKind = "evidence_unavailable"
		}
		return o, nil
	}
	o = receiverOutcome(resp, wireErr, true)
	if wireErr == nil && (resp.Status >= 500 || resp.Status == http.StatusRequestTimeout) {
		o.NextStatus, o.ErrorKind = "held", "ambiguous"
	}
	return o, nil
}

func SequenceMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return true
	}
	return false
}
