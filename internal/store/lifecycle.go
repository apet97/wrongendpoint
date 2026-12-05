package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apet97/wrongendpoint/internal/ids"
)

// janitorLockKey serializes cleanup across processes.
const janitorLockKey int64 = 0x57454a616e69746f // "WEJanito"

// WithJanitorLock runs fn while holding the cleanup advisory lock. It returns false when
// another process holds the lock.
func (s *Store) WithJanitorLock(ctx context.Context, fn func(ctx context.Context) error) (bool, error) {
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, janitorLockKey).Scan(&locked); err != nil || !locked {
		return false, err
	}
	defer conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, janitorLockKey) //nolint:errcheck
	return true, fn(ctx)
}

// RetentionTarget is a workspace or an endpoint override with its effective retention.
type RetentionTarget struct {
	WorkspaceID   string
	EndpointID    *string
	RetentionDays int
}

// RetentionTargets lists every workspace and every endpoint whose retention is shorter
// than its workspace's.
func (s *Store) RetentionTargets(ctx context.Context) ([]RetentionTarget, error) {
	return queryAll[RetentionTarget](ctx, s.Pool, `SELECT id AS workspace_id, NULL::uuid AS endpoint_id, retention_days FROM workspaces
		UNION ALL
		SELECT e.workspace_id, e.id, e.retention_days FROM endpoints e JOIN workspaces w ON w.id = e.workspace_id
		WHERE e.retention_days IS NOT NULL AND e.retention_days < w.retention_days`)
}

// DeleteExpiredEvents removes one batch of events older than cutoff for a retention
// target. Events with a pending or running delivery are never removed: the delivery
// engine still needs their bytes. Deliveries and attempts of removed events cascade.
func (s *Store) DeleteExpiredEvents(ctx context.Context, t RetentionTarget, cutoff time.Time, batch int) (deleted int, bytes int64, err error) {
	bound := ids.FromTime(cutoff)
	err = s.Tx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT ev.id::text FROM events ev
			WHERE ev.workspace_id = $1 AND ev.id < $2 AND ($3::uuid IS NULL OR ev.endpoint_id = $3)
			AND NOT EXISTS (SELECT 1 FROM deliveries d WHERE d.event_id = ev.id AND d.status IN ('pending', 'running'))
			ORDER BY ev.id LIMIT $4 FOR UPDATE OF ev SKIP LOCKED`, t.WorkspaceID, bound, t.EndpointID, batch)
		if err != nil {
			return err
		}
		victims, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(victims) == 0 {
			return err
		}
		deleted, bytes, err = deleteEventsWithoutOpenDeliveries(ctx, tx, t.WorkspaceID, victims)
		return err
	})
	return deleted, bytes, err
}

// deleteEventsWithoutOpenDeliveries deletes events that the caller has locked FOR UPDATE
// in tx, unless a delivery of the event is pending or running.
//
// The check must run in a statement that starts after the locks were taken. A statement
// sees the data committed when it started. A check in the same statement as the lock can
// therefore miss an operator retry or a replay that committed in between, and the cascade
// would delete that open delivery. RetryDelivery and the foreign key check of a new
// delivery lock the event FOR KEY SHARE, which conflicts with FOR UPDATE: they commit
// before the locks here were granted (and this statement sees them), or they wait until
// this transaction ends (and then find no event).
func deleteEventsWithoutOpenDeliveries(ctx context.Context, tx pgx.Tx, ws string, eventIDs []string) (deleted int, bytes int64, err error) {
	err = tx.QueryRow(ctx, `WITH del AS (
			DELETE FROM events ev WHERE ev.workspace_id = $1 AND ev.id = ANY($2::uuid[])
			AND NOT EXISTS (SELECT 1 FROM deliveries d WHERE d.event_id = ev.id AND d.status IN ('pending', 'running'))
			RETURNING ev.body_size)
		SELECT count(*)::int, coalesce(sum(body_size), 0)::bigint FROM del`, ws, eventIDs).Scan(&deleted, &bytes)
	return deleted, bytes, err
}

// CleanupCounts reports what a housekeeping pass removed.
type CleanupCounts struct {
	Sessions, Invitations, IdempotencyKeys, TestRuns, AuditEntries, DemoWorkspaces, DemoUsers int64
}

// Housekeeping removes expired sessions, stale invitations, old idempotency keys, old
// test runs and audit entries past their retention, and expired demo workspaces.
func (s *Store) Housekeeping(ctx context.Context, auditRetention, testRunRetention time.Duration) (CleanupCounts, error) {
	var c CleanupCounts
	run := func(dst *int64, sql string, args ...any) error {
		tag, err := s.Pool.Exec(ctx, sql, args...)
		*dst = tag.RowsAffected()
		return err
	}
	steps := []func() error{
		func() error { return run(&c.Sessions, `DELETE FROM sessions WHERE expires_at < now()`) },
		func() error {
			return run(&c.Invitations, `DELETE FROM invitations WHERE expires_at < now() - interval '30 days'`)
		},
		func() error {
			return run(&c.IdempotencyKeys, `DELETE FROM idempotency_keys WHERE created_at < now() - interval '24 hours'`)
		},
		func() error {
			return run(&c.TestRuns, `DELETE FROM test_runs WHERE created_at < now() - $1::interval`, testRunRetention.String())
		},
		func() error {
			return run(&c.AuditEntries, `DELETE FROM audit_log WHERE created_at < now() - $1::interval`, auditRetention.String())
		},
		func() error {
			return run(&c.DemoWorkspaces, `DELETE FROM workspaces WHERE is_demo AND expires_at < now()`)
		},
		func() error {
			return run(&c.DemoUsers, `DELETE FROM users u WHERE u.is_demo AND u.created_at < now() - interval '10 minutes'
				AND NOT EXISTS (SELECT 1 FROM memberships m WHERE m.user_id = u.id)`)
		},
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return c, err
		}
	}
	return c, nil
}

// StaleUsageWorkspaces returns workspaces whose usage counters were not reconciled recently.
func (s *Store) StaleUsageWorkspaces(ctx context.Context, olderThan time.Duration, limit int) ([]string, error) {
	rows, err := s.Pool.Query(ctx, `SELECT workspace_id::text FROM workspace_usage
		WHERE reconciled_at IS NULL OR reconciled_at < now() - $1::interval ORDER BY reconciled_at NULLS FIRST LIMIT $2`, olderThan.String(), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
