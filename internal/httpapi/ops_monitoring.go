package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

const heartbeatPath = "/heartbeat/"
const statusPagePath = "/status/"
const heartbeatPrefix = "we_heartbeat_"
const statusPagePrefix = "we_status_"

func (s *Server) registerMonitoring() {
	read, manage := perm(api.RoleViewer, "workspace:read"), perm(api.RoleAdmin, "workspace:admin")
	const monitors = "Monitoring"
	ws := func(ctx context.Context) string { return mustPrincipal(ctx).WorkspaceID }
	reg(s, http.MethodGet, "/monitors", "list-monitors", monitors, "List synthetic checks and heartbeats", read,
		func(ctx context.Context, in *PageIn) (*Out[api.Page[api.Monitor]], error) {
			v, err := s.store.Monitors(ctx, ws(ctx), in.params())
			if err != nil {
				return nil, s.mapStoreErr(err, "Monitors")
			}
			return out(v), nil
		})
	type createMonitor struct{ Body api.MonitorInput }
	regAtomic(s, http.MethodPost, "/monitors", "create-monitor", monitors, "Create a heartbeat or schedule a pinned synthetic check", manage,
		func(ctx context.Context, in *createMonitor) (*Out[api.MonitorCreated], error) {
			b := in.Body
			b.Name = strings.TrimSpace(b.Name)
			if b.Name == "" {
				return nil, errInvalid("name", "Enter a name.")
			}
			var token, hash, url string
			p := mustPrincipal(ctx)
			if b.Kind == "synthetic" {
				if err := workflowGrant(p, "workflows:read", "workflows:run", "destinations:write"); err != nil {
					return nil, err
				}
				if b.Schedule == nil || b.HeartbeatSeconds != 0 || b.Schedule.FirstAt.Year() < 2000 || b.Schedule.FirstAt.Year() > 2100 {
					return nil, errInvalid("schedule", "Supply a pinned revision and first occurrence between 2000 and 2100.")
				}
				b.Schedule.Name = b.Name
			} else {
				if b.Schedule != nil || b.HeartbeatSeconds < 10 || b.TLSWarningDays != 0 {
					return nil, errInvalid("heartbeat_seconds", "Supply a heartbeat interval of at least ten seconds.")
				}
				token = heartbeatPrefix + ids.Token(32)
				hash, url = digest([]byte(token)), s.monitorCapabilityURL(heartbeatPath, token)
			}
			v, err := s.store.CreateMonitor(ctx, p.WorkspaceID, b, workflowActor(p), hash, func(target string) error {
				u, err := s.outbound.Policy().CheckURL(target)
				if err != nil || s.cfg.DataCredentials().ProtectedTarget(u) {
					return errInvalid("schedule", "A workflow destination is blocked by the current egress policy.")
				}
				return nil
			})
			if errors.Is(err, store.ErrMonitorInput) {
				return nil, errInvalid("schedule", err.Error())
			}
			if err != nil {
				return nil, s.featureError(err, "monitor")
			}
			if err := s.audit(ctx, "monitor.create", "monitor", v.ID, map[string]any{"kind": v.Kind, "schedule_id": v.ScheduleID}); err != nil {
				return nil, err
			}
			return out(api.MonitorCreated{Monitor: *v, HeartbeatURL: url}), nil
		}, status(http.StatusCreated))

	type monitorState struct {
		IDIn
		Body struct {
			Enabled bool `json:"enabled"`
		}
	}
	regAtomic(s, http.MethodPatch, "/monitors/{id}", "set-monitor-state", monitors, "Pause or resume a monitor", manage,
		func(ctx context.Context, in *monitorState) (*Out[api.Monitor], error) {
			p := mustPrincipal(ctx)
			// A synthetic schedule acquires authority from the author of an
			// enable decision, so only actors with workflow grants can enable it.
			synthetic, err := s.store.IsSyntheticMonitor(ctx, ws(ctx), in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "Monitor")
			}
			if in.Body.Enabled && synthetic {
				if err := workflowGrant(p, "workflows:run", "destinations:write"); err != nil {
					return nil, err
				}
			}
			v, err := s.store.SetMonitorEnabled(ctx, ws(ctx), in.ID, in.Body.Enabled, workflowActor(p))
			if err != nil {
				return nil, s.mapStoreErr(err, "Monitor")
			}
			if err := s.audit(ctx, "monitor.state", "monitor", v.ID, map[string]any{"enabled": v.Enabled}); err != nil {
				return nil, err
			}
			return out(*v), nil
		})

	regAtomic(s, http.MethodDelete, "/monitors/{id}", "retire-monitor", monitors, "Retire a monitor and preserve its history", manage,
		func(ctx context.Context, in *IDIn) (*struct{}, error) {
			if err := s.store.RetireMonitor(ctx, ws(ctx), in.ID); err != nil {
				return nil, s.mapStoreErr(err, "Monitor")
			}
			return nil, s.audit(ctx, "monitor.retire", "monitor", in.ID, nil)
		}, status(http.StatusNoContent))

	type capability struct {
		URL string `json:"url"`
	}
	regAtomic(s, http.MethodPost, "/monitors/{id}/rotate-heartbeat", "rotate-heartbeat", monitors, "Rotate the heartbeat URL and revoke its previous capability", manage,
		func(ctx context.Context, in *IDIn) (*Out[capability], error) {
			token := heartbeatPrefix + ids.Token(32)
			if err := s.store.RotateHeartbeat(ctx, ws(ctx), in.ID, digest([]byte(token))); err != nil {
				return nil, s.mapStoreErr(err, "Heartbeat")
			}
			if err := s.audit(ctx, "monitor.rotate_heartbeat", "monitor", in.ID, nil); err != nil {
				return nil, err
			}
			return out(capability{s.monitorCapabilityURL(heartbeatPath, token)}), nil
		})

	type observationList struct {
		IDIn
		PageIn
	}
	reg(s, http.MethodGet, "/monitors/{id}/observations", "list-monitor-observations", monitors, "List check and heartbeat observations", read,
		func(ctx context.Context, in *observationList) (*Out[api.Page[api.MonitorObservation]], error) {
			v, err := s.store.Observations(ctx, ws(ctx), in.ID, in.params())
			if err != nil {
				return nil, s.mapStoreErr(err, "Monitor")
			}
			return out(v), nil
		})

	type maintenanceInput struct {
		IDIn
		Body api.MaintenanceInput
	}
	regAtomic(s, http.MethodPost, "/monitors/{id}/maintenance", "create-maintenance-window", monitors, "Schedule up to 30 days of maintenance", manage,
		func(ctx context.Context, in *maintenanceInput) (*Out[api.Maintenance], error) {
			d := in.Body.EndsAt.Sub(in.Body.StartsAt)
			if d <= 0 || d > 30*24*time.Hour || !in.Body.EndsAt.After(time.Now()) {
				return nil, errInvalid("ends_at", "Choose a future end within 30 days of the start.")
			}
			// A start in the past would reclassify observations that have not
			// yet been projected. Use the current time for immediate maintenance.
			if in.Body.StartsAt.Before(time.Now()) {
				in.Body.StartsAt = time.Now()
			}
			v, err := s.store.SaveMaintenance(ctx, ws(ctx), in.ID, in.Body)
			if err != nil {
				return nil, s.featureError(err, "maintenance window")
			}
			if err := s.audit(ctx, "monitor.maintenance_create", "monitor", in.ID, map[string]any{"window_id": v.ID}); err != nil {
				return nil, err
			}
			return out(*v), nil
		}, status(http.StatusCreated))
	reg(s, http.MethodGet, "/monitors/{id}/maintenance", "list-maintenance-windows", monitors, "List active and scheduled maintenance windows", read,
		func(ctx context.Context, in *IDIn) (*Out[[]api.Maintenance], error) {
			v, err := s.store.Maintenance(ctx, ws(ctx), in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "Monitor")
			}
			return out(v), nil
		})
	type maintenanceID struct {
		IDIn
		WindowID string `path:"window_id" format:"uuid"`
	}
	regAtomic(s, http.MethodPost, "/monitors/{id}/maintenance/{window_id}/end", "end-maintenance-window", monitors, "End active maintenance or remove a future window", manage,
		func(ctx context.Context, in *maintenanceID) (*struct{}, error) {
			if err := s.store.EndMaintenance(ctx, ws(ctx), in.ID, in.WindowID); err != nil {
				return nil, s.mapStoreErr(err, "Maintenance window")
			}
			return nil, s.audit(ctx, "monitor.maintenance_end", "monitor", in.ID, map[string]any{"window_id": in.WindowID})
		}, status(http.StatusNoContent))

	type publishStatus struct {
		IDIn
		Body struct {
			Name string `json:"public_name" minLength:"1" maxLength:"100"`
		}
	}
	regAtomic(s, http.MethodPost, "/monitors/{id}/status-page", "publish-status-page", monitors, "Publish approved availability and rotate the status page URL", manage,
		func(ctx context.Context, in *publishStatus) (*Out[capability], error) {
			name := strings.TrimSpace(in.Body.Name)
			if name == "" || s.cfg.DataCredentials().ContainsOutputCredential(name) {
				return nil, errInvalid("public_name", "Use a public service name without credentials.")
			}
			token := statusPagePrefix + ids.Token(32)
			if err := s.store.PublishStatus(ctx, ws(ctx), in.ID, name, digest([]byte(token))); err != nil {
				return nil, s.mapStoreErr(err, "Monitor")
			}
			if err := s.audit(ctx, "monitor.status_publish", "monitor", in.ID, nil); err != nil {
				return nil, err
			}
			return out(capability{s.monitorCapabilityURL(statusPagePath, token)}), nil
		})
	regAtomic(s, http.MethodPost, "/monitors/{id}/status-page/unpublish", "unpublish-status-page", monitors, "Revoke the public status page", manage,
		func(ctx context.Context, in *IDIn) (*struct{}, error) {
			if err := s.store.UnpublishStatus(ctx, ws(ctx), in.ID); err != nil {
				return nil, s.mapStoreErr(err, "Status page")
			}
			return nil, s.audit(ctx, "monitor.status_unpublish", "monitor", in.ID, nil)
		}, status(http.StatusNoContent))

	const incidents = "Incidents"
	type incidentList struct {
		PageIn
		MonitorID string `query:"monitor_id" format:"uuid"`
	}
	reg(s, http.MethodGet, "/incidents", "list-incidents", incidents, "List grouped monitor failures", read,
		func(ctx context.Context, in *incidentList) (*Out[api.Page[api.Incident]], error) {
			v, err := s.store.Incidents(ctx, ws(ctx), in.MonitorID, in.params())
			if err != nil {
				return nil, s.mapStoreErr(err, "Incidents")
			}
			return out(v), nil
		})
	reg(s, http.MethodGet, "/incidents/{id}/timeline", "list-incident-timeline", incidents, "List the incident's observations and state changes", read,
		func(ctx context.Context, in *observationList) (*Out[api.Page[api.IncidentEntry]], error) {
			v, err := s.store.IncidentTimeline(ctx, ws(ctx), in.ID, in.params())
			if err != nil {
				return nil, s.mapStoreErr(err, "Incident")
			}
			return out(v), nil
		})
	type incidentState struct {
		IDIn
		Body struct {
			Resolved bool `json:"resolved"`
		}
	}
	regAtomic(s, http.MethodPatch, "/incidents/{id}", "set-incident-state", incidents, "Resolve or reopen an incident", manage,
		func(ctx context.Context, in *incidentState) (*Out[api.Incident], error) {
			v, err := s.store.SetIncidentResolved(ctx, ws(ctx), in.ID, mustPrincipal(ctx).ActorID(), in.Body.Resolved)
			if err != nil {
				return nil, s.mapStoreErr(err, "Incident")
			}
			if err := s.audit(ctx, "incident.state", "incident", in.ID, map[string]any{"resolved": in.Body.Resolved}); err != nil {
				return nil, err
			}
			return out(*v), nil
		})
}

