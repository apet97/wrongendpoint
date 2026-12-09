package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func (s *Server) planSequence(ctx context.Context, ws string, in api.ReplayInput) (*replayPlan, error) {
	seq := in.Sequence
	if len(in.EventIDs) < 1 || len(in.EventIDs) > 50 || len(in.DeliveryIDs) != 0 || in.ReleaseOriginal ||
		in.Modifications != nil || (in.Target != "" && in.Target != "destination") {
		return nil, errInvalid("sequence", "Select 1–50 accepted captures and one direct destination. Sequence replay sends projected captures without edits.")
	}
	p := mustPrincipal(ctx)
	if !p.HasScope("events:read") || !p.HasScope("destinations:read") {
		return nil, errForbidden("Sequence replay requires read access to the events and destination.")
	}
	sequence := &store.SequencePlan{StartDelay: seq.StartDelaySeconds, EnvironmentID: seq.EnvironmentID}
	dstID := in.DestinationID
	if seq.EnvironmentID != "" {
		if dstID != "" || seq.DestinationKey == "" {
			return nil, errInvalid("sequence.destination_key", "Choose an environment variable or a direct destination.")
		}
		if !p.HasScope("http-client:read") {
			return nil, errForbidden("Reading the environment requires http-client:read.")
		}
		var err error
		dstID, sequence.EnvironmentRevision, err = s.store.SequenceEnvironment(ctx, ws, seq.EnvironmentID, seq.DestinationKey)
		if err != nil {
			return nil, s.mapStoreErr(err, "Environment destination variable")
		}
	} else if seq.DestinationKey != "" {
		return nil, errInvalid("sequence.environment_id", "Select the environment that contains this destination variable.")
	}
	if !ids.Valid(dstID) {
		return nil, errInvalid("destination_id", "Choose a verified destination ID.")
	}
	dst, err := s.store.SequenceDestination(ctx, ws, dstID)
	if err != nil {
		return nil, s.sequenceError(err)
	}
	u, err := s.outbound.Policy().CheckURL(dst.URL)
	if err != nil || s.cfg.DataCredentials().ProtectedTarget(u) {
		return nil, errInvalid("destination_id", "The destination is blocked by the current egress policy.")
	}
	keys := make(map[string]bool, len(in.EventIDs))
	for _, id := range in.EventIDs {
		canonical := strings.ToLower(id)
		if !ids.Valid(canonical) || keys[canonical] {
			return nil, errInvalid("event_ids", "Identifiers must be valid and distinct.")
		}
		keys[canonical] = true
	}
	sources, err := s.store.SequenceSources(ctx, ws, in.EventIDs)
	if err != nil {
		return nil, s.sequenceError(err)
	}
	if len(sources) != len(keys) {
		return nil, s.sequenceError(store.ErrSequenceEvidence)
	}
	plan := &replayPlan{kind: "events", target: "destination", destID: dst.ID, eventCount: len(sources), sequence: sequence}
	var offset time.Duration
	for i, source := range sources {
		if !delivery.SequenceMethod(source.Method) {
			return nil, s.sequenceError(store.ErrSequenceEvidence)
		}
		if i > 0 {
			offset += min(source.ReceivedAt.Sub(sources[i-1].ReceivedAt), 30*time.Second).Truncate(time.Millisecond)
		}
		if offset > 2*time.Minute {
			return nil, errLimit("The recorded sequence exceeds two minutes after bounding gaps to 30 seconds. Select a shorter sequence.")
		}
		ms := offset.Milliseconds()
		plan.items = append(plan.items, api.ReplayPlanItem{EventID: source.ID, DestinationID: dst.ID, DestinationName: dst.Name, OffsetMS: &ms})
		plan.deliveries = append(plan.deliveries, store.NewDelivery{
			ID: ids.New(), EventID: source.ID, DestinationID: dst.ID, DestinationVersion: &dst.DispatchVersion,
			MaxAttempts: 1, ReplayProjection: &source.Projection, SequenceOffset: offset, Sequence: true,
		})
	}
	return plan, nil
}

