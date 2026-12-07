package httpapi

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/live"
	"github.com/apet97/wrongendpoint/internal/netutil"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

const (
	replayConfirmThreshold = 25
	replayMaxDeliveries    = 5000
	replayPreviewItems     = 200
	replayRenderedItems    = 10
)

var replayLimiter = netutil.NewKeyedLimiter(0.5, 20, 100_000)

type replayPlan struct {
	kind       string
	target     string
	destID     string
	eventCount int
	deliveries []store.NewDelivery
	items      []api.ReplayPlanItem
	truncated  bool
}

func toOverride(m *api.ReplayModifications) (*store.RequestOverride, []byte, error) {
	if m == nil {
		return nil, nil, nil
	}
	ov := &store.RequestOverride{Method: m.Method, RemoveHeaders: m.RemoveHeaders}
	for _, h := range m.SetHeaders {
		canon := http.CanonicalHeaderKey(h.Name)
		if !rules.ValidHeaderName(h.Name) || !rules.ValidHeaderValue(h.Value) || outbound.IsHopHeader(canon) {
			return nil, nil, errInvalid("modifications.set_headers", "The header "+h.Name+" cannot be set.")
		}
		ov.SetHeaders = append(ov.SetHeaders, api.Header{Name: canon, Value: h.Value})
	}
	for _, name := range m.RemoveHeaders {
		if !rules.ValidHeaderName(name) {
			return nil, nil, errInvalid("modifications.remove_headers", "The header name "+name+" is not valid.")
		}
	}
	var body []byte
	if m.Body != nil {
		b, err := decodeBody(*m.Body, m.BodyEncoding)
		if err != nil {
			return nil, nil, errInvalid("modifications.body", "The body is not valid base64.")
		}
		if len(b) > rules.MaxTransformedBody {
			return nil, nil, errInvalid("modifications.body", "The replacement body is too large.")
		}
		ov.HasBody, body = true, b
		if body == nil {
			body = []byte{}
		}
	}
	if ov.Method == "" && len(ov.SetHeaders) == 0 && len(ov.RemoveHeaders) == 0 && !ov.HasBody {
		return nil, nil, nil
	}
	return ov, body, nil
}

