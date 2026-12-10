package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/apet97/wrongendpoint/internal/netutil"
	"github.com/apet97/wrongendpoint/internal/signature"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

var exportLimiter = netutil.NewKeyedLimiter(0.1, 3, 100_000)

type exportEvent struct {
	api.Event
	Headers      []api.Header       `json:"headers"`
	BodyBase64   string             `json:"body_base64"`
	Verification *signature.Outcome `json:"verification,omitempty"`
	SchemaErrors []string           `json:"schema_errors,omitempty"`
}

func (s *Server) registerObservability() {
	const tag = "Observability"

	type overviewIn struct {
		Window string `query:"window" enum:"1h,6h,24h,7d" default:"24h" doc:"Time window to summarize."`
	}
	reg(s, http.MethodGet, "/metrics/overview", "get-metrics-overview", tag, "Get the operational summary of the workspace", perm(api.RoleViewer, "workspace:read"),
		func(ctx context.Context, in *overviewIn) (*Out[api.Overview], error) {
			window, bucket := 24*time.Hour, 30*time.Minute
			switch in.Window {
			case "1h":
				window, bucket = time.Hour, time.Minute
			case "6h":
				window, bucket = 6*time.Hour, 5*time.Minute
			case "7d":
				window, bucket = 7*24*time.Hour, 3*time.Hour
			}
			o, err := s.store.Overview(ctx, mustPrincipal(ctx).WorkspaceID, window, bucket)
			if err != nil {
				return nil, s.mapStoreErr(err, "metrics")
			}
			return out(*o), nil
		}, describe("Ingestion throughput, delivery outcomes, retry and dead-letter counts, delivery latency percentiles, queue depth and age, and the most active endpoints and destinations. Instance-wide Prometheus metrics are served at /metrics."))

	reg(s, http.MethodGet, "/metrics/queue", "get-queue-stats", tag, "Get delivery queue depth and age", perm(api.RoleViewer, "workspace:read"),
		func(ctx context.Context, _ *struct{}) (*Out[api.QueueStats], error) {
			q, err := s.store.WorkspaceQueue(ctx, mustPrincipal(ctx).WorkspaceID)
			if err != nil {
				return nil, s.mapStoreErr(err, "queue")
			}
			return out(*q), nil
		})

	type exportIn struct {
		Type       string    `query:"type" enum:"events,deliveries,audit_log,configuration,portable_credentials" default:"events" doc:"What to export."`
		EndpointID string    `query:"endpoint_id" format:"uuid" doc:"For events: only this endpoint."`
		Since      time.Time `query:"since" doc:"For events: received at or after this time."`
		Until      time.Time `query:"until" doc:"For events: received before this time."`
	}
	reg(s, http.MethodGet, "/export", "export-data", "Workspace", "Export workspace data as NDJSON", perm(api.RoleAdmin, "workspace:admin"),
		func(ctx context.Context, in *exportIn) (*huma.StreamResponse, error) {
			p := mustPrincipal(ctx)
			if p.IsDemo {
				return nil, errForbidden("Export is disabled for demo workspaces.")
			}
			if in.Type == "events" && (!p.HasScope("events:read") || !canReveal(p)) {
				return nil, errForbidden("Exporting original events requires read and reveal access.")
			}
			required := map[string][]string{
				"deliveries":    {"deliveries:read"},
				"configuration": {"endpoints:read", "destinations:read", "routes:read", "mocks:read", "tests:read"},
			}
			for _, scope := range required[in.Type] {
				if !p.HasScope(scope) {
					return nil, errForbidden("This export requires " + scope + ".")
				}
			}
			if !exportLimiter.Allow(p.WorkspaceID) {
				return nil, newError(http.StatusTooManyRequests, "", "An export was started recently. Wait before starting another one.")
			}
			ws := p.WorkspaceID
			if err := s.audit(ctx, "workspace.export", "workspace", ws, map[string]any{"type": in.Type}); err != nil {
				return nil, err
			}
			return &huma.StreamResponse{Body: func(hc huma.Context) {
				hc.SetHeader("Content-Type", "application/x-ndjson")
				hc.SetHeader("Content-Disposition", `attachment; filename="wrongendpoint-`+in.Type+`-`+time.Now().UTC().Format("20060102-150405")+`.ndjson"`)
				hc.SetHeader("X-Content-Type-Options", "nosniff")
				_, w := humago.Unwrap(hc)
				rc := http.NewResponseController(w)
				enc := json.NewEncoder(hc.BodyWriter())
				enc.SetEscapeHTML(false)
				c := hc.Context()
				clientGone := false
				count := 0
				emit := func(v any) bool {
					_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
					if enc.Encode(v) != nil || c.Err() != nil {
						clientGone = true
						return false
					}
					return true
				}
				data := func(v any) bool {
					if !emit(v) {
						return false
					}
					count++
					return true
				}
				var exportErr error
				switch in.Type {
				case "events":
					f := store.EventFilter{EndpointID: in.EndpointID}
					if !in.Since.IsZero() {
						f.Since = &in.Since
					}
					if !in.Until.IsZero() {
						f.Until = &in.Until
					}
					f.After = "00000000-0000-7000-8000-000000000000"
					exportErr = func() error {
						for {
							pg, err := s.store.ListEvents(c, ws, f, store.PageParams{Limit: 100})
							if err != nil {
								return err
							}
							if len(pg.Items) == 0 {
								return nil
							}
							idList := make([]string, len(pg.Items))
							for i, e := range pg.Items {
								idList[i] = e.ID
							}
							full, err := s.store.GetEvents(c, ws, idList)
							if err != nil {
								return err
							}
							if len(full) != len(idList) {
								return errors.New("an event disappeared while exporting the page")
							}
							for i := range full {
								e := &full[i]
								if !data(exportEvent{Event: e.Event, Headers: e.Headers, BodyBase64: base64.StdEncoding.EncodeToString(e.Body),
									Verification: e.Verification, SchemaErrors: e.SchemaErrors}) {
									return nil
								}
							}
							if !pg.HasMore {
								return nil
							}
							f.After = pg.Items[len(pg.Items)-1].ID
						}
					}()
				case "deliveries":
					exportErr = exportPages(data, func(p store.PageParams) (api.Page[api.Delivery], error) {
						return s.store.ListDeliveries(c, ws, store.DeliveryFilter{}, p)
					})
				case "audit_log":
					exportErr = exportPages(data, func(p store.PageParams) (api.Page[api.AuditEntry], error) {
						return s.store.ListAudit(c, ws, "", p)
					})
				case "configuration":
					exportErr = s.exportConfiguration(c, ws, data)
				case "portable_credentials":
					exportErr = s.exportPortableCredentials(c, ws, data)
				}
				if clientGone {
					return
				}
				if exportErr != nil {
					s.log.Error("export failed", "type", in.Type, "error", exportErr)
					emit(map[string]any{"kind": "error", "code": "export_failed", "detail": "the export stopped early; the lines above are incomplete"})
					emit(map[string]any{"kind": "end", "complete": false, "count": count})
					return
				}
				emit(map[string]any{"kind": "end", "complete": true, "count": count})
			}}, nil
		}, describe("Streams one JSON object per line. `events` includes original headers and body bytes in chronological order. `configuration` is the legacy configuration export and may contain unreviewed literals. `portable_credentials` exports reviewed configuration and credential references that require material in the receiving workspace. The last line is {\"kind\": \"end\", \"complete\": true, \"count\": N}. A file without a complete end line is incomplete. The export is audited."))
}

