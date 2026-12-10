package store

import (
	"context"
	"github.com/apet97/wrongendpoint/internal/db"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apet97/wrongendpoint/internal/ids"
)

const janitorLockKey int64 = 0x57454a616e69746f
const janitorLockClass int32 = 0x57454a4e

// Use the namespace of the visible application tables, including when callers
// use different search paths to reach them. Empty schemas have no tables yet.
const maintenanceNamespace = `COALESCE(
 (SELECT relnamespace FROM pg_catalog.pg_class WHERE oid=to_regclass('workspaces')),
 current_schema()::regnamespace::oid
)::int`

func (s *Store) WithJanitorLock(ctx context.Context, fn func(ctx context.Context) error) (bool, error) {
	// The advisory lock owns its session for the whole pass. The cleanup
	// queries and transactions still need the application pool.
	conn, err := db.ConnectDedicated(ctx, s.Pool)
	if err != nil {
		return false, err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()
	var locked bool
	// Older replicas take this key exclusively. A shared lock preserves
	// exclusion during an upgrade while allowing independent schemas to proceed.
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock_shared($1)", janitorLockKey).Scan(&locked); err != nil || !locked {
		return false, err
	}
	const acquire = `SELECT pg_try_advisory_lock($1, ns)
		FROM (SELECT ` + maintenanceNamespace + ` AS ns) resource`
	if err := conn.QueryRow(ctx, acquire, janitorLockClass).Scan(&locked); err != nil || !locked {
		return false, err
	}
	return true, fn(ctx)
}

type RetentionTarget struct {
	WorkspaceID   string
	EndpointID    *string
	RetentionDays int
}

func (s *Store) RetentionTargets(ctx context.Context) ([]RetentionTarget, error) {
	return queryAll[RetentionTarget](ctx, s.Pool, `SELECT id AS workspace_id, NULL::uuid AS endpoint_id, retention_days FROM workspaces
		UNION ALL
		SELECT e.workspace_id, e.id, e.retention_days FROM endpoints e JOIN workspaces w ON w.id = e.workspace_id
		WHERE e.retention_days IS NOT NULL AND e.retention_days < w.retention_days`)
}