func (s *Server) sequenceError(err error) error {
	switch {
	case errors.Is(err, store.ErrSequenceEvidence), errors.Is(err, store.ErrProtectedCapture):
		return errConflict("evidence_unavailable", store.ErrSequenceEvidence.Error())
	case errors.Is(err, store.ErrSequenceChanged):
		return errConflict("sequence_changed", store.ErrSequenceChanged.Error())
	default:
		return s.featureError(err, "Replay sequence")
	}
}

func (s *Server) registerSequenceReplay() {
	reg(s, http.MethodGet, "/replays/{id}/sequence", "list-replay-sequence", "Replays", "Read the ordered replay receipts", perm(api.RoleViewer, "deliveries:read"),
		func(ctx context.Context, in *IDIn) (*Out[[]api.SequenceReplayItem], error) {
			p := mustPrincipal(ctx)
			if !p.HasScope("events:read") || !p.HasScope("destinations:read") {
				return nil, errForbidden("Sequence provenance requires event and destination access.")
			}
			items, err := s.store.SequenceItems(ctx, p.WorkspaceID, in.ID)
			if err != nil {
				return nil, s.sequenceError(err)
			}
			return out(items), nil
		})
	type settleSequence struct {
		IDIn
		DeliveryID string `path:"delivery_id" format:"uuid"`
		Body       struct {
			TransmissionID string `json:"transmission_id" format:"uuid"`
			Disposition    string `json:"disposition" enum:"confirmed_received,confirmed_not_received,evidence_unavailable"`
		}
	}
	regAtomic(s, http.MethodPost, "/replays/{id}/sequence/{delivery_id}/settle", "settle-replay-sequence-item", "Replays",
		"Settle a held replay item using independent receiver evidence", perm(api.RoleAdmin, "effects:reconcile"),
		func(ctx context.Context, in *settleSequence) (*Out[api.SequenceReplayItem], error) {
			p := mustPrincipal(ctx)
			if !p.HasScope("deliveries:read") || !p.HasScope("events:read") || !p.HasScope("destinations:read") {
				return nil, errForbidden("Settlement requires the delivery, event and destination grants.")
			}
			v, err := s.store.SettleSequenceItem(ctx, p.WorkspaceID, in.ID, in.DeliveryID, in.Body.TransmissionID, in.Body.Disposition)
			if err != nil {
				return nil, s.sequenceError(err)
			}
			if err := s.audit(ctx, "replay.sequence_settle", "replay", in.ID, map[string]any{
				"delivery_id": in.DeliveryID, "transmission_id": in.Body.TransmissionID, "disposition": in.Body.Disposition,
			}); err != nil {
				return nil, err
			}
			return out(*v), nil
		})

	type bulkRecovery struct {
		Body struct {
			DeliveryIDs []string `json:"delivery_ids" minItems:"1" maxItems:"50" uniqueItems:"true"`
		}
	}
	regAtomic(s, http.MethodPost, "/deliveries/recover", "bulk-recover-deliveries", "Deliveries",
		"Recover selected dead letters without prior attempts", perm(api.RoleMember, "deliveries:write"),
		func(ctx context.Context, in *bulkRecovery) (*Out[[]api.Delivery], error) {
			p := mustPrincipal(ctx)
			if !p.HasScope("deliveries:read") || !p.HasScope("events:read") || !p.HasScope("destinations:read") {
				return nil, errForbidden("Recovery requires delivery, source and destination access.")
			}
			outcome, err := s.store.BulkRecoverDeliveries(ctx, p.WorkspaceID, in.Body.DeliveryIDs)
			if err != nil {
				return nil, s.mapStoreErr(err, "Selected deliveries")
			}
			if err := s.audit(ctx, "delivery.bulk_recover", "delivery", "", map[string]any{"delivery_ids": in.Body.DeliveryIDs}); err != nil {
				return nil, err
			}
			afterEdit(ctx, func(context.Context) { s.notifier.JobsQueued() })
			return out(outcome), nil
		}, describe("Atomically requeues the same delivery IDs. Each item must have an available source and receiver binding and no prior attempt."))
}