func (s *Server) planReplay(ctx context.Context, ws string, in api.ReplayInput) (*replayPlan, error) {
	if (len(in.EventIDs) == 0) == (len(in.DeliveryIDs) == 0) {
		return nil, errInvalid("", "Provide either event_ids or delivery_ids.")
	}
	target := in.Target
	switch {
	case len(in.DeliveryIDs) > 0:
		target = "original"
	case target == "" && in.DestinationID != "":
		target = "destination"
	case target == "":
		target = "routes"
	}
	p := mustPrincipal(ctx)
	if !p.HasScope("events:read") || !p.HasScope("destinations:read") ||
		(target == "original" && !p.HasScope("deliveries:read")) ||
		(target == "routes" && !p.HasScope("routes:read")) {
		return nil, errForbidden("Replay requires read access to each source and target.")
	}
	sources := len(in.EventIDs) + len(in.DeliveryIDs)
	ov, bodyOv, err := toOverride(in.Modifications)
	if err != nil {
		return nil, err
	}
	if ov != nil && sources != 1 {
		return nil, errInvalid("modifications", "Modifications can only be applied when replaying a single event or delivery.")
	}
	seen := map[string]bool{}
	for _, id := range append(append([]string{}, in.EventIDs...), in.DeliveryIDs...) {
		if !ids.Valid(id) || seen[id] {
			return nil, errInvalid("", "Identifiers must be valid and distinct.")
		}
		seen[id] = true
	}
	plan := &replayPlan{target: target, items: []api.ReplayPlanItem{}}
	now := time.Now()
	addItem := func(it api.ReplayPlanItem) {
		if len(plan.items) < replayPreviewItems {
			plan.items = append(plan.items, it)
		} else {
			plan.truncated = true
		}
	}
	usable := func(d *api.Destination) string {
		switch {
		case d == nil:
			return "the destination no longer exists"
		case d.ArchivedAt != nil:
			return "the destination is archived"
		case !d.Verified:
			return "the destination is not verified"
		}
		return ""
	}
	schedule := func(ev *store.EventRow, d *api.Destination, routeID *string, t *rules.Transform, o *store.RequestOverride, body []byte, source *string) {
		nd := store.NewDelivery{ID: ids.New(), EventID: ev.ID, DestinationID: d.ID, RouteID: routeID, SourceDeliveryID: source, Trigger: "replay",
			MaxAttempts: max(1, d.RetryPolicy.MaxAttempts), DeadlineAt: now.Add(time.Duration(d.RetryPolicy.MaxAgeSeconds) * time.Second),
			Transform: t, Override: o, BodyOverride: body}
		plan.deliveries = append(plan.deliveries, nd)
		it := api.ReplayPlanItem{EventID: ev.ID, DestinationID: d.ID, DestinationName: d.Name}
		if routeID != nil {
			it.RouteID = *routeID
		}
		if len(plan.items) < replayRenderedItems {
			if req, err := s.renderPreview(ctx, ws, ev, t, o, body, d); err == nil {
				it.Request = req
			} else {
				it.Skipped = ""
			}
		}
		addItem(it)
	}

	if len(in.EventIDs) > 0 {
		plan.kind = "events"
		events, err := s.store.GetEvents(ctx, ws, in.EventIDs)
		if err != nil {
			return nil, s.mapStoreErr(err, "events")
		}
		if len(events) != len(in.EventIDs) {
			return nil, errNotFound("One of the events")
		}
		plan.eventCount = len(events)
		switch plan.target {
		case "destination":
			if !ids.Valid(in.DestinationID) {
				return nil, errInvalid("destination_id", "destination_id is required for target destination.")
			}
			d, err := s.store.GetDestination(ctx, ws, in.DestinationID, s.requireVerified())
			if err != nil {
				return nil, s.mapStoreErr(err, "The destination")
			}
			if reason := usable(d); reason != "" {
				return nil, errConflict("destination_unusable", "The replay cannot be sent: "+reason+".")
			}
			plan.destID = d.ID
			for i := range events {
				if err := s.projectEvent(ctx, &events[i]); err != nil {
					return nil, err
				}
				schedule(&events[i], d, nil, nil, ov, bodyOv, nil)
			}
		case "routes":
			type endpointRoutes struct {
				routes []store.IngestRoute
				filter []*rules.CompiledFilter
			}
			cache := map[string]*endpointRoutes{}
			destCache := map[string]*api.Destination{}
			for i := range events {
				ev := &events[i]
				if ev.EndpointID == nil {
					addItem(api.ReplayPlanItem{EventID: ev.ID, Skipped: "the request was recorded by a mock; choose a destination"})
					continue
				}
				er := cache[*ev.EndpointID]
				if er == nil {
					er = &endpointRoutes{}
					if er.routes, err = s.store.IngestRoutes(ctx, ws, *ev.EndpointID, s.requireVerified()); err != nil {
						return nil, s.mapStoreErr(err, "routes")
					}
					for _, r := range er.routes {
						f, ferr := rules.CompileFilter(r.Filter)
						if ferr != nil {
							f = nil
						}
						er.filter = append(er.filter, f)
					}
					cache[*ev.EndpointID] = er
				}
				verification := ev.VerificationStatus
				if ov != nil {
					verification = ""
				}
				if err := s.projectEvent(ctx, ev); err != nil {
					return nil, err
				}
				input := delivery.ApplyOverride(ev, ov, bodyOv)
				matched := false
				for ri, r := range er.routes {
					if er.filter[ri] == nil || !er.filter[ri].MatchSavedRoute(ctx, input, verification) {
						continue
					}
					for _, rd := range r.Destinations {
						d := destCache[rd.ID]
						if d == nil {
							if d, err = s.store.GetDestination(ctx, ws, rd.ID, s.requireVerified()); err != nil {
								return nil, s.mapStoreErr(err, "The destination")
							}
							destCache[rd.ID] = d
						}
						routeID := r.ID
						if reason := usable(d); reason != "" {
							addItem(api.ReplayPlanItem{EventID: ev.ID, DestinationID: d.ID, DestinationName: d.Name, RouteID: routeID, Skipped: reason})
							continue
						}
						var t *rules.Transform
						if !r.Transform.IsZero() {
							tr := r.Transform
							t = &tr
						}
						schedule(ev, d, &routeID, t, ov, bodyOv, nil)
						matched = true
					}
				}
				if !matched {
					addItem(api.ReplayPlanItem{EventID: ev.ID, Skipped: "no enabled route of the endpoint matches this event"})
				}
			}
		default:
			return nil, errInvalid("target", "target must be routes or destination.")
		}
	} else {
		plan.kind = "deliveries"
		snaps, err := s.store.DeliverySnapshots(ctx, ws, in.DeliveryIDs)
		if err != nil {
			return nil, s.mapStoreErr(err, "deliveries")
		}
		if len(snaps) != len(in.DeliveryIDs) {
			return nil, errNotFound("One of the deliveries")
		}
		eventIDs := map[string]bool{}
		var evIDs, destIDs []string
		for _, sn := range snaps {
			if !eventIDs[sn.EventID] {
				eventIDs[sn.EventID] = true
				evIDs = append(evIDs, sn.EventID)
			}
			destIDs = append(destIDs, sn.DestinationID)
		}
		events, err := s.store.GetEvents(ctx, ws, evIDs)
		if err != nil {
			return nil, s.mapStoreErr(err, "events")
		}
		byID := map[string]*store.EventRow{}
		for i := range events {
			if err := s.projectEvent(ctx, &events[i]); err != nil {
				return nil, err
			}
			byID[events[i].ID] = &events[i]
		}
		dests, err := s.store.DestinationsByID(ctx, ws, destIDs, s.requireVerified())
		if err != nil {
			return nil, s.mapStoreErr(err, "destinations")
		}
		plan.eventCount = len(evIDs)
		for i := range snaps {
			sn := &snaps[i]
			ev, d := byID[sn.EventID], dests[sn.DestinationID]
			if ev == nil {
				continue
			}
			if reason := usable(d); reason != "" {
				it := api.ReplayPlanItem{EventID: sn.EventID, DestinationID: sn.DestinationID, Skipped: reason}
				if d != nil {
					it.DestinationName = d.Name
				}
				addItem(it)
				continue
			}
			o, body := sn.Override, sn.BodyOverride
			if ov != nil {
				o, body = ov, bodyOv
			}
			source := sn.ID
			schedule(ev, d, sn.RouteID, sn.Transform, o, body, &source)
		}
	}
	if len(plan.deliveries) > replayMaxDeliveries {
		return nil, errLimit("The replay would create more than 5000 deliveries. Replay fewer events at a time.")
	}
	return plan, nil
}

