package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/store"
)

type Alerts struct {
	Store           *store.Store
	Client          *outbound.Client
	RequireVerified bool
	Log             *slog.Logger
}

func (a *Alerts) Run(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		if err := a.Evaluate(ctx); err != nil && ctx.Err() == nil {
			a.Log.Error("evaluate alerts", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
func (a *Alerts) Evaluate(ctx context.Context) error {
	notices, err := a.Store.ReserveAlerts(ctx, a.RequireVerified)
	if err != nil {
		return err
	}
	// Each workspace's notices share an admission lock and slot budget.
	// Submit them in sequence while independent workspaces can send in parallel.
	groups := make(map[string][]store.AlertNotice)
	for _, n := range notices {
		groups[n.WorkspaceID] = append(groups[n.WorkspaceID], n)
	}
	var wg sync.WaitGroup
	for _, group := range groups {
		wg.Go(func() {
			for _, n := range group {
				if outcome := a.send(ctx, n); outcome != "" {
					if err := a.Store.FinishAlert(ctx, n, outcome); err != nil && ctx.Err() == nil {
						a.Log.Error("finish alert", "id", n.ID, "error", err)
					}
				}
			}
		})
	}
	wg.Wait()
	return nil
}

// send returns a fallback outcome only when no shared receiver operation started.
func (a *Alerts) send(ctx context.Context, n store.AlertNotice) string {
	if n.Blocked {
		return "blocked"
	}
	data := map[string]any{"id": n.ID, "rule_id": n.RuleID, "type": n.Kind, "observed": n.Observed, "threshold": n.Threshold, "fired_at": n.FiredAt}
	if n.SubjectDestinationID != nil {
		data["subject_destination_id"] = *n.SubjectDestinationID
	}
	if n.IncidentID != nil {
		data["incident_id"] = *n.IncidentID
	}
	if n.Format == "slack" {
		data = map[string]any{"text": fmt.Sprintf("WrongEndpoint alert: %s (observed %d, threshold %d); rule %s", n.Kind, n.Observed, n.Threshold, n.RuleID)}
	}
	body, err := json.Marshal(data)
	if err != nil {
		return "failed"
	}
	req := rules.OutRequest{Body: body, Headers: [][2]string{{"Content-Type", "application/json"}, {"X-WrongEndpoint-Alert-Id", n.ID}}}
	headers, _, err := Finalize(&req, DeliveryIdentity{}, n.Auth, time.Now())
	if err != nil {
		return "blocked"
	}
	protected := (n.Auth != nil && n.Auth.Type != "none") || a.Store.ProtectedDispatch(n.URL, headers)
	_, dispatchErr := SendDestination(ctx, a.Store, a.Client, store.SynchronousStart{
		StartIdentity: store.StartIdentity{WorkspaceID: n.WorkspaceID}, ActorKind: "system", FiringID: n.ID,
	}, n.DestinationID, n.DispatchVersion, protected,
		outbound.Request{Method: http.MethodPost, URL: n.URL, Headers: headers, Body: body, MaxResponseBytes: 1024})
	if n.IncidentID != nil && (errors.Is(dispatchErr, store.ErrDestinationCapacity) || errors.Is(dispatchErr, store.ErrTransmissionBudget)) {
		if err := a.Store.DeferIncidentAlert(ctx, n); err != nil && ctx.Err() == nil {
			a.Log.Error("defer incident alert", "id", n.ID, "error", err)
		}
		return ""
	}
	if dispatchErr != nil {
		return "blocked"
	}
	return ""
}
