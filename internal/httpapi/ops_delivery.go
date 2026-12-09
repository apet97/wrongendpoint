package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/live"
	"github.com/apet97/wrongendpoint/internal/netutil"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/redact"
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
	sequence   *store.SequencePlan
	kind       string
	target     string
	destID     string
	eventCount int
	deliveries []store.NewDelivery
	items      []api.ReplayPlanItem
	truncated  bool
}

// Hash every delivery tuple, independently of preview pagination and generated IDs.
func (p *replayPlan) setDigest() string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	if p.sequence != nil {
		_ = enc.Encode(p.sequence)
	}
	for _, d := range p.deliveries {
		_ = enc.Encode([5]any{d.EventID, d.RouteID, d.DestinationID, d.DestinationVersion, d.SourceDeliveryID})
		if p.sequence != nil {
			_ = enc.Encode([2]any{d.SequenceOffset, d.ReplayProjection})
		}
	}
	return hex.EncodeToString(h.Sum(nil))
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
	if in.Sequence != nil {
		return s.planSequence(ctx, ws, in)
	}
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
	if in.ReleaseOriginal && (target != "destination" || !canReveal(p) || !p.HasScope("replays:release-original")) {
		return nil, errForbidden("Releasing an original requires a direct destination, reveal access and replays:release-original.")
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
	sourceIDs := in.EventIDs
	if len(sourceIDs) == 0 {
		sourceIDs = in.DeliveryIDs
	}
	ordered := make([]string, 0, len(sourceIDs))
	for _, raw := range sourceIDs {
		id, err := uuid.Parse(raw)
		if err != nil || seen[id.String()] {
			return nil, errInvalid("", "Identifiers must be valid and distinct.")
		}
		seen[id.String()] = true
		ordered = append(ordered, id.String())
	}
	slices.Sort(ordered)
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
	schedule := func(ev *store.EventRow, d *api.Destination, routeID *string, t *rules.Transform, o *store.RequestOverride, body []byte, source *string) error {
		if len(plan.deliveries) >= replayMaxDeliveries {
			return errLimit("The replay would create more than 5000 deliveries. Replay fewer events at a time.")
		}
		cfg := ev.Redaction
		version := d.DispatchVersion
		nd := store.NewDelivery{ID: ids.New(), EventID: ev.ID, DestinationID: d.ID, RouteID: routeID, SourceDeliveryID: source, Trigger: "replay",
			MaxAttempts: max(1, d.RetryPolicy.MaxAttempts), DeadlineAt: now.Add(time.Duration(d.RetryPolicy.MaxAgeSeconds) * time.Second),
			Transform: t, Override: o, BodyOverride: body, ReplayProjection: &cfg, DestinationVersion: &version}
		if in.ReleaseOriginal {
			nd.ReplayProjection = nil
			nd.ReleaseOriginal = true
		}
		if source != nil && ov == nil {
			nd.InheritOverride = true
			nd.Override = nil
			nd.BodyOverride = nil
		}
		plan.deliveries = append(plan.deliveries, nd)
		it := api.ReplayPlanItem{EventID: ev.ID, DestinationID: d.ID, DestinationName: d.Name}
		if routeID != nil {
			it.RouteID = *routeID
		}
		if len(plan.items) < replayRenderedItems {
			it.Request, _ = s.renderProjectedPreview(ctx, ev, t, o, body, d, cfg)
		}
		addItem(it)
		return nil
	}

	type endpointRoutes struct {
		routes []store.IngestRoute
		filter []*rules.CompiledFilter
	}
	cache := map[string]*endpointRoutes{}
	destCache := map[string]*api.Destination{}

	var direct *api.Destination
	if target == "destination" {
		if !ids.Valid(in.DestinationID) {
			return nil, errInvalid("destination_id", "destination_id is required for target destination.")
		}
		direct, err = s.store.GetDestination(ctx, ws, in.DestinationID, s.requireVerified())
		if err != nil {
			return nil, s.mapStoreErr(err, "The destination")
		}
		if reason := usable(direct); reason != "" {
			return nil, errConflict("destination_unusable", "The replay cannot be sent: "+reason+".")
		}
		plan.destID = direct.ID
	}
	uniqueEvents := map[string]bool{}
	for batch := range slices.Chunk(ordered, 16) {
		if len(in.EventIDs) > 0 {
			plan.kind = "events"
			events, err := s.store.ReplayEvents(ctx, ws, batch)
			if err != nil {
				return nil, s.mapStoreErr(err, "events")
			}
			if len(events) != len(batch) {
				return nil, errNotFound("One of the events")
			}
			plan.eventCount += len(events)
			switch plan.target {
			case "destination":
				for i := range events {
					events[i].Project(events[i].Redaction)
					if err := schedule(&events[i], direct, nil, nil, ov, bodyOv, nil); err != nil {
						return nil, err
					}
				}
			case "routes":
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
							if r.Gateway.Active() {
								return nil, errConflict("gateway_replay_requires_destination", "Choose and review a direct destination to replay captures from an endpoint with an active Gateway policy.")
							}
							f, ferr := rules.CompileFilterProfile(r.Filter, r.CELMode)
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
					ev.Project(ev.Redaction)
					input := ev.Input()
					if ov != nil {
						input = delivery.ProjectRequest(ev, ov, bodyOv, ev.Redaction).Input()
					}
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
							if err := schedule(ev, d, &routeID, t, ov, bodyOv, nil); err != nil {
								return nil, err
							}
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
			snaps, err := s.store.DeliverySnapshots(ctx, ws, batch)
			if err != nil {
				return nil, s.mapStoreErr(err, "deliveries")
			}
			if len(snaps) != len(batch) {
				return nil, errNotFound("One of the deliveries")
			}
			eventIDs := map[string]bool{}
			var evIDs, destIDs []string
			for _, sn := range snaps {
				if sn.IsSequence {
					return nil, errConflict("sequence_approval_required", "Select the source captures and obtain approval for a new sequence.")
				}
				if !eventIDs[sn.EventID] {
					eventIDs[sn.EventID] = true
					evIDs = append(evIDs, sn.EventID)
				}
				destIDs = append(destIDs, sn.DestinationID)
			}
			events, err := s.store.ReplayEvents(ctx, ws, evIDs)
			if err != nil {
				return nil, s.mapStoreErr(err, "events")
			}
			byID := map[string]*store.EventRow{}
			for i := range events {
				events[i].Project(events[i].Redaction)
				byID[events[i].ID] = &events[i]
			}
			dests, err := s.store.DestinationsByID(ctx, ws, destIDs, s.requireVerified())
			if err != nil {
				return nil, s.mapStoreErr(err, "destinations")
			}
			for _, id := range evIDs {
				uniqueEvents[id] = true
			}
			plan.eventCount = len(uniqueEvents)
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
				projected := *ev
				if sn.ReplayProjection != nil {
					projected.Redaction = redact.MergePolicies(ev.Redaction, *sn.ReplayProjection)
					projected.Project(projected.Redaction)
				}
				if err := schedule(&projected, d, sn.RouteID, sn.Transform, o, body, &source); err != nil {
					return nil, err
				}
			}
		}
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
		if a.ProtectedRequest {
			out.ResponseStatus = nil
			out.RemoteAddr = ""
		}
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

func receiverResultSafe(c config.DataCredentials, headers []api.Header, body []byte, diagnostic string) bool {
	if c.ContainsOutputCredential(string(body)) || c.ContainsOutputCredential(diagnostic) {
		return false
	}
	for _, h := range headers {
		if v, ok := c.PublicHeader(h.Name, h.Value); !ok || v != h.Value ||
			c.ContainsOutputCredential(h.Name) || c.ContainsOutputCredential(h.Value) {
			return false
		}
	}
	return true
}

func (s *Server) registerDeliveries() {
	const tag = "Deliveries"
	read, write := perm(api.RoleViewer, "deliveries:read"), perm(api.RoleMember, "deliveries:write")

	type listIn struct {
		PageIn
		FieldSet
		Status        string `query:"status" enum:"pending,running,succeeded,dead,cancelled,held" doc:"dead lists the dead-letter queue."`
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

	type receiverIn struct {
		IDIn
		AttemptID string `path:"attempt_id" format:"uuid"`
	}
	type receiverResult struct {
		Status    *int          `json:"status,omitempty"`
		Headers   []api.Header  `json:"headers"`
		Body      api.EventBody `json:"body"`
		ErrorKind string        `json:"error_kind,omitempty"`
		Error     string        `json:"error,omitempty"`
	}
	reg(s, http.MethodGet, "/deliveries/{id}/attempts/{attempt_id}/receiver", "reveal-delivery-receiver", tag, "Reveal a retained receiver response", perm(api.RoleAdmin, "receiver-results:reveal"),
		func(ctx context.Context, in *receiverIn) (*Out[receiverResult], error) {
			p := mustPrincipal(ctx)
			if !p.HasScope("deliveries:read") || !p.HasScope("events:read") || !canReveal(p) {
				return nil, errForbidden("Receiver disclosure requires delivery and source-event access.")
			}
			if _, err := s.store.GetDelivery(ctx, p.WorkspaceID, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "delivery")
			}
			source, err := s.store.HistoricalAttemptSource(ctx, p.WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "source event")
			}
			if err := s.audit(ctx, "delivery.receiver_reveal", "delivery", in.ID, map[string]any{"attempt_id": in.AttemptID}); err != nil {
				return nil, err
			}
			r, err := s.store.ReceiverEvidence(ctx, p.WorkspaceID, in.ID, in.AttemptID)
			if err != nil || source.Protected || !receiverResultSafe(source.Credentials, r.ResponseHeaders, r.ResponseBody, r.ErrorMessage) {
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return nil, s.mapStoreErr(err, "receiver evidence")
				}
				return nil, newError(http.StatusConflict, "evidence_unavailable", "Receiver evidence is unavailable for disclosure.")
			}
			body := displayBody(r.ResponseBody, false)
			body.Truncated = r.ResponseTruncated
			return out(receiverResult{Status: r.ResponseStatus, Headers: r.ResponseHeaders, Body: body, ErrorKind: r.ErrorKind, Error: r.ErrorMessage}), nil
		})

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
			if sn.IsSequence {
				return nil, errConflict("evidence_unavailable", "Sequence history retains only the approved projection and transmission identity.")
			}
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
			cfg, err := s.store.CapturedTestRedaction(ctx, ws, ev.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "event redaction")
			}
			if sn.ReplayProjection != nil {
				cfg = redact.MergePolicies(cfg, *sn.ReplayProjection)
				ev.Project(cfg)
			}
			req, err := s.renderProjectedPreview(ctx, ev, sn.Transform, sn.Override, sn.BodyOverride, d, cfg)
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
				return nil, s.mapStoreErr(store.ErrNotRetryable, "The delivery")
			}
			dest, err := s.store.GetDestination(ctx, ws, d.DestinationID, s.requireVerified())
			if err != nil {
				return nil, s.mapStoreErr(err, "The destination")
			}
			if dest.ArchivedAt != nil || !dest.Verified {
				return nil, errConflict("destination_unusable", "The destination is archived or not verified.")
			}
			p := mustPrincipal(ctx)
			allowOriginal := canReveal(p) && p.HasScope("events:read") && p.HasScope("destinations:read") && p.HasScope("replays:release-original")
			if d.ReleaseOriginal && !allowOriginal {
				return nil, errForbidden("Retrying this original release requires source, destination and original-release access.")
			}
			if err := s.store.RetryReviewedDelivery(ctx, ws, in.ID, dest.DispatchVersion, allowOriginal); err != nil {
				return nil, s.mapStoreErr(err, "The delivery")
			}
			afterEdit(ctx, func(context.Context) { s.notifier.JobsQueued() })
			afterEdit(ctx, func(context.Context) { s.notifier.DeliveryChanged(ws, in.ID, "pending") })
			if err := s.audit(ctx, "delivery.retry", "delivery", in.ID, map[string]any{"destination_id": dest.ID, "dispatch_version": dest.DispatchVersion, "release_original": d.ReleaseOriginal}); err != nil {
				return nil, err
			}
			d, err = s.store.GetDelivery(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The delivery")
			}
			return out(*d), nil
		}, describe("A retry continues the same delivery: it keeps its identifier and attempt history and receives a fresh retry budget. The reviewed destination version and source representation must still be valid. A historical replay without that binding requires a newly reviewed replay."))

	regAtomic(s, http.MethodPost, "/deliveries/{id}/cancel", "cancel-delivery", tag, "Cancel a pending or running delivery", write,
		func(ctx context.Context, in *IDIn) (*Out[api.Delivery], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			if err := s.store.CancelDelivery(ctx, ws, in.ID); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					if _, gerr := s.store.GetDelivery(ctx, ws, in.ID); gerr == nil {
						return nil, errConflict("not_cancellable", "The delivery cannot be cancelled in its current state.")
					}
				}
				return nil, s.mapStoreErr(err, "The delivery")
			}
			if err := s.audit(ctx, "delivery.cancel", "delivery", in.ID, nil); err != nil {
				return nil, err
			}
			d, err := s.store.GetDelivery(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The delivery")
			}
			afterEdit(ctx, func(context.Context) { s.notifier.DeliveryChanged(ws, in.ID, d.Status) })
			return out(*d), nil
		}, describe("Stops further attempts. An ordered partition stays blocked until an already claimed attempt settles. A possibly accepted send stays held for review."))

	s.registerSequenceReplay()
	const rtag = "Replays"
	rwrite := perm(api.RoleMember, "replays:write")

	type replayIn struct {
		Body api.ReplayInput
	}
	preview := func(plan *replayPlan) api.ReplayPreview {
		return api.ReplayPreview{ReplaySet: plan.setDigest(), EventCount: plan.eventCount, DeliveryCount: len(plan.deliveries),
			RequiresConfirmation: plan.sequence != nil || len(plan.deliveries) > replayConfirmThreshold, Items: plan.items, ItemsTruncated: plan.truncated}
	}
	reg(s, http.MethodPost, "/replays/preview", "preview-replay", rtag, "Preview the effect of a replay", rwrite,
		func(ctx context.Context, in *replayIn) (*Out[api.ReplayPreview], error) {
			plan, err := s.planReplay(ctx, mustPrincipal(ctx).WorkspaceID, in.Body)
			if err != nil {
				return nil, err
			}
			return out(preview(plan)), nil
		}, describe("Nothing is sent or stored. The response lists the deliveries the replay would create and renders the first requests."))

	reg(s, http.MethodPost, "/replays", "create-replay", rtag, "Replay events or deliveries", rwrite,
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
			if recheck, ok := ctx.Value(recheckKey).(func(context.Context) error); ok {
				if err := recheck(ctx); err != nil {
					return nil, err
				}
			}
			reviewedSet := plan.setDigest()
			start, named := ctx.Value(replayStartKey{}).(store.StartIdentity)
			if plan.sequence != nil && !named {
				return nil, errInvalid("Idempotency-Key", "An Idempotency-Key is required for sequence replay.")
			}
			if _, bound := approvalBudget(ctx); !bound && (p.ApprovalRequired || plan.sequence != nil || len(plan.deliveries) > replayConfirmThreshold) {
				if named {
					if err := s.store.Atomic(ctx, func(c context.Context) error { return s.store.WaitForReplayApproval(c, start) }); err != nil {
						return nil, s.mapStoreErr(err, "replay approval")
					}
				}
				if p.ApprovalRequired {
					return nil, newError(http.StatusForbidden, "approval_required", "A matching independent approval is required.")
				}
				if plan.sequence != nil {
					return nil, errConflict("confirmation_required", "Obtain a single-use approval for the reviewed sequence from another administrator.")
				}
				return nil, newError(http.StatusConflict, "confirmation_required", "This replay creates "+strconv.Itoa(len(plan.deliveries))+" deliveries. Obtain a single-use approval from another administrator.")
			}
			var r *api.Replay
			err = s.atomic(ctx, func(ctx context.Context) error {
				budget, bound := approvalBudget(ctx)
				if bound {
					approval := ctx.Value(approvalKey{}).(*approvalUse)
					if (plan.sequence != nil || plan.target == "routes" || approval.replaySet != "") && approval.replaySet != reviewedSet {
						return errForbidden("The resolved replay set differs from the reviewed preview.")
					}
				}
				if plan.sequence != nil && bound {
					plan.sequence.ApprovalUntil = ctx.Value(approvalKey{}).(*approvalUse).expiresAt
				}
				if bound && len(plan.deliveries) > budget {
					return errForbidden("The replay exceeds the approval budget.")
				}
				var generation string
				if named {
					var existing *store.IdempotentRequest
					if bound {
						generation, existing, err = s.store.ClaimApprovedReplayStart(ctx, start)
					} else {
						generation, existing, err = s.store.BeginIdempotent(ctx, start)
					}
					if err != nil {
						return err
					}
					if existing != nil {
						if !bytes.Equal(start.RequestHash, existing.RequestHash) {
							return errConflict("idempotency_key_reused", "This Idempotency-Key was already used with a different request.")
						}
						return errConflict("idempotency_in_progress", "Another request acquired this Idempotency-Key. Retry to recover its result.")
					}
				}
				r, err = s.store.CreateReplay(ctx, p.WorkspaceID, store.NewReplay{Sequence: plan.sequence, Kind: plan.kind, Target: plan.target, DestinationID: plan.destID,
					Modifications: in.Body.Modifications, Note: strings.TrimSpace(in.Body.Note), EventCount: plan.eventCount,
					ActorType: string(p.Kind), ActorID: p.ActorID(), ActorLabel: p.Label()}, plan.deliveries)
				if err != nil {
					if plan.sequence != nil {
						return s.sequenceError(err)
					}
					return s.mapStoreErr(err, "replay")
				}
				afterEdit(ctx, func(context.Context) { s.notifier.JobsQueued() })
				if err := s.audit(ctx, "replay.create", "replay", r.ID, map[string]any{"kind": plan.kind, "target": plan.target,
					"events": plan.eventCount, "deliveries": len(plan.deliveries), "modified": r.Modified, "sequence": r.IsSequence, "release_original": in.Body.ReleaseOriginal, "destination_id": plan.destID, "set_digest": reviewedSet}); err != nil {
					return err
				}
				if named {
					response, err := json.Marshal(r)
					if err != nil {
						return err
					}
					return s.store.FinishIdempotent(ctx, start, generation, http.StatusCreated, response, r.ID)
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
			return out(*r), nil
		}, status(http.StatusCreated), idempotent(), describe("A replay creates new deliveries (new identifiers) using the projected source request. The reviewed destination and credential version apply to every attempt. With event_ids and target routes, the endpoint's current routes are evaluated; with target destination, the events are sent to one verified destination. With delivery_ids, each delivery is sent again to its destination with the request it was created with. Modifications apply to a single event or delivery and are stored on the replay. Destination pause state, concurrency and rate limits apply to replayed deliveries. Replays that create more than 25 deliveries require an independent approval."))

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
