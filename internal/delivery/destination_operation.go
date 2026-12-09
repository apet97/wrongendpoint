package delivery

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

type ReceiverResult struct {
	Response       *outbound.Response
	SendError      error
	Operation      *api.ReceiverOperation
	Dispatched     bool
	StartedAt      time.Time
	ObservedAt     time.Time
	RequestWritten bool
}

// SendDestination reserves and settles a synchronous operation before the
// calling surface can use any receiver output.
func SendDestination(ctx context.Context, st *store.Store, client *outbound.Client, start store.SynchronousStart, dest string, revision int64, protected bool, req outbound.Request) (ReceiverResult, error) {
	return SendPreparedDestination(ctx, st, client, start, dest, revision, protected, &req, nil)
}

// SendPreparedDestination can attach a result owner to the shared settlement.
func SendPreparedDestination(ctx context.Context, st *store.Store, client *outbound.Client, start store.SynchronousStart, dest string,
	revision int64, protected bool, req *outbound.Request, save func(context.Context, ReceiverResult) error) (ReceiverResult, error) {
	var claim *store.ClaimedDelivery
	var worker string
	var operation *api.ReceiverOperation
	for attempt := 0; ; attempt++ {
		var err error
		claim, worker, operation, err = st.BeginDestinationTransmission(ctx, start, dest, revision, req.URL, req.Method, protected)
		if err == nil {
			break
		}
		var paced *store.PerformancePaced
		pause := 25 * time.Millisecond
		switch {
		case errors.As(err, &paced):
			pause = paced.Wait
		case !errors.Is(err, store.ErrDestinationCapacity) || (start.Reserve == nil && attempt == 4):
			return ReceiverResult{}, err
		}
		if !start.DispatchDeadline.IsZero() && !time.Now().Add(pause).Before(start.DispatchDeadline) {
			return ReceiverResult{}, store.ErrPerformanceStopped
		}
		// Admission retries happen before any transmission is reserved.
		select {
		case <-ctx.Done():
			return ReceiverResult{}, ctx.Err()
		case <-time.After(pause):
		}
	}
	if claim == nil {
		return ReceiverResult{Operation: operation}, nil
	}
	req.Headers = setHeader(req.Headers, "X-Wrongendpoint-Effect-Id", operation.ID)
	req.Headers = setHeader(req.Headers, "X-Wrongendpoint-Transmission-Id", claim.AttemptID)
	req.Headers = setHeader(req.Headers, "X-Wrongendpoint-Effect-Generation", operation.Generation)
	req.Timeout = time.Duration(claim.Dest.TimeoutMs) * time.Millisecond
	var written atomic.Bool
	if start.Scope == "performance:load" {
		req.RequestWritten = func() { written.Store(true) }
		// Preserve the transport error even when response bytes have arrived.
		req.CapturePartial = true
	}
	sendBy := claim.SendBy
	if !start.DispatchDeadline.IsZero() && start.DispatchDeadline.Before(sendBy) {
		sendBy = start.DispatchDeadline
	}
	var started time.Time
	var gateErr error
	if start.BeforeSend != nil {
		for {
			gateErr = start.BeforeSend(ctx, operation.ID)
			var paced *store.PerformancePaced
			if !errors.As(gateErr, &paced) {
				break
			}
			if !time.Now().Add(paced.Wait).Before(sendBy) {
				gateErr = store.ErrPerformanceStopped
				break
			}
			select {
			case <-ctx.Done():
			case <-time.After(paced.Wait):
			}
			if ctx.Err() != nil {
				gateErr = ctx.Err()
				break
			}
		}
	}
	var resp *outbound.Response
	var sendErr error
	if gateErr != nil {
		sendErr = &outbound.Error{Kind: outbound.KindBlocked, Err: gateErr}
	} else if !time.Now().Before(sendBy) {
		sendErr = &outbound.Error{Kind: outbound.KindBlocked, Err: errors.New("the dispatch lease no longer covers the request")}
	} else {
		wireCtx, cancel := context.WithDeadline(ctx, claim.SendBy.Add(req.Timeout))
		started = time.Now()
		resp, sendErr = client.Do(wireCtx, *req)
		cancel()
	}
	observedAt := time.Now()
	observation := ReceiverResult{Response: resp, SendError: sendErr, Operation: operation, Dispatched: true, StartedAt: started, ObservedAt: observedAt, RequestWritten: resp != nil || written.Load()}
	outcome := receiverOutcome(resp, sendErr, protected)
	if start.ProxyWire != nil || start.Scope == "performance:load" || start.Scope == "contracts:verify" {
		// The exchange is the only owner of receiver status for proxy sends.
		// Generic delivery diagnostics have different disclosure grants.
		outcome.ResponseStatus = nil
	}
	if start.Scope == "performance:load" {
		if resp != nil && resp.Truncated {
			// Reaching the local read limit does not establish remote completion.
			outcome.NextStatus, outcome.ErrorKind = "held", "ambiguous"
		}
		if outcome.NextStatus == "held" {
			// Keep shared capacity charged while a receiver may still be executing.
			outcome.Status = "lost"
		}
	}
	if !started.IsZero() {
		outcome.Duration = observedAt.Sub(started)
	}
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	complete := func(ctx context.Context) error {
		applied, err := st.CompleteAttempt(ctx, claim, worker, outcome)
		if err != nil {
			return err
		}
		if !applied {
			return ErrEffectSettlement
		}
		if save != nil {
			return save(ctx, observation)
		}
		return nil
	}
	var err error
	if save != nil {
		err = st.Atomic(settle, complete)
	} else {
		err = complete(settle)
	}
	if err != nil {
		// Invocation and write confirmation are measured locally. The
		// receiver outcome itself remains unavailable after a failed commit.
		return ReceiverResult{Operation: operation, StartedAt: started, ObservedAt: observedAt, RequestWritten: observation.RequestWritten}, nil
	}
	operation.Status = "settled"
	if outcome.NextStatus == "held" {
		operation.Status = "held"
	}
	return observation, nil
}

func receiverOutcome(resp *outbound.Response, err error, protected bool) store.AttemptOutcome {
	o := store.AttemptOutcome{Status: "failed", NextStatus: "held", ErrorKind: "ambiguous", ProtectedRequest: protected}
	if err != nil {
		var oe *outbound.Error
		if errors.As(err, &oe) && (oe.Kind == outbound.KindBlocked || oe.Kind == outbound.KindInvalidURL || oe.Kind == outbound.KindDNS) {
			o.NextStatus, o.ErrorKind = "dead", oe.Kind
		}
		return o
	}
	o.ResponseStatus = &resp.Status
	switch {
	case resp.Status == 101 || resp.Status >= 200 && resp.Status < 300:
		o.Status, o.NextStatus, o.ErrorKind = "succeeded", "succeeded", ""
	case resp.Status == 401 || resp.Status == 403:
		o.NextStatus, o.ErrorKind = "dead", "authentication_rejected"
	default:
		o.NextStatus, o.ErrorKind = "dead", "http"
	}
	return o
}
