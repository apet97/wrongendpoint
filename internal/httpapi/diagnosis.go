package httpapi

import (
	"context"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
	"net/http"
	"slices"
	"unicode/utf8"
)

func diagnose(status string, paused, verified, open bool, attempts []api.AttemptEvidence) string {
	switch {
	case status == "succeeded" || status == "cancelled":
		return ""
	case !verified:
		return "unverified_destination"
	case paused:
		return "paused"
	case open:
		return "circuit_open"
	}
	for _, a := range attempts {
		if a.Status == "running" {
			continue
		}
		if a.ResponseStatus != nil {
			switch n := *a.ResponseStatus; {
			case n == 401 || n == 403:
				return "auth_rejected"
			case n == 429:
				return "rate_limited"
			case n == 408 || n == 504:
				return "timeout"
			case n >= 400 && n < 500:
				return "payload_rejected"
			case n >= 500:
				return "destination_down"
			}
		}
		switch a.ErrorKind {
		case "timeout":
			return "timeout"
		case "transform":
			return "transform_error"
		case "blocked", "invalid_url":
			return "blocked_by_policy"
		case "connect", "dns", "tls", "protocol":
			return "destination_down"
		}
	}
	return ""
}
func (s *Server) registerDiagnostics() {
	reg(s, http.MethodGet, "/deliveries/{id}/diagnosis", "diagnose-delivery", "Deliveries", "Explain a delivery failure or claim gate", perm(api.RoleViewer, "deliveries:read"), func(ctx context.Context, in *IDIn) (*Out[api.Diagnosis], error) {
		p := mustPrincipal(ctx)
		ws := p.WorkspaceID
		d, err := s.store.GetDelivery(ctx, ws, in.ID)
		if err != nil {
			return nil, s.mapStoreErr(err, "The delivery")
		}
		dest, err := s.store.GetDestination(ctx, ws, d.DestinationID, s.requireVerified())
		if err != nil {
			return nil, s.mapStoreErr(err, "The destination")
		}
		a, err := s.store.RecentAttemptEvidence(ctx, ws, d.ID, 5, false)
		if err != nil {
			return nil, s.mapStoreErr(err, "attempts")
		}
		v := api.Diagnosis{DeliveryID: d.ID, Verified: dest.Verified, Paused: dest.Paused, CircuitOpen: dest.Health.CircuitState == "open" || dest.Health.CircuitState == "half_open", Evidence: a, NextActions: []api.NextAction{}}
		v.Classification = diagnose(d.Status, v.Paused, v.Verified, v.CircuitOpen, a)
		if v.Classification == "" && p.HasScope("diagnostics:original") && p.HasScope("events:read") && canReveal(p) {
			original, err := s.store.RecentAttemptEvidence(ctx, ws, d.ID, 5, true)
			if err != nil {
				return nil, s.mapStoreErr(err, "protected attempt evidence")
			}
			if v.Classification = diagnose(d.Status, v.Paused, v.Verified, v.CircuitOpen, original); v.Classification != "" {
				if err := s.audit(ctx, "delivery.receiver_diagnose", "delivery", d.ID, nil); err != nil {
					return nil, err
				}
			}
		}
		if v.Classification == "" {
			return nil, errConflict("diagnosis_not_applicable", "There is no classified failure or active gate for this delivery.")
		}
		add := func(op, id string) {
			for _, o := range s.ops {
				if o.ID == op && o.allows(p) {
					v.NextActions = append(v.NextActions, api.NextAction{OperationID: op, Parameters: map[string]string{"id": id}})
					return
				}
			}
		}
		add("get-destination", d.DestinationID)
		switch v.Classification {
		case "unverified_destination":
			add("verify-destination", d.DestinationID)
		case "transform_error":
			add("preview-delivery-request", d.ID)
		}
		if d.Status == "dead" {
			add("retry-delivery", d.ID)
		}
		return out(v), nil
	})
	reg(s, http.MethodGet, "/events/{id}/context", "get-event-context", "Events", "Get bounded redacted event context", perm(api.RoleViewer, "events:read"), func(ctx context.Context, in *IDIn) (*Out[api.EventContext], error) {
		p := mustPrincipal(ctx)
		ws := p.WorkspaceID
		ev, err := s.store.GetEvent(ctx, ws, in.ID)
		if err != nil {
			return nil, s.mapStoreErr(err, "The event")
		}
		d, err := s.eventDetail(ctx, ev, false)
		if err != nil {
			return nil, err
		}
		v := api.EventContext{EventID: d.ID, Method: d.Method, Body: d.Body, Headers: []api.Header{}, Deliveries: []api.ContextDelivery{}, RouteIDs: []string{}, Omitted: []string{}, VerificationStatus: d.VerificationStatus}
		clip := func(s string, n int) string {
			if len(s) <= n {
				return s
			}
			v.Truncated = true
			for n > 0 && !utf8.RuneStart(s[n]) {
				n--
			}
			return s[:n]
		}
		v.Path = clip(d.Path, 1024)
		v.Query = clip(d.Query, 1024)
		v.Body.Data = clip(v.Body.Data, 4096)
		v.Body.Truncated = v.Body.Truncated || len(v.Body.Data) < len(d.Body.Data)
		v.Truncated = v.Truncated || v.Body.Truncated || len(d.Headers) > 16
		for _, h := range d.Headers[:min(len(d.Headers), 16)] {
			v.Headers = append(v.Headers, api.Header{Name: clip(h.Name, 128), Value: clip(h.Value, 256)})
		}
		if d.Verification != nil {
			v.VerificationReason = clip(d.Verification.Reason, 512)
		}
		if !p.HasScope("deliveries:read") {
			v.Omitted = []string{"deliveries", "matching_route_ids"}
			return out(v), nil
		}
		pg, err := s.store.ListDeliveries(ctx, ws, store.DeliveryFilter{EventID: d.ID}, store.PageParams{Limit: 10})
		if err != nil {
			return nil, s.mapStoreErr(err, "deliveries")
		}
		v.Truncated = v.Truncated || pg.HasMore
		if !p.HasScope("routes:read") {
			v.Omitted = append(v.Omitted, "matching_route_ids")
		}
		for _, dl := range pg.Items {
			a, err := s.store.RecentAttemptEvidence(ctx, ws, dl.ID, 4, false)
			if err != nil {
				return nil, s.mapStoreErr(err, "attempts")
			}
			v.Truncated = v.Truncated || len(a) > 3
			v.Deliveries = append(v.Deliveries, api.ContextDelivery{ID: dl.ID, DestinationID: dl.DestinationID, Status: dl.Status, Attempts: a[:min(len(a), 3)]})
			if dl.RouteID != nil && p.HasScope("routes:read") && !slices.Contains(v.RouteIDs, *dl.RouteID) {
				v.RouteIDs = append(v.RouteIDs, *dl.RouteID)
			}
		}
		return out(v), nil
	})
}
