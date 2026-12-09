package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/jackc/pgx/v5"
)

type CaptureShare struct {
	ID        string    `json:"id" format:"uuid"`
	EventID   string    `json:"event_id" format:"uuid"`
	ExpiresAt time.Time `json:"expires_at"`
	Token     string    `json:"token,omitempty"`
}

func (s *Store) CreateCaptureShare(ctx context.Context, ws, event string, ttl int) (*CaptureShare, error) {
	id, token := ids.New(), ids.APIToken()
	hash := sha256.Sum256([]byte(token))
	db := s.DB(ctx)
	if _, err := queryOne[struct{ ID string }](ctx, db, `SELECT id FROM events WHERE workspace_id=$1 AND id=$2 FOR NO KEY UPDATE`, ws, event); err != nil {
		return nil, err
	}
	row, err := queryOne[CaptureShare](ctx, db, `INSERT INTO capture_shares(workspace_id,id,event_id,token_hash,expires_at,policy_revision)
		SELECT e.workspace_id,$3,e.id,$4,clock_timestamp()+make_interval(secs=>$5),w.approval_revision
		FROM events e JOIN workspaces w ON w.id=e.workspace_id
		WHERE e.workspace_id=$1 AND e.id=$2 AND (SELECT count(*) FROM capture_shares s WHERE s.event_id=e.id AND s.expires_at>clock_timestamp())<8
		RETURNING id,event_id,expires_at`, ws, event, id, hash[:], ttl)
	if err == nil {
		row.Token = token
	}
	return row, err
}

func (s *Store) CaptureShares(ctx context.Context, ws, event string) ([]CaptureShare, error) {
	return queryAll[CaptureShare](ctx, s.DB(ctx), `SELECT id,event_id,expires_at FROM capture_shares
		WHERE workspace_id=$1 AND event_id=$2 AND expires_at>clock_timestamp() ORDER BY id`, ws, event)
}

func (s *Store) RevokeCaptureShare(ctx context.Context, ws, id string) error {
	return affected(s.DB(ctx).Exec(ctx, `DELETE FROM capture_shares WHERE workspace_id=$1 AND id=$2`, ws, id))
}

func (s *Store) SharedCapture(ctx context.Context, id, token string) (*EventRow, error) {
	hash := sha256.Sum256([]byte(token))
	var ws, event string
	err := s.DB(ctx).QueryRow(ctx, `SELECT s.workspace_id,s.event_id FROM capture_shares s JOIN workspaces w ON w.id=s.workspace_id
		WHERE s.id=$1 AND s.token_hash=$2 AND s.expires_at>clock_timestamp() AND s.policy_revision=w.approval_revision
		FOR SHARE OF s,w`, id, hash[:]).Scan(&ws, &event)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.GetEvent(ctx, ws, event)
}