func exportPages[T any](emit func(any) bool, list func(store.PageParams) (api.Page[T], error)) error {
	p := store.PageParams{Limit: 200}
	for {
		pg, err := list(p)
		if err != nil {
			return err
		}
		for i := range pg.Items {
			if !emit(pg.Items[i]) {
				return nil
			}
		}
		if !pg.HasMore {
			return nil
		}
		p.Cursor = pg.NextCursor
	}
}

func (s *Server) exportConfiguration(ctx context.Context, ws string, emit func(any) bool) error {
	line := func(kind string, v any) bool { return emit(map[string]any{"kind": kind, "data": v}) }
	var firstErr error
	ok := true
	each := func(list func(p store.PageParams) (next string, more bool, err error)) {
		if firstErr != nil || !ok {
			return
		}
		cursor := ""
		for {
			next, more, err := list(store.PageParams{Limit: 200, Cursor: cursor})
			if err != nil {
				firstErr = err
				return
			}
			if !more || next == "" {
				return
			}
			cursor = next
		}
	}
	each(func(p store.PageParams) (string, bool, error) {
		pg, err := s.store.ListEndpoints(ctx, ws, store.EndpointFilter{IncludeArchived: true}, p)
		for i := 0; ok && err == nil && i < len(pg.Items); i++ {
			ok = line("endpoint", s.finishEndpoint(&pg.Items[i]))
		}
		return pg.NextCursor, ok && pg.HasMore, err
	})
	each(func(p store.PageParams) (string, bool, error) {
		pg, err := s.store.ListDestinations(ctx, ws, store.DestinationFilter{IncludeArchived: true}, s.requireVerified(), p)
		for i := 0; ok && err == nil && i < len(pg.Items); i++ {
			d := pg.Items[i]
			d.VerificationCode = ""
			ok = line("destination", d)
		}
		return pg.NextCursor, ok && pg.HasMore, err
	})
	each(func(p store.PageParams) (string, bool, error) {
		pg, err := s.store.ListRoutes(ctx, ws, "", p)
		for i := 0; ok && err == nil && i < len(pg.Items); i++ {
			ok = line("route", pg.Items[i])
		}
		return pg.NextCursor, ok && pg.HasMore, err
	})
	each(func(p store.PageParams) (string, bool, error) {
		pg, err := s.store.ListMocks(ctx, ws, "", p)
		for i := 0; ok && err == nil && i < len(pg.Items); i++ {
			if ok = line("mock", s.finishMock(&pg.Items[i])); !ok {
				break
			}
			rules, rerr := s.store.ListMockRules(ctx, ws, pg.Items[i].ID)
			if rerr != nil {
				return "", false, rerr
			}
			for j := 0; ok && j < len(rules); j++ {
				ok = line("mock_rule", rules[j])
			}
		}
		return pg.NextCursor, ok && pg.HasMore, err
	})
	each(func(p store.PageParams) (string, bool, error) {
		pg, err := s.store.ListTestCases(ctx, ws, "", p)
		for i := 0; ok && err == nil && i < len(pg.Items); i++ {
			s.displayTestCase(ctx, ws, &pg.Items[i])
			ok = line("test_case", pg.Items[i])
		}
		return pg.NextCursor, ok && pg.HasMore, err
	})
	// Export declarations, omitting generation, enrollment and session state.
	if firstErr == nil && ok && mustPrincipal(ctx).HasScope("tunnels:read") {
		each(func(p store.PageParams) (string, bool, error) {
			tunnels, err := s.store.NamedTunnels(ctx, ws, p)
			if err != nil {
				return "", false, err
			}
			for _, t := range tunnels.Items {
				if !line("named_tunnel", map[string]string{"id": t.ID, "name": t.Name}) {
					return "", false, nil
				}
				for cursor := ""; ; {
					bindings, err := s.store.TunnelBindings(ctx, ws, t.ID, store.PageParams{Cursor: cursor, Limit: 200})
					if err != nil {
						return "", false, err
					}
					for _, b := range bindings.Items {
						if !line("tunnel_binding", struct {
							TunnelID string `json:"tunnel_id"`
							api.TunnelBinding
						}{t.ID, b}) {
							return "", false, nil
						}
					}
					if !bindings.HasMore {
						break
					}
					cursor = bindings.NextCursor
				}
			}
			return tunnels.NextCursor, tunnels.HasMore, nil
		})
	}

	return firstErr
}

