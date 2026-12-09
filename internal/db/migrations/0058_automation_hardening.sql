ALTER TABLE workflow_capture_starts ADD COLUMN initiator_user_id uuid;

UPDATE workflow_capture_starts c SET initiator_user_id =
    CASE c.initiator_kind WHEN 'user' THEN c.initiator_id ELSE
        (SELECT t.user_id FROM api_tokens t WHERE (t.workspace_id,t.id)=(c.workspace_id,c.initiator_id))
    END
WHERE c.eligibility='internal';

ALTER TABLE gateway_groups ADD COLUMN flush_after timestamptz;

ALTER TABLE deliveries ADD COLUMN ordered_cancel_requested boolean NOT NULL DEFAULT false,
    DROP CONSTRAINT deliveries_status_check,
    ADD CONSTRAINT deliveries_status_check CHECK (
        status IN ('pending','running','succeeded','dead','cancelled') OR
        (status='held' AND (trigger IN ('effect','synchronous','publish','tunnel','gateway','workflow') OR gateway_partition IS NOT NULL))
    );

CREATE INDEX automation_pending_deadline ON deliveries(deadline_at,id)
WHERE status='pending' AND trigger IN ('gateway','workflow');

ALTER TABLE delivery_upgrade_holds ADD COLUMN gateway_route_id uuid,
    ADD COLUMN gateway_destination_id uuid,
    ADD COLUMN gateway_partition text,
    ADD COLUMN gateway_seq bigint;

CREATE INDEX held_gateway_partition ON delivery_upgrade_holds
    (gateway_destination_id,gateway_route_id,gateway_partition,gateway_seq)
WHERE settled_at IS NULL AND gateway_partition IS NOT NULL;

-- Expire payloads normally. Preserve only the unresolved partition and
-- attempt identity when a source or endpoint cascade removes a delivery.
CREATE FUNCTION preserve_ordered_partition() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE reserved uuid;
BEGIN
    IF NOT EXISTS (SELECT FROM workspaces WHERE id=OLD.workspace_id) THEN RETURN OLD; END IF;
    SELECT id INTO reserved FROM delivery_attempts WHERE delivery_id=OLD.id AND attempt=OLD.attempt_count
      AND transmission_reserved_at IS NOT NULL;
    IF reserved IS NOT NULL AND OLD.status IN ('held','running') THEN
        INSERT INTO delivery_upgrade_holds(workspace_id,delivery_id,generation,purged_at,transmission_id,capture_start_id,
            gateway_route_id,gateway_destination_id,gateway_partition,gateway_seq)
        SELECT OLD.workspace_id,OLD.id,coalesce(generation,bootstrap_generation),clock_timestamp(),reserved,OLD.event_id,
            OLD.gateway_route_id,OLD.destination_id,OLD.gateway_partition,OLD.gateway_seq
        FROM execution_cutover ON CONFLICT(delivery_id) DO UPDATE SET
            gateway_route_id=EXCLUDED.gateway_route_id,gateway_destination_id=EXCLUDED.gateway_destination_id,
            gateway_partition=EXCLUDED.gateway_partition,gateway_seq=EXCLUDED.gateway_seq,
            purged_at=EXCLUDED.purged_at,transmission_id=EXCLUDED.transmission_id;
    ELSE
        UPDATE delivery_upgrade_holds SET gateway_route_id=OLD.gateway_route_id,gateway_destination_id=OLD.destination_id,
            gateway_partition=OLD.gateway_partition,gateway_seq=OLD.gateway_seq WHERE delivery_id=OLD.id AND settled_at IS NULL;
    END IF;
    RETURN OLD;
END
$$;

CREATE TRIGGER retain_ordered_partition BEFORE DELETE ON deliveries
FOR EACH ROW WHEN (OLD.gateway_partition IS NOT NULL) EXECUTE FUNCTION preserve_ordered_partition();

ALTER TABLE workflow_steps DROP CONSTRAINT workflow_steps_status_check,
    ADD CONSTRAINT workflow_steps_status_check CHECK (status IN
        ('pending','waiting','blocked','running','succeeded','skipped','failed','cancelled','held','evidence_unavailable','destination_unavailable'));
