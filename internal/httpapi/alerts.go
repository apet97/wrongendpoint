package httpapi

import (
	"context"
	"github.com/apet97/wrongendpoint/pkg/api"
	"net/http"
	"strings"
)

func (s *Server) registerAlerts() {
	const tag = "Alerts"
	permission := perm(api.RoleAdmin, "workspace:admin")
	ws := func(ctx context.Context) string { return mustPrincipal(ctx).WorkspaceID }
	save := func(ctx context.Context, id string, b api.AlertInput) (*Out[api.AlertRule], error) {
		b.Name = strings.TrimSpace(b.Name)
		if b.Name == "" {
			return nil, errInvalid("name", "Enter a rule name.")
		}
		if (b.Kind == "destination_failing") != (b.SubjectDestinationID != nil) || b.Kind == "destination_failing" && b.Threshold < 1 {
			return nil, errInvalid("subject_destination_id", "Only destination_failing requires a monitored destination and a positive failure threshold.")
		}
		if (b.Kind == "monitor_incident") != (b.MonitorID != nil) || b.Kind == "monitor_incident" && b.Threshold != 0 {
			return nil, errInvalid("monitor_id", "Incident alerts require a monitor and a threshold of zero.")
		}
		v, err := s.store.SaveAlert(ctx, ws(ctx), id, b)
		if err != nil {
			return nil, s.featureError(err, "alert rule or destination")
		}
		action := "alert.create"
		if id != "" {
			action = "alert.update"
		}
		if err := s.audit(ctx, action, "alert_rule", v.ID, nil); err != nil {
			return nil, err
		}
		return out(*v), nil
	}
	reg(s, http.MethodGet, "/alert-rules", "list-alert-rules", tag, "List alert rules", permission, func(ctx context.Context, in *PageIn) (*Out[api.Page[api.AlertRule]], error) {
		v, err := s.store.AlertRules(ctx, ws(ctx), in.params())
		if err != nil {
			return nil, s.mapStoreErr(err, "Alert rules")
		}
		return out(v), nil
	})
	reg(s, http.MethodGet, "/alert-history", "list-alert-history", tag, "List alert firings and outcomes", permission, func(ctx context.Context, in *PageIn) (*Out[api.Page[api.AlertFiring]], error) {
		v, err := s.store.AlertHistory(ctx, ws(ctx), in.params())
		if err != nil {
			return nil, s.mapStoreErr(err, "Alert history")
		}
		return out(v), nil
	})
	type input struct{ Body api.AlertInput }
	regAtomic(s, http.MethodPost, "/alert-rules", "create-alert-rule", tag, "Create an alert rule", permission, func(ctx context.Context, in *input) (*Out[api.AlertRule], error) { return save(ctx, "", in.Body) }, status(http.StatusCreated))
	regRead(s, http.MethodGet, "/alert-rules/{id}", "get-alert-rule", tag, "Read an alert rule", permission, func(ctx context.Context, in *IDIn) (*Out[api.AlertRule], error) {
		v, err := s.store.AlertRule(ctx, ws(ctx), in.ID)
		if err != nil {
			return nil, s.mapStoreErr(err, "The alert rule")
		}
		return out(*v), nil
	})
	type update struct {
		EditID
		Body api.AlertInput
	}
	regPatch(s, http.MethodPut, "/alert-rules/{id}", "replace-alert-rule", tag, "Replace an alert rule", permission, func(ctx context.Context, in *update) (*Out[api.AlertRule], error) { return save(ctx, in.ID, in.Body) })
	regDelete(s, http.MethodDelete, "/alert-rules/{id}", "delete-alert-rule", tag, "Delete an alert rule and retain its history", permission, func(ctx context.Context, in *EditID) (*struct{}, error) {
		if err := s.store.DeleteAlert(ctx, ws(ctx), in.ID); err != nil {
			return nil, s.mapStoreErr(err, "The alert rule")
		}
		if err := s.audit(ctx, "alert.delete", "alert_rule", in.ID, nil); err != nil {
			return nil, err
		}
		return nil, nil
	}, status(http.StatusNoContent))
}
