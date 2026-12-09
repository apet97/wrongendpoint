package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var ErrTransmissionBudget = errors.New("workspace transmission budget exhausted")

// Claims serialize on both the destination and the workspace. A held
// transmission occupies no slot when its lease has expired, but any physical
// charge remains durable through retries, holds and reconciliation.
func workspaceClaimSlots(ctx context.Context, tx pgx.Tx, ws string) (int, error) {
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(762451,hashtext($1))`, ws).Scan(&locked); err != nil || !locked {
		return 0, err
	}
	var slots int
	err := tx.QueryRow(ctx, `SELECT greatest(0,w.outbound_slots -
		(SELECT count(*) FROM delivery_attempts a WHERE a.workspace_id=w.id AND a.status IN ('running','lost') AND a.lease_expires_at>now()) -
		(SELECT count(*) FROM delivery_attempts a JOIN deliveries d ON d.id=a.delivery_id WHERE a.workspace_id=w.id AND a.status IN ('running','lost')
			AND a.lease_expires_at IS NULL AND d.status='running' AND d.lease_expires_at>now()))::int
		FROM workspaces w WHERE id=$1`, ws).Scan(&slots)
	return slots, err
}

const chargeWorkspaceTransmissionSQL = `INSERT INTO workspace_transmission_budget AS b(workspace_id,minute,transmissions)
		VALUES ($1,date_bin('1 minute',clock_timestamp(),TIMESTAMPTZ '2000-01-01 00:00:00Z'),1)
		ON CONFLICT(workspace_id) DO UPDATE SET minute=greatest(b.minute,EXCLUDED.minute),
			transmissions=CASE WHEN b.minute<EXCLUDED.minute THEN 1 ELSE b.transmissions+1 END
		WHERE b.minute<EXCLUDED.minute OR b.transmissions<(SELECT outbound_per_minute FROM workspaces WHERE id=$1)`

func chargeWorkspaceTransmission(ctx context.Context, tx pgx.Tx, ws string) error {
	tag, err := tx.Exec(ctx, chargeWorkspaceTransmissionSQL, ws)
	if err != nil {
		return err
	}
	return checkWorkspaceTransmissionCharge(tag)
}

func checkWorkspaceTransmissionCharge(tag pgconn.CommandTag) error {
	if tag.RowsAffected() != 1 {
		return ErrTransmissionBudget
	}
	return nil
}
