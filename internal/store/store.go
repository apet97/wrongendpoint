package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/secrets"
	"github.com/apet97/wrongendpoint/pkg/api"
)

var ErrNotFound = errors.New("not found")

var ErrConflict = errors.New("conflict")
var ErrCaptureBudget = errors.New("workspace capture budget exhausted")

type DBTX interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}

type Store struct {
	requireVerified     bool
	Pool                *pgxpool.Pool
	CheckAuthority      func() error
	Box                 *secrets.Box
	shortSearch         shortPageHints
	searchVersion       string
	dataCredentials     config.DataCredentials
	executionGeneration string
	captureBudget       bool
	selfReturnEndpoint  func(string) string
	attestationIssuer   string
}

func New(pool *pgxpool.Pool, box *secrets.Box, cfg *config.Config) *Store {
	return &Store{requireVerified: cfg.DestinationVerification == "required", Pool: pool, Box: box,
		dataCredentials: cfg.DataCredentials(), searchVersion: cfg.PublicSearchVersion(), executionGeneration: cfg.CutoverGeneration,
		selfReturnEndpoint: cfg.SelfReturnEndpoint, attestationIssuer: hashReturn(string(cfg.DestinationAttestationKey))}
}

func (s *Store) LoadCaptureBudget(ctx context.Context) error {
	return s.Pool.QueryRow(ctx, `SELECT capture_budget_active()`).Scan(&s.captureBudget)
}

func (s *Store) HasCaptureBudget() bool { return s.captureBudget }

func (s *Store) checkExecution(ctx context.Context, query DBTX) error {
	if s.CheckAuthority != nil {
		if err := s.CheckAuthority(); err != nil {
			return err
		}
	}
	if s.executionGeneration == "" {
		return nil
	}
	_, err := db.ExecutionAccess(ctx, query, s.executionGeneration)
	return err
}

func (s *Store) Tx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	if tx, ok := ctx.Value(editTxKey{}).(pgx.Tx); ok {
		return pgx.BeginFunc(ctx, tx, fn)
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func queryAll[T any](ctx context.Context, db DBTX, sql string, args ...any) ([]T, error) {
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByNameLax[T])
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []T{}
	}
	return out, nil
}

func queryOne[T any](ctx context.Context, db DBTX, sql string, args ...any) (*T, error) {
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	v, err := pgx.CollectExactlyOneRow(rows, pgx.RowToAddrOfStructByNameLax[T])
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, mapErr(err)
	}
	return v, nil
}

func mapErr(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if pgErr.Code == "23514" && pgErr.ConstraintName == "publisher_write_window" {
			return ErrPublisherWriteActive
		}
		if pgErr.Code == "23514" && (pgErr.ConstraintName == "capture_budget" || pgErr.ConstraintName == "client_result_budget") {
			return ErrCaptureBudget
		}
		if pgErr.Code == "23514" && (pgErr.ConstraintName == "verification_key_generation" || pgErr.ConstraintName == "effect_generation") {
			return ErrEffectUnavailable
		}
		if pgErr.Code == "23514" && pgErr.ConstraintName == "endpoint_secrets_active_limit" {
			return ErrActiveSecretLimit
		}
		switch pgErr.Code {
		case "23505":
			return ErrConflict
		case "23503":
			return ErrNotFound
		}
	}
	return err
}

func affected(tag pgconn.CommandTag, err error) error {
	if err != nil {
		return mapErr(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

type PageParams struct {
	Cursor string
	Limit  int
}

func (p PageParams) limit() int {
	if p.Limit <= 0 {
		return 50
	}
	if p.Limit > 200 {
		return 200
	}
	return p.Limit
}

func page[T any](rows []T, limit int, id func(T) string) api.Page[T] {
	out := api.Page[T]{Items: rows}
	if len(rows) > limit {
		out.Items = rows[:limit]
		out.HasMore = true
		out.NextCursor = id(out.Items[limit-1])
	}
	if out.Items == nil {
		out.Items = []T{}
	}
	return out
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
