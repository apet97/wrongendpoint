package store

import "context"

func (s *Store) cleanAutomation(ctx context.Context) error {
	for _, sql := range []string{
		`DELETE FROM gateway_dedup WHERE expires_at<=clock_timestamp()`,
		`DELETE FROM gateway_dispositions WHERE at<=clock_timestamp()-interval '24 hours'`,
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
