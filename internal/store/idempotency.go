package store

import (
	"context"

	"github.com/jackc/pgx/v5"
)

type IdempotentRequest struct {
	RequestHash []byte
	Status      *int
	Response    []byte
}

func (s *Store) BeginIdempotent(ctx context.Context, ws, key string, hash []byte) (*IdempotentRequest, error) {
	tag, err := s.Pool.Exec(ctx, `INSERT INTO idempotency_keys AS k (workspace_id, key, request_hash) VALUES ($1, $2, $3)
		ON CONFLICT (workspace_id, key) DO UPDATE SET request_hash = EXCLUDED.request_hash, created_at = now()
		WHERE k.status IS NULL AND k.created_at < now() - interval '60 seconds'`, ws, key, hash)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 1 {
		return nil, nil
	}
	var rec IdempotentRequest
	err = s.Pool.QueryRow(ctx, `SELECT request_hash, status, response FROM idempotency_keys WHERE workspace_id = $1 AND key = $2`, ws, key).
		Scan(&rec.RequestHash, &rec.Status, &rec.Response)
	if err == pgx.ErrNoRows {
		return &IdempotentRequest{RequestHash: hash}, nil
	}
	return &rec, err
}

func (s *Store) FinishIdempotent(ctx context.Context, ws, key string, status int, response []byte) error {
	if len(response) > 1<<20 {
		response = []byte(`{"detail":"The original response was too large to store."}`)
	}
	_, err := s.Pool.Exec(ctx, `UPDATE idempotency_keys SET status = $3, response = $4 WHERE workspace_id = $1 AND key = $2`, ws, key, status, response)
	return err
}

func (s *Store) DeleteIdempotent(ctx context.Context, ws, key string) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM idempotency_keys WHERE workspace_id = $1 AND key = $2`, ws, key)
	return err
}
