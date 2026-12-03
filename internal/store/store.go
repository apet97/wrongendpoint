// Package store contains every SQL statement of the application.
//
// Workspace isolation rule: every method that reads or writes tenant data takes the
// workspace identifier as an explicit argument and includes it in the WHERE clause, even
// when a globally unique identifier would be sufficient to find the row.
package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wrongendpoint/wrongendpoint/internal/secrets"
	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

// ErrNotFound is returned when a row does not exist in the caller's workspace.
var ErrNotFound = errors.New("not found")

// ErrConflict is returned when a uniqueness rule is violated.
var ErrConflict = errors.New("conflict")

// DBTX is satisfied by *pgxpool.Pool and pgx.Tx.
type DBTX interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}

// Store provides data access.
type Store struct {
	Pool *pgxpool.Pool
	Box  *secrets.Box
}

// New returns a store bound to a pool.
func New(pool *pgxpool.Pool, box *secrets.Box) *Store {
	return &Store{Pool: pool, Box: box}
}

// Tx runs fn inside a transaction.
func (s *Store) Tx(ctx context.Context, fn func(tx pgx.Tx) error) error {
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

// mapErr converts constraint violations to sentinel errors.
func mapErr(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505":
			return ErrConflict
		case "23503":
			return ErrNotFound // a referenced row does not exist (or was removed concurrently)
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

// PageParams are the common cursor pagination inputs.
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

// page converts limit+1 fetched rows into a page.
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

// nullable converts "" to nil for nullable uuid/text parameters.
func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
