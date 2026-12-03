package store

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/wrongendpoint/wrongendpoint/internal/ids"
	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

const replayCols = `id, kind, target, destination_id, modified, modifications, note, event_count, delivery_count, actor_type, actor_label, created_at`

// NewReplay describes a replay to record.
type NewReplay struct {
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

// CreateReplay records a replay and schedules its deliveries atomically. Every delivery
// gets the replay identifier, which is the provenance link shown in the UI.
func (s *Store) CreateReplay(ctx context.Context, ws string, r NewReplay, deliveries []NewDelivery) (*api.Replay, error) {
	id := ids.New()
	var out *api.Replay
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		var err error
		out, err = queryOne[api.Replay](ctx, tx, `INSERT INTO replays (id, workspace_id, kind, target, destination_id, modified, modifications, note,
			event_count, delivery_count, actor_type, actor_id, actor_label)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13) RETURNING `+replayCols,
			id, ws, r.Kind, r.Target, nullable(r.DestinationID), r.Modifications != nil, r.Modifications, r.Note, r.EventCount,
			len(deliveries), r.ActorType, nullable(r.ActorID), r.ActorLabel)
		if err != nil {
			return err
		}
		for i := range deliveries {
			deliveries[i].ReplayID = &id
			deliveries[i].Trigger = "replay"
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

// DestinationsByID returns the destinations of a workspace with the given identifiers.
func (s *Store) DestinationsByID(ctx context.Context, ws string, destIDs []string, requireVerified bool) (map[string]*api.Destination, error) {
	rows, err := queryAll[DestinationRow](ctx, s.Pool, `SELECT `+destinationCols+destinationFrom+` WHERE d.workspace_id = $1 AND d.id = ANY($2::uuid[])`, ws, destIDs)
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