func (s *Server) monitorCapabilityURL(prefix, token string) string {
	return strings.TrimRight(s.cfg.IngestBaseURL.String(), "/") + prefix + token
}

func validMonitorCapability(token, prefix string) bool {
	payload, ok := strings.CutPrefix(token, prefix)
	return ok && len(payload) == 52 && ids.ContainsControlCredential(token)
}

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.ContentLength != 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	token := r.PathValue("capability")
	if !validMonitorCapability(token, heartbeatPrefix) {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	err := s.store.ReceiveHeartbeat(ctx, digest([]byte(token)))
	switch {
	case errors.Is(err, store.ErrNotFound):
		http.NotFound(w, r)
	case err != nil:
		w.WriteHeader(http.StatusServiceUnavailable)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

var statusPage = template.Must(template.New("status-page").Parse(`<!doctype html>
<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Name}} status</title><main><h1>{{.Name}}</h1><p>Current status: <strong>{{.State}}</strong></p>
<h2>Availability over the last 30 days</h2>{{if .History}}
<table><caption>Observations by UTC day</caption><thead><tr><th scope="col">Day</th><th scope="col">Up</th>
<th scope="col">Down</th><th scope="col">During maintenance</th></tr></thead><tbody>
{{range .History}}<tr><th scope="row">{{.Day}}</th><td>{{.Up}}</td><td>{{.Down}}</td><td>{{.Maintenance}}</td></tr>{{end}}
</tbody></table>{{else}}<p>No observations yet.</p>{{end}}</main></html>`))

func (s *Server) handleStatusPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token := r.PathValue("capability")
	if !validMonitorCapability(token, statusPagePrefix) {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	view, err := s.store.StatusProjection(ctx, digest([]byte(token)))
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	w.Header().Set("Vary", "Accept")
	if r.Header.Get("Accept") == "application/json" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(view)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = statusPage.Execute(w, view)
}