func (s *Server) exportPortableCredentials(ctx context.Context, ws string, emit func(any) bool) error {
	environments, err := s.store.ListEnvironments(ctx, ws)
	if err != nil {
		return err
	}
	credentials, err := s.store.ListEnvironmentSecrets(ctx, ws)
	if err != nil {
		return err
	}
	profiles, err := s.store.ListAuthProfiles(ctx, ws)
	if err != nil {
		return err
	}
	line := func(kind string, data any) bool { return emit(map[string]any{"kind": kind, "data": data}) }
	for _, env := range environments {
		if !line("environment", env) {
			return nil
		}
	}
	live := make(map[string]int64)
	for _, ref := range credentials {
		if ref.RevokedAt != nil {
			continue
		}
		if !line("credential_reference", ref) {
			return nil
		}
		live[ref.ID] = ref.Revision
	}
	for _, profile := range profiles {
		if profile.RevokedAt != nil || live[profile.SecretID] != profile.SecretRevision {
			continue
		}
		if !line("auth_profile", profile) {
			return nil
		}
	}
	return s.exportReviewedPortable(ctx, ws, emit)
}

func (s *Server) registerAll() {
	s.registerAgentAPI()
	s.registerIdentity()
	s.registerEndpoints()
	s.registerEvents()
	s.registerCapture()
	s.registerRouting()
	s.registerGateway()
	s.registerWorkflows()
	s.registerMappings()
	s.registerDestinationAttestation()
	s.registerProfiles()
	s.registerConnectors()
	s.registerPublishing()
	s.registerTunnels()
	s.registerHTTPClient()
	s.registerClientInterchange()
	s.registerPortableReviews()
	s.registerConfiguration()
	s.registerConfigurationGit()
	s.registerDeliveries()
	s.registerMocks()
	s.registerProxy()
	s.registerContracts()
	s.registerPerformance()
	s.registerTests()
	s.registerObservability()
	s.registerCorrelation()
}