// Keep destination-auth masks exactly as recorded. The server appends its own
// delivery identity fields after ingress.
func attemptHeaders(fields []api.Header, credentials config.DataCredentials, filteredRequest bool) ([]api.Header, bool) {
	kept := make([]api.Header, 0, len(fields))
	protected := false
	for _, h := range fields {
		clean, ok := credentials.PublicHeader(h.Name, h.Value)
		// Delivery identity comes from Finalize, and some stored credential
		// carriers contain a display mask instead of a parseable field.
		switch http.CanonicalHeaderKey(h.Name) {
		case "X-Request-Id":
			if filteredRequest {
				clean, ok = credentials.PublicHeader("Value", h.Value)
			}
		case "Authorization", "Proxy-Authorization":
			// A legacy mask cannot distinguish producer auth, a rotated
			// platform credential or auth supplied by a destination.
			if !filteredRequest && strings.HasSuffix(h.Value, deliveryMask) {
				protected = true
			}
		case delivery.HeaderEventID, delivery.HeaderDeliveryID:
			ok = ids.Valid(h.Value)
		case delivery.HeaderAttempt, delivery.HeaderHops:
			n, err := strconv.Atoi(h.Value)
			ok = err == nil && n >= 0 && strconv.Itoa(n) == h.Value
		case "Cookie":
			if h.Value == deliveryMask {
				protected = protected || credentials.HasPlatformCookies()
				ok = true
			}
		}
		if ok && clean == "" {
			clean, ok = credentials.PublicHeader("Value", h.Value)
		}
		if ok && (strings.EqualFold(h.Name, "Location") || strings.EqualFold(h.Name, "Content-Location")) {
			u, err := url.Parse(clean)
			ok = err == nil && !credentials.ProtectedTarget(u)
			if ok {
				clean = maskURL(clean)
			}
		}
		if ok {
			protected = protected || clean != h.Value
			h.Value = clean
			kept = append(kept, h)
			continue
		}
		protected = true
	}
	return kept, protected
}

