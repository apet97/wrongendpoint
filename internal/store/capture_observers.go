package store

import (
	"context"
	"log/slog"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/jackc/pgx/v5"
)

type CaptureObserver struct {
	ID            string `json:"id" format:"uuid"`
	EndpointID    string `json:"endpoint_id" format:"uuid"`
	Name          string `json:"name"`
	Revision      int64  `json:"revision"`
	Enabled       bool   `json:"enabled"`
	AllowUnsigned bool   `json:"allow_unsigned"`
}

const observerCols = "id,endpoint_id,name,revision,enabled,allow_unsigned"

func (s *Store) CaptureObservers(ctx context.Context, ws, endpoint string) ([]CaptureObserver, error) {
	return queryAll[CaptureObserver](ctx, s.DB(ctx), "SELECT "+observerCols+" FROM capture_observers WHERE workspace_id=$1 AND endpoint_id=$2 ORDER BY id", ws, endpoint)
}

func (s *Store) SaveCaptureObserver(ctx context.Context, ws string, o CaptureObserver) (*CaptureObserver, error) {
	db := s.DB(ctx)
	if _, err := queryOne[struct{ ID string }](ctx, db, `SELECT id FROM endpoints WHERE workspace_id=$1 AND id=$2 FOR NO KEY UPDATE`, ws, o.EndpointID); err != nil {
		return nil, err
	}
	if o.ID == "" {
		return queryOne[CaptureObserver](ctx, db, `INSERT INTO capture_observers(workspace_id,id,endpoint_id,name,enabled,allow_unsigned)
			SELECT $1,$2,$3,$4,$5,$6 WHERE (SELECT count(*) FROM capture_observers WHERE workspace_id=$1 AND endpoint_id=$3)<16 RETURNING `+observerCols,
			ws, ids.New(), o.EndpointID, o.Name, o.Enabled, o.AllowUnsigned)
	}
	return queryOne[CaptureObserver](ctx, db, `UPDATE capture_observers SET name=$5,enabled=$6,allow_unsigned=$7,revision=revision+1
		WHERE workspace_id=$1 AND endpoint_id=$2 AND id=$3 AND revision=$4 RETURNING `+observerCols,
		ws, o.EndpointID, o.ID, o.Revision, o.Name, o.Enabled, o.AllowUnsigned)
}

func queueCaptureObservers(batch *pgx.Batch, e *EventRow) {
	if e.CaptureEligibility == nil || (*e.CaptureEligibility != "signed" && *e.CaptureEligibility != "unsigned") {
		return
	}
	batch.Queue(`INSERT INTO capture_observations(workspace_id,event_id,observer_id,revision,direction)
		SELECT o.workspace_id,$3,o.id,o.revision,d.direction FROM capture_observers o
		CROSS JOIN (VALUES ('request'),('response')) d(direction)
		WHERE o.workspace_id=$1 AND o.endpoint_id=$2 AND o.enabled AND ($4='signed' OR o.allow_unsigned)`,
		e.WorkspaceID, e.EndpointID, e.ID, *e.CaptureEligibility)
}

// ConsumeCaptureObservations is a polling transaction. It takes ownership
// and settles the immutable observation together, without depending on a wake.
func (s *Store) ConsumeCaptureObservations(ctx context.Context) error {
	_, err := s.consumeCaptureObservations(ctx)
	return err
}

func (s *Store) consumeCaptureObservations(ctx context.Context) (int64, error) {
	tag, err := s.Pool.Exec(ctx, `WITH picked AS (
		SELECT w.workspace_id,w.event_id,w.observer_id,w.revision,w.direction,
			CASE WHEN e.id IS NULL OR (w.direction='response' AND e.exchange_response_state IS DISTINCT FROM 'available')
				THEN 'evidence_unavailable' ELSE 'observed' END AS disposition
		FROM capture_observations w LEFT JOIN events e ON (e.workspace_id,e.id)=(w.workspace_id,w.event_id)
		WHERE w.observed_at IS NULL AND (w.direction='request' OR e.exchange_response_state IS DISTINCT FROM 'pending'
			OR w.admitted_at<clock_timestamp()-interval '1 minute')
		ORDER BY w.admitted_at LIMIT 500 FOR UPDATE OF w SKIP LOCKED
	)
	UPDATE capture_observations w SET observed_at=clock_timestamp(),disposition=p.disposition
	FROM picked p WHERE (w.workspace_id,w.event_id,w.observer_id,w.revision,w.direction)=
		(p.workspace_id,p.event_id,p.observer_id,p.revision,p.direction)`)
	return tag.RowsAffected(), err
}

// RunCaptureObservers drains ready batches under row locks independently of
// janitor maintenance. A bus wake is unnecessary even across worker restarts.
func (s *Store) RunCaptureObservers(ctx context.Context, log *slog.Logger) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		next := time.Second
		n, err := s.consumeCaptureObservations(ctx)
		if err != nil && ctx.Err() == nil {
			log.Warn("consume capture observations", "error", err)
		}
		if n == 500 {
			next = 10 * time.Millisecond
		}
		timer.Reset(next)
	}
}
