package delivery

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

var ErrEffectSettlement = errors.New("the effect settlement could not be confirmed")

// ExecuteProfileEffect uses the same durable boundary for a synchronous API
// caller and a detached worker reclaiming work before first transmission.
func ExecuteProfileEffect(ctx context.Context, st *store.Store, client *outbound.Client, claim *store.ClaimedDelivery, worker string) (store.EffectOperation, error) {
	return executeProfileEffect(ctx, st, client, claim, worker, func() {})
}

func executeProfileEffect(ctx context.Context, st *store.Store, client *outbound.Client, claim *store.ClaimedDelivery, worker string, prepared func()) (store.EffectOperation, error) {
	var req outbound.Request
	reserve, cancel := context.WithDeadline(ctx, claim.SendBy)
	err := st.Atomic(reserve, func(ctx context.Context) error {
		d := &api.Destination{ID: claim.Dest.ID, URL: claim.Dest.URL, DispatchVersion: claim.Dest.DispatchVersion}
		auth, err := st.AuthProfileForDispatch(ctx, claim.WorkspaceID, claim.EffectProfileID, claim.EffectRevision, d, outbound.OriginOf(d.URL))
		if err != nil {
			return err
		}
		body := []byte(`{"type":"wrongendpoint.profile_test"}`)
		headers, _, err := Finalize(&rules.OutRequest{Method: http.MethodPost, URL: d.URL, Body: body, Headers: [][2]string{{"Content-Type", "application/json"}}}, DeliveryIdentity{}, auth, time.Now())
		if err != nil {
			return err
		}
		headers = append(headers, [2]string{"X-Wrongendpoint-Effect-Id", claim.ID},
			[2]string{"X-Wrongendpoint-Transmission-Id", claim.AttemptID}, [2]string{"X-Wrongendpoint-Effect-Generation", claim.EffectGeneration})
		req = outbound.Request{Method: http.MethodPost, URL: d.URL, Headers: headers, Body: body,
			Timeout: time.Duration(claim.Dest.TimeoutMs) * time.Millisecond, MaxResponseBytes: 16 << 10}
		ok, err := st.ReserveRenderedDeliveryTransmission(ctx, claim, worker, true, req.URL, req.Method)
		if err == nil && !ok {
			return store.ErrConflict
		}
		return err
	})
	cancel()
	prepared()
	var result store.AttemptOutcome
	outcome := "protected"
	switch {
	case errors.Is(err, store.ErrExecutionApproval):
		result = store.AttemptOutcome{Status: "failed", NextStatus: "cancelled", ErrorKind: "config", ProtectedRequest: true}
		outcome = "cancelled"
		if claim.AmbiguousRetry {
			result.NextStatus, result.ErrorKind, outcome = "held", "ambiguous", "held"
		}
	case err != nil:
		return store.EffectOperation{}, err
	default:
		rctx, cancelSend := context.WithDeadline(ctx, claim.SendBy.Add(req.Timeout))
		resp, sendErr := client.Do(rctx, req)
		cancelSend()
		result = receiverOutcome(resp, sendErr, true)
		if result.NextStatus == "held" {
			outcome = "held"
		}
	}
	settle, cancelSettle := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelSettle()
	applied, err := st.CompleteAttempt(settle, claim, worker, result)
	if err != nil || !applied {
		return store.EffectOperation{}, ErrEffectSettlement
	}
	return store.EffectOperation{ID: claim.ID, Outcome: outcome}, nil
}
