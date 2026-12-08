package delivery

import (
	"context"
	"errors"
	"time"

	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/store"
)

// SendDestination reserves and settles a synchronous operation before the
// calling surface can use any receiver output.
func SendDestination(ctx context.Context, st *store.Store, client *outbound.Client, ws, dest string, revision int64, action string, protected bool, req outbound.Request) (*outbound.Response, error, error) {
	var claim *store.ClaimedDelivery
	var worker string
	for attempt := 0; ; attempt++ {
		var err error
		claim, worker, err = st.BeginDestinationTransmission(ctx, ws, dest, revision, action, req.URL, req.Method, protected)
		if err == nil {
			break
		}
		if !errors.Is(err, store.ErrDestinationCapacity) || attempt == 4 {
			return nil, nil, err
		}
		// A busy claim transaction can release the shared slot lock before
		// any transmission is reserved. Retrying admission cannot repeat a send.
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	req.Timeout = time.Duration(claim.Dest.TimeoutMs) * time.Millisecond
	wireCtx, cancel := context.WithDeadline(ctx, claim.SendBy.Add(req.Timeout))
	started := time.Now()
	resp, sendErr := client.Do(wireCtx, req)
	cancel()
	outcome := receiverOutcome(resp, sendErr, protected)
	outcome.Duration = time.Since(started)
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	applied, err := st.CompleteAttempt(settle, claim, worker, outcome)
	if err != nil || !applied {
		return nil, nil, ErrEffectSettlement
	}
	return resp, sendErr, nil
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
	case resp.Status >= 200 && resp.Status < 300:
		o.Status, o.NextStatus, o.ErrorKind = "succeeded", "succeeded", ""
	case resp.Status == 401 || resp.Status == 403:
		o.NextStatus, o.ErrorKind = "dead", "authentication_rejected"
	default:
		o.NextStatus, o.ErrorKind = "dead", "http"
	}
	return o
}