func attemptView(a *store.AttemptRow, cfg api.Redaction, source store.AttemptSource) api.Attempt {
	out := a.Attempt
	credentials := source.Credentials.WithHeaderCookies(out.RequestHeaders)
	target, err := url.Parse(out.RequestURL)
	unsafeTarget := err != nil || credentials.ProtectedTarget(target)
	if unsafeTarget || source.Protected {
		out.RequestURL = deliveryMask
	} else {
		out.RequestURL = maskURL(out.RequestURL)
	}
	request, unsafeHeaders := attemptHeaders(out.RequestHeaders, credentials, a.FilteredRequest)
	if source.Protected {
		kept := request[:0]
		for _, h := range request {
			if source.AllowsHeader(h) {
				kept = append(kept, h)
			}
		}
		request = kept
		out.RequestBodySize = 0
	}
	out.RequestHeaders = maskHeaders(request, cfg)
	// A receiver could have echoed a protected target, referrer or credential
	// anywhere in its response or transport diagnostic.
	if unsafeTarget || unsafeHeaders || a.ProtectedRequest || source.Protected {
		out.ResponseHeaders = []api.Header{}
		out.ResponseTruncated = false
		if out.ErrorMessage != "" {
			out.ErrorMessage = deliveryMask
		}
		return out
	}
	if credentials.ContainsOutputCredential(out.ErrorMessage) {
		out.ErrorMessage = deliveryMask
	}
	for _, h := range out.ResponseHeaders {
		if credentials.ContainsOutputCredential(h.Name) || credentials.ContainsOutputCredential(h.Value) {
			out.ResponseHeaders = []api.Header{}
			return out
		}
	}
	response, _ := attemptHeaders(out.ResponseHeaders, credentials, a.FilteredRequest)
	out.ResponseHeaders = maskHeaders(response, api.Redaction{})
	if a.ResponseStatus != nil && !credentials.ContainsOutputCredential(string(a.ResponseBodyRaw)) {
		b := displayBody(a.ResponseBodyRaw, false)
		b.Truncated = a.ResponseTruncated
		out.ResponseBody = &b
	}
	return out
}