func (s *Server) registerCorrelation() {
	type correlationIn struct {
		IDIn
		Kind string `query:"kind" enum:"capture,workflow" default:"capture"`
	}
	reg(s, http.MethodGet, "/correlation/{id}", "get-operation-correlation", "Observability", "Trace related workspace operations",
		perm(api.RoleViewer, "workspace:read"), func(ctx context.Context, in *correlationIn) (*Out[store.CorrelationResult], error) {
			p := mustPrincipal(ctx)
			grants := store.CorrelationGrants{Captures: p.HasScope("events:read"), Workflows: p.HasScope("workflows:read"),
				Deliveries: p.HasScope("deliveries:read"), Publications: p.HasScope("publishing:read"),
				Incidents: p.HasScope("workspace:read")}
			if p.Allows(perm(api.RoleMember, "connectors:read")) {
				for _, driver := range s.connectorDrivers {
					if connectorAllowed(p, driver) {
						grants.ConnectorActions = append(grants.ConnectorActions, driver.ID)
					}
				}
			}
			if (in.Kind == "capture" && !grants.Captures) || (in.Kind == "workflow" && !grants.Workflows) {
				return nil, errForbidden("The correlation root requires read access.")
			}
			r, err := s.store.Correlation(ctx, p.WorkspaceID, in.Kind, in.ID, grants)
			if err != nil {
				return nil, s.mapStoreErr(err, "correlation root")
			}
			return out(r), nil
		}, describe("Returns identifiers and parent edges for related resources within the current workspace and token scopes."))
}
