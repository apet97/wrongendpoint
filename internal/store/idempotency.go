package store

import (
	"bytes"
	"context"
	"errors"
	"net/http"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/jackc/pgx/v5"
)

type IdempotentRequest struct {
	RequestHash      []byte
	Status           *int
	Response         []byte
	EffectID         *string
	AwaitingApproval bool
}

type StartIdentity struct {
	WorkspaceID, Actor, Key string
	RequestHash             []byte
}

var ErrStartInProgress = errors.New("idempotent start is in progress")

func (s *Store) LookupStart(ctx context.Context, start StartIdentity) (*IdempotentRequest, error) {
	var rec IdempotentRequest
	err := s.DB(ctx).QueryRow(ctx, `SELECT request_hash, status,
		CASE WHEN coalesce(finished_at, created_at) > now() - interval '24 hours' THEN response END,effect_id,awaiting_approval_until IS NOT NULL
		FROM idempotency_keys WHERE workspace_id=$1 AND actor=$2 AND key=$3`,
		start.WorkspaceID, start.Actor, start.Key).Scan(&rec.RequestHash, &rec.Status, &rec.Response, &rec.EffectID, &rec.AwaitingApproval)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &rec, err
}

func (s *Store) BeginIdempotent(ctx context.Context, start StartIdentity) (string, *IdempotentRequest, error) {
	if err := s.checkExecution(ctx, s.DB(ctx)); err != nil {
		return "", nil, err
	}
	generation := ids.New()
	tag, err := s.DB(ctx).Exec(ctx, `INSERT INTO idempotency_keys(workspace_id, actor, key, request_hash, generation) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (workspace_id, actor, key) DO NOTHING`, start.WorkspaceID, start.Actor, start.Key, start.RequestHash, generation)
	if err != nil {
		return "", nil, err
	}
	if tag.RowsAffected() == 1 {
		return generation, nil, nil
	}
	rec, err := s.LookupStart(ctx, start)
	if err == nil && rec == nil {
		err = ErrStartInProgress
	}
	return "", rec, err
}

func (s *Store) FinishIdempotent(ctx context.Context, start StartIdentity, generation string, status int, response []byte, replayID string) error {
	if replayID != "" {
		if _, ok := s.DB(ctx).(pgx.Tx); !ok || status != http.StatusCreated {
			return errors.New("replay start requires a committed operation in the same transaction")
		}
	}
	if len(response) > 1<<20 {
		response = nil
	}
	return affected(s.DB(ctx).Exec(ctx, `UPDATE idempotency_keys SET status=$5, response=$6, replay_id=$7, finished_at=clock_timestamp()
		WHERE workspace_id=$1 AND actor=$2 AND key=$3 AND generation=$4 AND status IS NULL`,
		start.WorkspaceID, start.Actor, start.Key, generation, status, response, nullable(replayID)))
}

func (s *Store) DeleteIdempotent(ctx context.Context, start StartIdentity, generation string) error {
	return affected(s.DB(ctx).Exec(ctx, `DELETE FROM idempotency_keys
		WHERE workspace_id=$1 AND actor=$2 AND key=$3 AND generation=$4 AND status IS NULL`,
		start.WorkspaceID, start.Actor, start.Key, generation))
}

func (s *Store) LinkEffectStart(ctx context.Context, start StartIdentity, generation, id string) error {
	if _, ok := s.DB(ctx).(pgx.Tx); !ok {
		return errors.New("effect start requires an atomic business transaction")
	}
	return affected(s.DB(ctx).Exec(ctx, `UPDATE idempotency_keys SET effect_id=$5,status=201,finished_at=clock_timestamp()
        WHERE workspace_id=$1 AND actor=$2 AND key=$3 AND generation=$4 AND status IS NULL`,
		start.WorkspaceID, start.Actor, start.Key, generation, id))
}

func (s *Store) FinishCaptureStart(ctx context.Context, start StartIdentity, generation, event string, response []byte) error {
	if _, ok := s.DB(ctx).(pgx.Tx); !ok {
		return errors.New("capture start requires an atomic business transaction")
	}
	return affected(s.DB(ctx).Exec(ctx, `UPDATE idempotency_keys SET status=200,response=$5,capture_event_id=$6,
        finished_at=clock_timestamp() WHERE workspace_id=$1 AND actor=$2 AND key=$3 AND generation=$4 AND status IS NULL`,
		start.WorkspaceID, start.Actor, start.Key, generation, response, event))
}

// Wait for approval with a fingerprint but no response or executable work.
func (s *Store) WaitForReplayApproval(ctx context.Context, start StartIdentity) error {
	gen, existing, err := s.BeginIdempotent(ctx, start)
	if err != nil {
		return err
	}
	if existing != nil {
		if existing.AwaitingApproval && bytes.Equal(start.RequestHash, existing.RequestHash) {
			return nil
		}
		return ErrEffectKeyConflict
	}
	return affected(s.DB(ctx).Exec(ctx, `UPDATE idempotency_keys SET awaiting_approval_until=clock_timestamp()+interval '24 hours'
        WHERE workspace_id=$1 AND actor=$2 AND key=$3 AND generation=$4`, start.WorkspaceID, start.Actor, start.Key, gen))
}

func (s *Store) ClaimApprovedReplayStart(ctx context.Context, start StartIdentity) (string, *IdempotentRequest, error) {
	generation, existing, err := s.BeginIdempotent(ctx, start)
	if err != nil || existing == nil || !existing.AwaitingApproval || !bytes.Equal(existing.RequestHash, start.RequestHash) {
		return generation, existing, err
	}
	err = s.DB(ctx).QueryRow(ctx, `UPDATE idempotency_keys SET awaiting_approval_until=NULL
        WHERE workspace_id=$1 AND actor=$2 AND key=$3 AND request_hash=$4 AND awaiting_approval_until>clock_timestamp()
        RETURNING generation`, start.WorkspaceID, start.Actor, start.Key, start.RequestHash).Scan(&generation)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", existing, ErrStartInProgress
	}
	return generation, nil, err
}
