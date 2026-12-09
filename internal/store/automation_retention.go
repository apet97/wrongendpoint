package store

import (
	"context"

	"github.com/jackc/pgx/v5"
)

func (s *Store) cleanAutomation(ctx context.Context) error {
	if err := s.ExpirePendingAutomation(ctx); err != nil {
		return err
	}
	for _, sql := range []string{
		`DELETE FROM gateway_dedup WHERE expires_at<=clock_timestamp()`,
		`DELETE FROM gateway_dispositions m WHERE at<=clock_timestamp()-interval '24 hours'
			AND NOT (m.disposition='admitted' AND (
				EXISTS(SELECT FROM gateway_groups g WHERE (g.workspace_id,g.id)=(m.workspace_id,m.delivery_id) AND g.closed_at IS NULL)
				OR EXISTS(SELECT FROM deliveries d WHERE (d.workspace_id,d.id)=(m.workspace_id,m.delivery_id)
					AND d.trigger='gateway' AND d.status IN ('pending','running'))))`,
		`DELETE FROM gateway_groups WHERE closed_at<=clock_timestamp()-interval '24 hours'
			AND NOT EXISTS (SELECT FROM deliveries d WHERE (d.workspace_id,d.id)=(gateway_groups.workspace_id,gateway_groups.id)
			AND d.status IN ('pending','running','held'))`,
		`DELETE FROM deliveries d WHERE d.trigger IN ('gateway','workflow') AND d.completed_at<=clock_timestamp()-interval '24 hours'
			AND NOT EXISTS (SELECT FROM workflow_steps st WHERE (st.workspace_id,st.delivery_id)=(d.workspace_id,d.id) AND st.status='running')`,
		`UPDATE workflow_runs SET input=NULL WHERE input IS NOT NULL AND created_at<=clock_timestamp()-interval '24 hours'`,
		`DELETE FROM workflow_capture_starts c WHERE c.consumed_at<=clock_timestamp()-interval '24 hours' AND NOT EXISTS (
			SELECT FROM workflow_runs r WHERE (r.workspace_id,r.id)=(c.workspace_id,c.run_id) AND (r.completed_at IS NULL OR r.completed_at>clock_timestamp()-interval '24 hours'))`,
		`DELETE FROM workflow_runs WHERE parent_id IS NULL AND completed_at<=clock_timestamp()-interval '7 days'`,
	} {
		if _, err := s.Pool.Exec(ctx, sql); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ExpirePendingAutomation(ctx context.Context) error {
	return s.Tx(ctx, func(tx pgx.Tx) error {
		if err := s.checkExecution(ctx, tx); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `WITH expired AS (
			SELECT id FROM deliveries WHERE status='pending' AND trigger IN ('gateway','workflow')
			AND deadline_at<=clock_timestamp() ORDER BY deadline_at,id LIMIT 256 FOR NO KEY UPDATE SKIP LOCKED
		) UPDATE deliveries d SET status='dead',completed_at=clock_timestamp(),updated_at=clock_timestamp(),
			last_error_kind='delivery_expired',body_override=NULL FROM expired e WHERE d.id=e.id`)
		return err
	})
}