func (s *Server) registerDeliveries() {
	const tag = "Deliveries"
	read, write := perm(api.RoleViewer, "deliveries:read"), perm(api.RoleMember, "deliveries:write")

	type listIn struct {
		PageIn
		FieldSet
		Status        string `query:"status" enum:"pending,running,succeeded,dead,cancelled" doc:"dead lists the dead-letter queue."`
		DestinationID string `query:"destination_id" format:"uuid"`
		EventID       string `query:"event_id" format:"uuid"`
		RouteID       string `query:"route_id" format:"uuid"`
		ReplayID      string `query:"replay_id" format:"uuid"`
		EndpointID    string `query:"endpoint_id" format:"uuid"`
	}
	regFieldList(s, http.MethodGet, "/deliveries", "list-deliveries", tag, "List deliveries", read,
		func(ctx context.Context, in *listIn) (*Out[api.Page[api.Delivery]], error) {
			pg, err := s.store.ListDeliveries(ctx, mustPrincipal(ctx).WorkspaceID, store.DeliveryFilter{Status: in.Status,
				DestinationID: in.DestinationID, EventID: in.EventID, RouteID: in.RouteID, ReplayID: in.ReplayID, EndpointID: in.EndpointID}, in.params())
			if err != nil {
				return nil, s.mapStoreErr(err, "deliveries")
			}
			return out(pg), nil
		})

	type deliveryGet struct {
		IDIn
		WaitFor string `query:"wait_for" enum:"final"`
		Wait    int    `query:"wait" minimum:"0" maximum:"60" doc:"Wait for a final delivery for up to this many seconds. On timeout return its current state."`
	}
	reg(s, http.MethodGet, "/deliveries/{id}", "get-delivery", tag, "Get a delivery with its attempt history", read,
		func(ctx context.Context, in *deliveryGet) (*Out[api.DeliveryDetail], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			if in.Wait > 0 && in.WaitFor != "final" {
				return nil, errBadRequest("Set wait_for=final when waiting for a delivery.")
			}
			d, err := waitFor(ctx, s, ws, live.Filter{Types: map[string]bool{"delivery": true}}, in.Wait, func() (*api.Delivery, bool, error) {
				d, err := s.store.GetDelivery(ctx, ws, in.ID)
				return d, err == nil && d.Status != "pending" && d.Status != "running", err
			})
			if err != nil {
				return nil, s.mapStoreErr(err, "The delivery")
			}
			rows, err := s.store.ListAttempts(ctx, ws, d.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "attempts")
			}
			detail := api.DeliveryDetail{Delivery: *d, Attempts: make([]api.Attempt, len(rows))}
			current := store.AttemptSource{Credentials: s.cfg.DataCredentials()}
			var historical store.AttemptSource
			for _, a := range rows {
				if !a.FilteredRequest {
					historical, err = s.store.HistoricalAttemptSource(ctx, ws, d.ID)
					if err != nil {
						return nil, s.mapStoreErr(err, "event credentials")
					}
					break
				}
			}
			cfg, err := s.store.EventRedaction(ctx, ws, d.EventID)
			if err != nil {
				return nil, s.mapStoreErr(err, "event redaction")
			}
			for i := range rows {
				if rows[i].FilteredRequest {
					detail.Attempts[i] = attemptView(&rows[i], cfg, current)
				} else {
					detail.Attempts[i] = attemptView(&rows[i], cfg, historical)
				}
			}
			return out(detail), nil
		}, describe("Each attempt records the request that was sent (masked like the event detail: credential headers, credential-like query parameters and the headers that the endpoint redacts), the response status, headers and a bounded copy of the response body, or the classified transport error."))

	reg(s, http.MethodGet, "/deliveries/{id}/request", "preview-delivery-request", tag, "Render the request of a delivery", read,
		func(ctx context.Context, in *IDIn) (*Out[api.RequestPreview], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			snaps, err := s.store.DeliverySnapshots(ctx, ws, []string{in.ID})
			if err != nil {
				return nil, s.mapStoreErr(err, "The delivery")
			}
			if len(snaps) == 0 {
				return nil, errNotFound("The delivery")
			}
			sn := snaps[0]
			if !mustPrincipal(ctx).HasScope("destinations:read") {
				return nil, errForbidden("Rendering the destination requires destinations:read.")
			}
			ev, err := s.computationEvent(ctx, sn.EventID, false)
			if err != nil {
				return nil, s.mapStoreErr(err, "The event")
			}
			d, err := s.store.GetDestination(ctx, ws, sn.DestinationID, s.requireVerified())
			if err != nil {
				return nil, s.mapStoreErr(err, "The destination")
			}
			req, err := s.renderPreview(ctx, ws, ev, sn.Transform, sn.Override, sn.BodyOverride, d)
			if err != nil {
				return nil, newError(http.StatusUnprocessableEntity, "transform_failed", err.Error())
			}
			return out(*req), nil
		})

	regAtomic(s, http.MethodPost, "/deliveries/{id}/retry", "retry-delivery", tag, "Retry a dead or cancelled delivery", write,
		func(ctx context.Context, in *IDIn) (*Out[api.Delivery], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			d, err := s.store.GetDelivery(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The delivery")
			}
			if d.Status != "dead" && d.Status != "cancelled" {
				return nil, errConflict("not_retryable", "Only dead or cancelled deliveries can be retried. To send a delivered event again, create a replay.")
			}
			dest, err := s.store.GetDestination(ctx, ws, d.DestinationID, s.requireVerified())
			if err != nil {
				return nil, s.mapStoreErr(err, "The destination")
			}
			if dest.ArchivedAt != nil || !dest.Verified {
				return nil, errConflict("destination_unusable", "The destination is archived or not verified.")
			}
			if err := s.store.RetryDelivery(ctx, ws, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "The delivery")
			}
			afterEdit(ctx, func(context.Context) { s.notifier.JobsQueued() })
			afterEdit(ctx, func(context.Context) { s.notifier.DeliveryChanged(ws, in.ID, "pending") })
			if err := s.audit(ctx, "delivery.retry", "delivery", in.ID, nil); err != nil {
				return nil, err
			}
			d, err = s.store.GetDelivery(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The delivery")
			}
			return out(*d), nil
		}, describe("A retry continues the same delivery: it keeps its identifier and attempt history and receives a fresh retry budget. This differs from a replay, which creates a new delivery."))

	regAtomic(s, http.MethodPost, "/deliveries/{id}/cancel", "cancel-delivery", tag, "Cancel a pending or running delivery", write,
		func(ctx context.Context, in *IDIn) (*Out[api.Delivery], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			if err := s.store.CancelDelivery(ctx, ws, in.ID); err != nil {
				if _, gerr := s.store.GetDelivery(ctx, ws, in.ID); gerr == nil {
					return nil, errConflict("not_cancellable", "The delivery has already finished.")
				}
				return nil, s.mapStoreErr(err, "The delivery")
			}
			afterEdit(ctx, func(context.Context) { s.notifier.DeliveryChanged(ws, in.ID, "cancelled") })
			if err := s.audit(ctx, "delivery.cancel", "delivery", in.ID, nil); err != nil {
				return nil, err
			}
			d, err := s.store.GetDelivery(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The delivery")
			}
			return out(*d), nil
		}, describe("No further attempts are made. A request that is already in flight cannot be recalled; its outcome is recorded on the attempt but does not change the cancelled state."))

	const rtag = "Replays"
	rwrite := perm(api.RoleMember, "replays:write")

	type replayIn struct {
		Body api.ReplayInput
	}
	preview := func(plan *replayPlan) api.ReplayPreview {
		return api.ReplayPreview{EventCount: plan.eventCount, DeliveryCount: len(plan.deliveries),
			RequiresConfirmation: len(plan.deliveries) > replayConfirmThreshold, Items: plan.items, ItemsTruncated: plan.truncated}
	}
	reg(s, http.MethodPost, "/replays/preview", "preview-replay", rtag, "Preview the effect of a replay", rwrite,
		func(ctx context.Context, in *replayIn) (*Out[api.ReplayPreview], error) {
			plan, err := s.planReplay(ctx, mustPrincipal(ctx).WorkspaceID, in.Body)
			if err != nil {
				return nil, err
			}
			return out(preview(plan)), nil
		}, describe("Nothing is sent or stored. The response lists the deliveries the replay would create and renders the first requests."))

	regAtomic(s, http.MethodPost, "/replays", "create-replay", rtag, "Replay events or deliveries", rwrite,
		func(ctx context.Context, in *replayIn) (*Out[api.Replay], error) {
			p := mustPrincipal(ctx)
			if !replayLimiter.Allow(p.WorkspaceID) {
				return nil, newError(http.StatusTooManyRequests, "", "Too many replays were started. Wait a moment.")
			}
			plan, err := s.planReplay(ctx, p.WorkspaceID, in.Body)
			if err != nil {
				return nil, err
			}
			if len(plan.deliveries) == 0 {
				reason := "no delivery would be created"
				for _, it := range plan.items {
					if it.Skipped != "" {
						reason = it.Skipped
						break
					}
				}
				return nil, newError(http.StatusUnprocessableEntity, "nothing_to_replay", "The replay creates no deliveries: "+reason+".")
			}
			if p.IsDemo && len(plan.deliveries) > 20 {
				return nil, errLimit("Demo workspaces can replay at most 20 deliveries at a time.")
			}
			budget, bound := approvalBudget(ctx)
			if bound && len(plan.deliveries) > budget {
				return nil, errForbidden("The replay exceeds the approval budget.")
			}
			if len(plan.deliveries) > replayConfirmThreshold && !bound {
				return nil, newError(http.StatusConflict, "confirmation_required",
					"This replay creates "+strconv.Itoa(len(plan.deliveries))+" deliveries. Obtain a single-use approval from another administrator.")
			}
			r, err := s.store.CreateReplay(ctx, p.WorkspaceID, store.NewReplay{Kind: plan.kind, Target: plan.target, DestinationID: plan.destID,
				Modifications: in.Body.Modifications, Note: strings.TrimSpace(in.Body.Note), EventCount: plan.eventCount,
				ActorType: string(p.Kind), ActorID: p.ActorID(), ActorLabel: p.Label()}, plan.deliveries)
			if err != nil {
				return nil, s.mapStoreErr(err, "replay")
			}
			afterEdit(ctx, func(context.Context) { s.notifier.JobsQueued() })
			if err := s.audit(ctx, "replay.create", "replay", r.ID, map[string]any{"kind": plan.kind, "target": plan.target,
				"events": plan.eventCount, "deliveries": len(plan.deliveries), "modified": r.Modified}); err != nil {
				return nil, err
			}
			return out(*r), nil
		}, status(http.StatusCreated), idempotent(), describe("A replay creates new deliveries (new identifiers) that reference the original, unmodified event. With event_ids and target routes, the endpoint's current routes are evaluated; with target destination, the events are sent to one verified destination. With delivery_ids, each delivery is sent again to its destination with the request it was created with. Modifications apply to a single event or delivery and are stored on the replay. Destination pause state, concurrency and rate limits apply to replayed deliveries. Replays that create more than 25 deliveries require an independent approval."))

	reg(s, http.MethodGet, "/replays", "list-replays", rtag, "List replay history", read,
		func(ctx context.Context, in *PageIn) (*Out[api.Page[api.Replay]], error) {
			pg, err := s.store.ListReplays(ctx, mustPrincipal(ctx).WorkspaceID, in.params())
			if err != nil {
				return nil, s.mapStoreErr(err, "replays")
			}
			return out(pg), nil
		})

	reg(s, http.MethodGet, "/replays/{id}", "get-replay", rtag, "Get a replay", read,
		func(ctx context.Context, in *IDIn) (*Out[api.Replay], error) {
			r, err := s.store.GetReplay(ctx, mustPrincipal(ctx).WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The replay")
			}
			return out(*r), nil
		}, describe("List the deliveries of a replay with GET /deliveries?replay_id=."))
}
