package delivery

import (
	"context"
	"errors"
	"time"

	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

type WorkflowConnectors struct {
	Drivers []connectors.Driver
	Allow   func(connectors.Binding, connectors.Driver) bool
}

func (e *Engine) prepareWorkflowConnector(ctx context.Context, b connectors.Binding, input api.ConnectorInput) (connectors.Send, *api.DestinationAuth, int, error) {
	for _, driver := range e.WorkflowConnectors.Drivers {
		if driver.ID != b.Action || driver.Version != b.Version {
			continue
		}
		if !e.WorkflowConnectors.Allow(b, driver) {
			break
		}
		size, err := connectors.InputBytes(driver.ConnectorAction, input)
		if err != nil {
			return nil, nil, 0, err
		}
		send, err := driver.Prepare(b, input)
		if err != nil {
			return nil, nil, 0, err
		}
		credential, err := e.store.ConnectorCredential(ctx, b)
		if err != nil {
			return nil, nil, 0, err
		}
		if !driver.CheckCredential(b, credential, e.client.Policy()) {
			break
		}
		return send, credential, ConnectorWireBudget(size), nil
	}
	return nil, nil, 0, store.ErrConnectorBinding
}

// ConnectorWireBudget includes JSON and MIME encoding, protocol framing, and
// the maximum response bytes observed by the single-transmission drivers.
func ConnectorWireBudget(size int) int { return 6*size + 8192 + outbound.ConnectorResponseLimit }

func ConnectorOutcome(result connectors.Status, duration time.Duration) (store.AttemptOutcome, string) {
	o := store.AttemptOutcome{Status: "failed", NextStatus: "dead", ProtectedRequest: true, Duration: duration}
	switch result {
	case connectors.Acknowledged:
		o.Status, o.NextStatus = "succeeded", "succeeded"
		return o, "acknowledged"
	case connectors.Rejected:
		o.ErrorKind = "rejected"
		return o, "rejected"
	case connectors.Unroutable:
		o.ErrorKind = "unroutable"
		return o, "unroutable"
	default:
		o.NextStatus, o.ErrorKind = "held", "ambiguous"
		return o, "held"
	}
}

func (e *Engine) runWorkflowConnector(ctx context.Context, work *store.WorkflowConnectorWork, prepared func()) error {
	c := &work.Claim
	if e.cfg.AfterAutomationReservation != nil {
		e.cfg.AfterAutomationReservation(ctx, c)
	}
	started := time.Now()
	o := store.AttemptOutcome{Status: "failed", NextStatus: "cancelled", ErrorKind: "action_denied", ProtectedRequest: true}
	wire, stop := context.WithDeadline(ctx, c.LeaseExpiresAt)
	defer stop()
	err := e.store.Atomic(wire, func(ctx context.Context) error {
		var send connectors.Send
		var credential *api.DestinationAuth
		err := e.store.GuardWorkflowConnector(ctx, c, e.cfg.WorkerID, func(binding connectors.Binding) error {
			var err error
			send, credential, _, err = e.prepareWorkflowConnector(ctx, binding, work.Input)
			return err
		})
		if err != nil {
			return err
		}
		if !time.Now().Before(c.SendBy) {
			return store.ErrConnectorBinding
		}
		attempt, cancel := context.WithTimeout(ctx, connectors.Timeout)
		defer cancel()
		result := send(attempt, e.client, credential)
		o, _ = ConnectorOutcome(result, time.Since(started))
		return nil
	})
	prepared()
	switch {
	case errors.Is(err, store.ErrWorkflowCancelled):
		o.ErrorKind = "cancelled"
	case errors.Is(err, store.ErrConnectorBinding), errors.Is(err, store.ErrExecutionApproval), errors.Is(err, connectors.ErrInput):
	case err != nil:
		// The attempted write boundary cannot be proven if its transaction
		// loses continuity. Keep the existing reservation for the reaper.
		return err
	}
	if e.CrashBeforeRecord != nil && e.CrashBeforeRecord(c) {
		return nil
	}
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	// Connector dispositions are available through authorized receipts.
	// The generic delivery stream has a separate, broader audience.
	_, err = e.store.CompleteAttempt(settle, c, e.cfg.WorkerID, o)
	return err
}

func (e *Engine) reserveWorkflowConnector(ctx, attemptCtx context.Context) bool {
	reserve, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	work, err := e.store.ReserveWorkflowConnector(reserve, e.cfg.WorkerID, func(ctx context.Context, b connectors.Binding, input api.ConnectorInput) (int, error) {
		_, _, cost, err := e.prepareWorkflowConnector(ctx, b, input)
		return cost, err
	})
	if err != nil && ctx.Err() == nil {
		e.log.Warn("workflow connector reservation deferred", "error", err)
	}
	if work == nil {
		return false
	}
	e.launch(func(prepared func()) {
		if err := e.runWorkflowConnector(attemptCtx, work, prepared); err != nil {
			e.log.Warn("workflow connector settlement deferred", "delivery_id", work.Claim.ID, "error", err)
		}
	})
	return true
}
