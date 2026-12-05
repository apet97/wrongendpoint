package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/apet97/wrongendpoint/internal/netutil"
	"github.com/apet97/wrongendpoint/internal/signature"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

var exportLimiter = netutil.NewKeyedLimiter(0.1, 3, 100_000) // per workspace

// exportEvent is one line of an events export.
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
		Type       string    `query:"type" enum:"events,deliveries,audit_log,configuration" default:"events" doc:"What to export."`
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
			if !exportLimiter.Allow(p.WorkspaceID) {
				return nil, newError(http.StatusTooManyRequests, "", "An export was started recently. Wait before starting another one.")
			}
			ws := p.WorkspaceID
			s.audit(ctx, "workspace.export", "workspace", ws, map[string]any{"type": in.Type})
			return &huma.StreamResponse{Body: func(hc huma.Context) {
				hc.SetHeader("Content-Type", "application/x-ndjson")
				hc.SetHeader("Content-Disposition", `attachment; filename="wrongendpoint-`+in.Type+`-`+time.Now().UTC().Format("20060102-150405")+`.ndjson"`)
				hc.SetHeader("X-Content-Type-Options", "nosniff")
				_, w := humago.Unwrap(hc)
				rc := http.NewResponseController(w)
				enc := json.NewEncoder(hc.BodyWriter())
				enc.SetEscapeHTML(false)
				c := hc.Context()
				emit := func(v any) bool {
					_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
					return enc.Encode(v) == nil && c.Err() == nil
				}
				// Every loop pages by identifier inside the caller's workspace, so memory use
				// is bounded by one page regardless of the amount of data.
				switch in.Type {
				case "events":
					f := store.EventFilter{EndpointID: in.EndpointID}
					if !in.Since.IsZero() {
						f.Since = &in.Since
					}
					if !in.Until.IsZero() {
						f.Until = &in.Until
					}
					// Oldest first, paging forward by identifier.
					f.After = "00000000-0000-7000-8000-000000000000"
					for {
						pg, err := s.store.ListEvents(c, ws, f, store.PageParams{Limit: 100})
						if err != nil || len(pg.Items) == 0 {
							return
						}
						idList := make([]string, len(pg.Items))
						for i, e := range pg.Items {
							idList[i] = e.ID
						}
						full, err := s.store.GetEvents(c, ws, idList)
						if err != nil {
							return
						}
						for i := range full {
							e := &full[i]
							if !emit(exportEvent{Event: e.Event, Headers: e.Headers, BodyBase64: base64.StdEncoding.EncodeToString(e.Body),
								Verification: e.Verification, SchemaErrors: e.SchemaErrors}) {
								return
							}
						}
						if !pg.HasMore {
							return
						}
						f.After = pg.Items[len(pg.Items)-1].ID
					}
				case "deliveries":
					cursor := ""
					for {
						pg, err := s.store.ListDeliveries(c, ws, store.DeliveryFilter{}, store.PageParams{Cursor: cursor, Limit: 200})
						if err != nil {
							return
						}
						for i := range pg.Items {
							if !emit(pg.Items[i]) {
								return
							}
						}
						if !pg.HasMore {
							return
						}
						cursor = pg.NextCursor
					}
				case "audit_log":
					cursor := ""
					for {
						pg, err := s.store.ListAudit(c, ws, "", store.PageParams{Cursor: cursor, Limit: 200})
						if err != nil {
							return
						}
						for i := range pg.Items {
							if !emit(pg.Items[i]) {
								return
							}
						}
						if !pg.HasMore {
							return
						}
						cursor = pg.NextCursor
					}
				case "configuration":
					s.exportConfiguration(c, ws, emit)
				}
			}}, nil
		}, describe("Streams one JSON object per line. `events` is ordered oldest first and includes headers and the original body bytes (base64), unredacted. `configuration` exports endpoints, destinations, routes, mocks and test cases without any secret. The export is written to the audit log."))
}

// exportConfiguration writes the workspace configuration. Secrets and credentials are not
// part of any API type, so they cannot leak here. Every list is read page by page: the
// export contains every resource, not the first page.
func (s *Server) exportConfiguration(ctx context.Context, ws string, emit func(any) bool) {
	line := func(kind string, v any) bool { return emit(map[string]any{"kind": kind, "data": v}) }
	// each calls list for every page and fn for every item. It stops when fn returns false
	// or a list fails. A failed list ends the export early; the client sees a short file.
	each := func(list func(p store.PageParams) (next string, more bool, err error)) {
		cursor := ""
		for {
			next, more, err := list(store.PageParams{Limit: 200, Cursor: cursor})
			if err != nil {
				s.log.Error("configuration export", "error", err)
				return
			}
			if !more || next == "" {
				return
			}
			cursor = next
		}
	}
	ok := true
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
			ok = line("test_case", pg.Items[i])
		}
		return pg.NextCursor, ok && pg.HasMore, err
	})
}

// registerAll registers every API operation.
func (s *Server) registerAll() {
	s.registerIdentity()
	s.registerEndpoints()
	s.registerEvents()
	s.registerRouting()
	s.registerDeliveries()
	s.registerMocks()
	s.registerTests()
	s.registerObservability()
}
