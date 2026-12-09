ALTER TABLE deliveries
    DROP CONSTRAINT deliveries_binding_owner,
    DROP CONSTRAINT automation_delivery_owner,
    ADD CONSTRAINT deliveries_binding_owner CHECK (
        (connector_id IS NULL AND synchronous_action IS DISTINCT FROM 'connector.invoke')
        OR (connector_id IS NOT NULL AND destination_id IS NULL AND max_attempts=1 AND (
            trigger='synchronous' AND synchronous_action IS NOT DISTINCT FROM 'connector.invoke'
            OR trigger='workflow' AND synchronous_action IS NULL))),
    ADD CONSTRAINT automation_delivery_owner CHECK (
        (trigger IN ('gateway','workflow'))=(automation_generation IS NOT NULL) AND
        (trigger NOT IN ('gateway','workflow') OR (destination_version IS NOT NULL AND route_id IS NULL
            AND replay_id IS NULL AND source_delivery_id IS NULL AND (connector_id IS NULL OR trigger='workflow'))));

CREATE INDEX workflow_connector_ready ON deliveries(next_attempt_at,id)
WHERE trigger='workflow' AND connector_id IS NOT NULL AND status='pending';

ALTER TABLE workflow_steps
    ADD COLUMN publication_id uuid,
    ADD UNIQUE(workspace_id,publication_id),
    ADD CHECK (num_nonnulls(delivery_id,child_id,publication_id)<=1),
    DROP CONSTRAINT workflow_steps_status_check,
    ADD CONSTRAINT workflow_steps_status_check CHECK (status IN
        ('pending','waiting','blocked','running','succeeded','skipped','failed','cancelled','held','evidence_unavailable','destination_unavailable','action_denied'));
