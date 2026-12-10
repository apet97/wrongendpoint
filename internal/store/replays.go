package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
)

const replayCols = `id, kind, target, destination_id, modified, modifications, note, event_count, delivery_count, actor_type, actor_label, created_at,is_sequence`

var ErrUpgradeDeliveryHeld = errors.New("Settle the held delivery with independent evidence before replaying it to the same receiver.")

var ErrGatewayReplayDestination = errors.New("Choose and review a direct destination to replay captures from an endpoint with an active Gateway policy.")

type NewReplay struct {
	Sequence      *SequencePlan
	Kind          string
	Target        string
	DestinationID string
	Modifications *api.ReplayModifications
	Note          string
	EventCount    int
	ActorType     string
	ActorID       string
	ActorLabel    string
}

func (s *Store) CreateReplay(ctx context.Context, ws string, r NewReplay, deliveries []NewDelivery) (*api.Replay, error) {
	id := ids.New()
	var out *api.Replay
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		events, destinations := make([]string, 0, len(deliveries)), make([]string, 0, len(deliveries))
		for _, d := range deliveries {
			events = append(events, d.EventID)
			destinations = append(destinations, d.DestinationID)
		}
		if r.Target == "routes" {
			routeIDs := make([]string, 0, len(deliveries))
			for _, delivery := range deliveries {
				if delivery.RouteID != nil {
					routeIDs = append(routeIDs, *delivery.RouteID)
				}
			}
			policies, err := queryAll[struct{ Gateway api.GatewayPolicy }](ctx, tx, `SELECT gateway FROM routes
				WHERE workspace_id=$1 AND id=ANY($2::uuid[]) ORDER BY id FOR SHARE`, ws, routeIDs)
			if err != nil {
				return err
			}
			for _, policy := range policies {
				if policy.Gateway.Active() {
					return ErrGatewayReplayDestination
				}
			}
		}
		var held bool
		err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM unnest($2::uuid[],$3::uuid[]) requested(event_id,destination_id)
            JOIN deliveries d ON (d.event_id,d.destination_id)=(requested.event_id,requested.destination_id)
            LEFT JOIN delivery_upgrade_holds h ON h.delivery_id=d.id AND h.settled_at IS NULL WHERE d.workspace_id=$1
			AND (h.delivery_id IS NOT NULL OR d.status='held'))
			OR EXISTS(SELECT FROM unnest($2::uuid[],$3::uuid[]) requested(event_id,destination_id)
			 JOIN sequence_replay_items i USING(event_id,destination_id) WHERE i.workspace_id=$1 AND (i.archived_status='held' OR (i.archived_status='evidence_unavailable' AND i.transmission_id IS NOT NULL)))`, ws, events, destinations).Scan(&held)
		if err != nil {
			return err
		}
		if held {
			return ErrUpgradeDeliveryHeld
		}
		out, err = queryOne[api.Replay](ctx, tx, `INSERT INTO replays (id, workspace_id, kind, target, destination_id, modified, modifications, note,
			event_count, delivery_count, actor_type, actor_id, actor_label,is_sequence)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13,$14) RETURNING `+replayCols,
			id, ws, r.Kind, r.Target, nullable(r.DestinationID), r.Modifications != nil, r.Modifications, r.Note, r.EventCount,
			len(deliveries), r.ActorType, nullable(r.ActorID), r.ActorLabel, r.Sequence != nil)
		if err != nil {
			return err
		}
		for i := range deliveries {
			deliveries[i].ReplayID = &id
			deliveries[i].Trigger = "replay"
			deliveries[i].executionApproval = executionApproval(ctx)
		}
		if r.Sequence != nil {
			if err := s.insertSequence(ctx, tx, ws, id, *r.Sequence, deliveries); err != nil {
				return err
			}
		}
		return s.InsertDeliveries(ctx, tx, ws, deliveries)
	})
	return out, mapErr(err)
}

func (s *Store) ListReplays(ctx context.Context, ws string, p PageParams) (api.Page[api.Replay], error) {
	limit := p.limit()
	rows, err := queryAll[api.Replay](ctx, s.Pool, `SELECT `+replayCols+` FROM replays
		WHERE workspace_id = $1 AND ($2::uuid IS NULL OR id < $2) ORDER BY id DESC LIMIT $3`, ws, nullable(p.Cursor), limit+1)
	if err != nil {
		return api.Page[api.Replay]{}, err
	}
	return page(rows, limit, func(r api.Replay) string { return r.ID }), nil
}

func (s *Store) GetReplay(ctx context.Context, ws, id string) (*api.Replay, error) {
	return queryOne[api.Replay](ctx, s.Pool, `SELECT `+replayCols+` FROM replays WHERE workspace_id = $1 AND id = $2`, ws, id)
}

func (s *Store) DestinationsByID(ctx context.Context, ws string, destIDs []string, requireVerified bool) (map[string]*api.Destination, error) {
	rows, err := queryAll[DestinationRow](ctx, s.DB(ctx), `SELECT `+destinationCols+destinationFrom+` WHERE d.workspace_id = $1 AND d.id = ANY($2::uuid[])`, ws, destIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*api.Destination, len(rows))
	for i := range rows {
		d := rows[i].finish(requireVerified)
		out[d.ID] = d
	}
	return out, nil
}
