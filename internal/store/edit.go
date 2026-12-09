package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

type editTxKey struct{}

func (s *Store) DB(ctx context.Context) DBTX {
	if tx, ok := ctx.Value(editTxKey{}).(pgx.Tx); ok {
		return tx
	}
	return s.Pool
}

func (s *Store) LockedEdit(ctx context.Context, table, ws, id, parent string, apply func(context.Context) error) error {
	var where string
	args := []any{ws, id}
	switch table {
	case "workspaces":
		where = "id=$1"
		args = args[:1]
	case "mock_rules":
		where = "workspace_id=$1 AND id=$2 AND mock_id=$3"
		args = append(args, parent)
	case "alert_rules", "destinations", "endpoints", "routes", "mocks", "test_cases", "projects":
		where = "workspace_id=$1 AND id=$2"
	default:
		return fmt.Errorf("unknown editable resource %q", table)
	}
	return s.Tx(ctx, func(tx pgx.Tx) error {
		var exists int
		if table == "alert_rules" {
			if err := lockMonitorAlertEdits(ctx, tx, ws); err != nil {
				return err
			}
		}
		if table == "mock_rules" {
			if err := tx.QueryRow(ctx, `SELECT 1 FROM mocks WHERE workspace_id=$1 AND id=$2 FOR NO KEY UPDATE`, ws, parent).Scan(&exists); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrNotFound
				}
				return err
			}
		}
		err := tx.QueryRow(ctx, `SELECT 1 FROM `+pgx.Identifier{table}.Sanitize()+` WHERE `+where+` FOR UPDATE`, args...).Scan(&exists)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return apply(context.WithValue(ctx, editTxKey{}, tx))
	})
}

// Atomic supplies the same transaction to every store call in a business operation.
func (s *Store) Atomic(ctx context.Context, apply func(context.Context) error) error {
	return s.Tx(ctx, func(tx pgx.Tx) error { return apply(context.WithValue(ctx, editTxKey{}, tx)) })
}

type changes struct {
	fields []string
	args   []any
}

func (c *changes) set(present bool, column string, value any) {
	if present {
		c.args = append(c.args, value)
		c.fields = append(c.fields, fmt.Sprintf("%s=$%d", pgx.Identifier{column}.Sanitize(), len(c.args)))
	}
}
func (c *changes) update(ctx context.Context, db DBTX, table, ws, id string) error {
	tx, ok := db.(pgx.Tx)
	if !ok {
		return errors.New("resource edit requires a row-locking transaction")
	}
	if table != "projects" {
		c.fields = append(c.fields, "updated_at=clock_timestamp()")
	}
	c.args = append(c.args, id)
	where := fmt.Sprintf("id=$%d", len(c.args))
	if table != "workspaces" {
		c.args = append(c.args, ws)
		where += fmt.Sprintf(" AND workspace_id=$%d", len(c.args))
	}
	return affected(tx.Exec(ctx, `UPDATE `+pgx.Identifier{table}.Sanitize()+` SET `+strings.Join(c.fields, ",")+` WHERE `+where, c.args...))
}
