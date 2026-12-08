-- PostgreSQL names the two multi-column checks from migration 27.
-- Resolve those inherited names before adding the revised constraints.
DO $$
DECLARE check_name name;
BEGIN
    SELECT conname INTO STRICT check_name FROM pg_constraint
        WHERE conrelid='deliveries'::regclass AND contype='c'
          AND pg_get_constraintdef(oid) LIKE '%status%held%';
    EXECUTE format('ALTER TABLE deliveries DROP CONSTRAINT %I',check_name);
    SELECT conname INTO STRICT check_name FROM pg_constraint
        WHERE conrelid='deliveries'::regclass AND contype='c'
          AND pg_get_constraintdef(oid) LIKE '%num_nonnulls%effect_profile_id%effect_revision%effect_actor%effect_generation%';
    EXECUTE format('ALTER TABLE deliveries DROP CONSTRAINT %I',check_name);
END
$$;
ALTER TABLE deliveries
    DROP CONSTRAINT deliveries_trigger_check,
    ADD COLUMN synchronous_action text,
    ADD COLUMN settled_attempt_id uuid,
    ADD CHECK (trigger IN ('route','replay','effect','synchronous')),
    ADD CHECK (status IN ('pending','running','succeeded','dead','cancelled') OR
        (status='held' AND trigger IN ('effect','synchronous'))),
    ADD CHECK ((trigger='synchronous' AND event_id IS NULL AND route_id IS NULL AND replay_id IS NULL
                  AND source_delivery_id IS NULL AND synchronous_action IS NOT NULL
                  AND synchronous_action IN ('destination.test','alert.send'))
        OR (trigger<>'synchronous' AND event_id IS NOT NULL AND synchronous_action IS NULL)
        OR (trigger='effect' AND event_id IS NULL AND synchronous_action IS NULL));
-- Replace the owner constraint with the same profile ownership invariant
-- and an explicit, separate synchronous owner.
ALTER TABLE deliveries ADD CONSTRAINT deliveries_effect_owner CHECK (
    (trigger<>'effect' AND num_nonnulls(effect_profile_id,effect_revision,effect_actor,effect_generation)=0)
    OR (trigger='effect' AND event_id IS NULL AND route_id IS NULL AND replay_id IS NULL AND source_delivery_id IS NULL
        AND num_nonnulls(effect_profile_id,effect_revision,effect_actor,effect_generation)=4 AND effect_revision>0));
CREATE TRIGGER fence_synchronous_claim BEFORE UPDATE OF status ON deliveries
FOR EACH ROW WHEN (NEW.trigger='synchronous' AND NEW.status='running' AND
    current_setting('wrongendpoint.effect_claim',true) IS DISTINCT FROM '1')
EXECUTE FUNCTION suppress_unreviewed_dispatch();

CREATE TABLE execution_approvals (
    workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    id text NOT NULL CHECK (length(id)=64),
    approver_id uuid NOT NULL,
    revision bigint NOT NULL,
    expires_at timestamptz NOT NULL,
    remaining integer NOT NULL CHECK (remaining>=0),
    PRIMARY KEY(workspace_id,id)
);
ALTER TABLE deliveries ADD COLUMN execution_approval text;
ALTER TABLE events ADD COLUMN execution_approval text;
CREATE INDEX deliveries_execution_approval ON deliveries(workspace_id,execution_approval) WHERE execution_approval IS NOT NULL;
CREATE INDEX events_execution_approval ON events(workspace_id,execution_approval) WHERE execution_approval IS NOT NULL;

ALTER TABLE idempotency_keys
    ADD COLUMN capture_event_id uuid,
    ADD COLUMN awaiting_approval_until timestamptz,
    ADD CHECK (capture_event_id IS NULL OR (effect_id IS NULL AND replay_id IS NULL AND status=200)),
    ADD CHECK (awaiting_approval_until IS NULL OR (status IS NULL AND capture_event_id IS NULL AND effect_id IS NULL AND replay_id IS NULL));

-- Pausing and resuming only controls when a pinned operation can run. A
-- change to any other destination setting still invalidates reviewed work.
DROP TRIGGER invalidate_approvals ON destinations;
CREATE TRIGGER invalidate_approvals_destination_lifecycle AFTER INSERT OR DELETE ON destinations
FOR EACH ROW EXECUTE FUNCTION invalidate_action_approvals();
CREATE TRIGGER invalidate_approvals AFTER UPDATE ON destinations FOR EACH ROW WHEN (
    OLD.paused IS NOT DISTINCT FROM NEW.paused OR
    (to_jsonb(OLD)-'paused'-'updated_at') IS DISTINCT FROM (to_jsonb(NEW)-'paused'-'updated_at')
) EXECUTE FUNCTION invalidate_action_approvals();