func (s *Store) DeleteExpiredEvents(ctx context.Context, t RetentionTarget, cutoff time.Time, batch int) (deleted int, bytes int64, err error) {
	bound := ids.FromTime(cutoff)
	err = s.Tx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT ev.id::text FROM events ev
			WHERE ev.workspace_id = $1 AND ev.id < $2 AND ($3::uuid IS NULL OR ev.endpoint_id = $3)
			AND NOT EXISTS (
            SELECT FROM deliveries d WHERE d.workspace_id=ev.workspace_id AND d.event_id=ev.id AND d.status IN ('pending','running')
            AND NOT EXISTS (SELECT FROM delivery_upgrade_holds h WHERE (h.workspace_id,h.delivery_id)=(d.workspace_id,d.id) AND h.settled_at IS NULL)
            AND NOT (d.status='pending' AND d.sequence_replay_item IS NOT NULL))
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

func deleteEventsWithoutOpenDeliveries(ctx context.Context, tx pgx.Tx, ws string, eventIDs []string) (deleted int, bytes int64, err error) {
	// Lock deliveries before deciding which captures can be removed. Retry
	// and hold settlement take the same row lock.
	if _, err := tx.Exec(ctx, `SELECT id FROM deliveries WHERE workspace_id=$1 AND event_id=ANY($2::uuid[])
		ORDER BY id FOR NO KEY UPDATE`, ws, eventIDs); err != nil {
		return 0, 0, err
	}
	if _, err := tx.Exec(ctx, `UPDATE deliveries d SET status='dead',completed_at=clock_timestamp(),updated_at=clock_timestamp(),
		last_error_kind='evidence_unavailable' WHERE d.workspace_id=$1 AND d.event_id=ANY($2::uuid[]) AND d.status='pending'
		AND d.sequence_replay_item IS NOT NULL`, ws, eventIDs); err != nil {
		return 0, 0, err
	}
	rows, err := tx.Query(ctx, `SELECT ev.id::text FROM events ev
		WHERE ev.workspace_id=$1 AND ev.id=ANY($2::uuid[]) AND NOT EXISTS (
            SELECT FROM deliveries d WHERE d.workspace_id=ev.workspace_id AND d.event_id=ev.id AND d.status IN ('pending','running')
            AND NOT EXISTS (SELECT FROM delivery_upgrade_holds h WHERE (h.workspace_id,h.delivery_id)=(d.workspace_id,d.id) AND h.settled_at IS NULL))`, ws, eventIDs)
	if err != nil {
		return 0, 0, err
	}
	eventIDs, err = pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(eventIDs) == 0 {
		return 0, 0, err
	}
	err = tx.QueryRow(ctx, `WITH del AS (
			DELETE FROM events ev WHERE ev.workspace_id = $1 AND ev.id = ANY($2::uuid[])
			AND NOT EXISTS (
            SELECT FROM deliveries d WHERE d.workspace_id=ev.workspace_id AND d.event_id=ev.id AND d.status IN ('pending','running')
            AND NOT EXISTS (SELECT FROM delivery_upgrade_holds h WHERE (h.workspace_id,h.delivery_id)=(d.workspace_id,d.id) AND h.settled_at IS NULL))
			RETURNING ev.body_size::bigint+ev.exchange_bytes AS storage_size)
		SELECT count(*)::int, coalesce(sum(storage_size), 0)::bigint FROM del`, ws, eventIDs).Scan(&deleted, &bytes)
	return deleted, bytes, err
}

type CleanupCounts struct {
	Sessions, Invitations, IdempotencyKeys, TestRuns, AuditEntries, DemoWorkspaces, DemoUsers int64
}

func (s *Store) Housekeeping(ctx context.Context, auditRetention, testRunRetention time.Duration) (CleanupCounts, error) {
	var c CleanupCounts
	run := func(dst *int64, sql string, args ...any) error {
		tag, err := s.Pool.Exec(ctx, sql, args...)
		*dst = tag.RowsAffected()
		return err
	}
	steps := []func() error{
		func() error { return s.cleanAutomation(ctx) },
		func() error { return s.cleanMonitoring(ctx) },
		func() error { return s.ExpireSequences(ctx) },
		func() error {
			_, err := s.Pool.Exec(ctx, `DELETE FROM delivery_upgrade_holds WHERE settled_at<=clock_timestamp()-interval '24 hours'`)
			return err
		},
		func() error {
			_, err := s.Pool.Exec(ctx, `UPDATE client_runs SET result_ciphertext=NULL,retained_bytes=0
				WHERE retained_bytes>0 AND result_expires_at<=clock_timestamp()`)
			return err
		},
		func() error {
			_, err := s.Pool.Exec(ctx, `UPDATE proxy_exchanges SET evidence=NULL,retained_bytes=0,client_outcome=NULL
				WHERE retained_bytes>0 AND expires_at<=clock_timestamp()`)
			return err
		},
		func() error {
			_, err := s.Pool.Exec(ctx, `DELETE FROM capture_observations WHERE observed_at<=clock_timestamp()-interval '30 days'`)
			return err
		},
		func() error {
			_, err := s.Pool.Exec(ctx, `DELETE FROM performance_runs r WHERE r.completed_at<=clock_timestamp()-interval '14 days'
				AND NOT EXISTS (SELECT FROM performance_samples p JOIN deliveries d ON (d.workspace_id,d.id)=(p.workspace_id,p.last_effect_id)
				  WHERE (p.workspace_id,p.run_id)=(r.workspace_id,r.id)
				    AND (d.completed_at IS NULL OR d.completed_at>clock_timestamp()-interval '14 days'))`)
			return err
		},
		func() error {
			_, err := s.Pool.Exec(ctx, `DELETE FROM customer_contract_observations WHERE observed_at<=clock_timestamp()-interval '30 days'`)
			return err
		},
		func() error {
			_, err := s.Pool.Exec(ctx, `DELETE FROM capture_shares WHERE expires_at<=clock_timestamp()`)
			return err
		},
		func() error {
			_, err := s.Pool.Exec(ctx, `UPDATE delivery_attempts SET protected_response_status=NULL
				WHERE protected_response_status IS NOT NULL AND finished_at<=clock_timestamp()-interval '24 hours'`)
			return err
		},
		func() error {
			if _, err := s.Pool.Exec(ctx, `DELETE FROM self_return_envelopes WHERE expires_at<=clock_timestamp()`); err != nil {
				return err
			}
			_, err := s.Pool.Exec(ctx, `DELETE FROM execution_roots r WHERE NOT EXISTS(SELECT FROM events e
				WHERE e.workspace_id=r.workspace_id AND (e.id=r.root_event_id OR e.execution_root_id=r.root_event_id))
				AND NOT EXISTS(SELECT FROM workflow_capture_starts c LEFT JOIN workflow_runs wr ON (wr.workspace_id,wr.id)=(c.workspace_id,c.run_id)
					WHERE c.workspace_id=r.workspace_id AND c.event_id=r.root_event_id AND (c.consumed_at IS NULL OR (wr.id IS NOT NULL AND wr.completed_at IS NULL)))
				AND NOT EXISTS(SELECT FROM gateway_dispositions m JOIN deliveries d ON (d.workspace_id,d.id)=(m.workspace_id,m.delivery_id)
					WHERE m.workspace_id=r.workspace_id AND m.event_id=r.root_event_id AND m.disposition='admitted'
					AND d.trigger='gateway' AND d.status IN ('pending','running','held'))`)
			return err
		},
		func() error {
			_, err := s.Pool.Exec(ctx, `DELETE FROM oidc_logins WHERE expires_at<=clock_timestamp()`)
			return err
		},
		func() error {
			_, err := s.Pool.Exec(ctx, `DELETE FROM action_approvals WHERE expires_at<=now()`)
			return err
		},
		func() error { return run(&c.Sessions, `DELETE FROM sessions WHERE expires_at < now()`) },
		func() error {
			return run(&c.Invitations, `DELETE FROM invitations WHERE expires_at < now() - interval '30 days'`)
		},
		func() error {
			return s.Tx(ctx, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `UPDATE deliveries SET status='held',effect_retry_until=NULL,updated_at=clock_timestamp()
					WHERE trigger='effect' AND status='pending' AND effect_retry_until IS NOT NULL
					AND (effect_retry_until<=clock_timestamp() OR deadline_at<=clock_timestamp())`); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE deliveries SET status='dead',completed_at=clock_timestamp(),updated_at=clock_timestamp()
					WHERE trigger='effect' AND status='pending' AND deadline_at<=clock_timestamp()`); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE deliveries SET status='cancelled',completed_at=clock_timestamp(),updated_at=clock_timestamp()
					WHERE trigger IN ('publish','tunnel') AND status='pending' AND deadline_at<=clock_timestamp();
					UPDATE publications SET payload_ciphertext=NULL WHERE payload_ciphertext IS NOT NULL AND created_at<=clock_timestamp()-interval '24 hours';
					DELETE FROM publisher_signing_keys k WHERE active_until<=clock_timestamp() AND NOT EXISTS (
						SELECT FROM deliveries d JOIN delivery_attempts a ON (a.workspace_id,a.delivery_id)=(d.workspace_id,d.id)
						WHERE (d.workspace_id,d.publisher_id,d.subscription_id)=(k.workspace_id,k.publisher_id,k.subscription_id)
						AND k.id=ANY(a.publisher_key_ids) AND a.publisher_write_until>clock_timestamp());
					DELETE FROM publications p WHERE p.created_at<clock_timestamp()-interval '30 days'
						AND NOT EXISTS (SELECT FROM deliveries d WHERE (d.workspace_id,d.publisher_id,d.publication_id)=(p.workspace_id,p.publisher_id,p.id)
							AND (d.completed_at IS NULL OR d.completed_at>=clock_timestamp()-interval '24 hours'));
					DELETE FROM deliveries WHERE trigger='tunnel' AND completed_at<clock_timestamp()-interval '30 days';
					DELETE FROM publisher_subscriptions s WHERE s.revoked_at<clock_timestamp()-interval '30 days' AND NOT EXISTS(
						SELECT FROM deliveries d WHERE (d.workspace_id,d.publisher_id,d.subscription_id)=(s.workspace_id,s.publisher_id,s.id))`); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE idempotency_keys SET response=NULL WHERE (replay_id IS NOT NULL OR effect_id IS NOT NULL OR capture_event_id IS NOT NULL)
					AND response IS NOT NULL AND finished_at < now() - interval '24 hours'`); err != nil {
					return err
				}
				tag, err := tx.Exec(ctx, `DELETE FROM idempotency_keys k WHERE actor <> '`+searchRepairActor+`'
					AND created_at < now() - interval '24 hours'
					AND coalesce(finished_at, created_at) < now() - interval '24 hours'
					AND (awaiting_approval_until IS NULL OR awaiting_approval_until<=now())
                    AND NOT EXISTS (SELECT FROM delivery_upgrade_holds h WHERE h.workspace_id=k.workspace_id
                        AND (h.capture_start_id=k.capture_event_id OR h.replay_id=k.replay_id))
                    AND (capture_event_id IS NULL OR NOT EXISTS (
                        SELECT FROM events e JOIN deliveries d ON (d.workspace_id,d.event_id)=(e.workspace_id,e.id)
                        WHERE e.workspace_id=k.workspace_id AND (e.id=k.capture_event_id OR e.execution_root_id=k.capture_event_id)
                          AND (d.completed_at IS NULL OR d.completed_at>=now()-interval '24 hours')))
                    AND (effect_id IS NULL OR NOT EXISTS (SELECT FROM deliveries e WHERE (e.workspace_id,e.id)=(k.workspace_id,k.effect_id) AND
						  (e.completed_at IS NULL OR e.completed_at >= now()-interval '24 hours')))
					AND NOT EXISTS (SELECT FROM proxy_exchanges x WHERE (x.workspace_id,x.id)=(k.workspace_id,k.effect_id)
						AND x.parent_id IS NULL AND (x.client_confirmed_at IS NULL OR x.client_confirmed_at>=now()-interval '24 hours'))
					AND (replay_id IS NULL OR NOT EXISTS (
						SELECT 1 FROM deliveries d WHERE d.workspace_id=k.workspace_id AND d.replay_id=k.replay_id
						  AND (d.completed_at IS NULL OR d.completed_at >= now() - interval '24 hours')))`)
				c.IdempotencyKeys = tag.RowsAffected()
				if err != nil {
					return err
				}
				_, err = tx.Exec(ctx, `DELETE FROM deliveries e WHERE trigger IN ('effect','synchronous') AND completed_at<now()-interval '24 hours'
				  AND (e.synchronous_action IS NULL OR e.synchronous_action NOT IN ('http_client.run','proxy.forward','proxy.mirror','performance.run') OR e.completed_at<now()-interval '30 days')
				  AND NOT EXISTS (SELECT FROM idempotency_keys k WHERE (k.workspace_id,k.effect_id)=(e.workspace_id,e.id))`)
				return err
			})
		},
		func() error {
			// Keep revoked enrollment nonces until the original proof expires.
			// A retained invocation also owns its binding through the foreign key.
			_, err := s.Pool.Exec(ctx, `DELETE FROM connector_bindings b
				WHERE b.expires_at<now()-interval '24 hours'
				AND NOT EXISTS(SELECT FROM deliveries d WHERE (d.workspace_id,d.connector_id)=(b.workspace_id,b.id))`)
			return err
		},
		func() error {
			_, err := s.Pool.Exec(ctx, `DELETE FROM execution_approvals a WHERE a.expires_at<=clock_timestamp()
                AND NOT EXISTS(SELECT FROM events e WHERE (e.workspace_id,e.execution_approval)=(a.workspace_id,a.id))
                AND NOT EXISTS(SELECT FROM deliveries d WHERE (d.workspace_id,d.execution_approval)=(a.workspace_id,a.id))`)
			return err
		},
		func() error {
			_, err := s.Pool.Exec(ctx, `DELETE FROM mock_environments WHERE suite_expires_at<=clock_timestamp()`)
			return err
		},
		func() error { return s.CleanTestMatrices(ctx) },
		func() error {
			return run(&c.TestRuns, `DELETE FROM test_runs WHERE created_at < now() - $1::interval`, testRunRetention.String())
		},
		func() error {
			return run(&c.AuditEntries, `DELETE FROM audit_log WHERE created_at < now() - $1::interval`, auditRetention.String())
		},
		func() error {
			_, err := s.Pool.Exec(ctx, `DELETE FROM installation_audit WHERE action NOT LIKE 'cutover.%' AND created_at < now() - interval '1 year'`)
			return err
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

func (s *Store) StaleUsageWorkspaces(ctx context.Context, olderThan time.Duration, limit int) ([]string, error) {
	rows, err := s.Pool.Query(ctx, `SELECT workspace_id::text FROM workspace_usage
		WHERE reconciled_at IS NULL OR reconciled_at < now() - $1::interval ORDER BY reconciled_at NULLS FIRST LIMIT $2`, olderThan.String(), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
