-- The shape is backward-compatible while no new effect owner is active.
-- Fresh installations have no baseline processes. Upgrades require cutover.
ALTER TABLE execution_cutover ADD COLUMN bootstrap_generation uuid;

ALTER TABLE auth_profiles ADD UNIQUE (workspace_id,id);
ALTER TABLE deliveries
    ALTER COLUMN event_id DROP NOT NULL,
    DROP CONSTRAINT deliveries_trigger_check,
    DROP CONSTRAINT deliveries_status_check,
    ADD COLUMN effect_profile_id uuid,
    ADD COLUMN effect_revision bigint,
    ADD COLUMN effect_actor text,
    ADD COLUMN effect_generation uuid,
    ADD CHECK (trigger IN ('route','replay','effect')),
    ADD CHECK (status IN ('pending','running','succeeded','dead','cancelled') OR (status='held' AND trigger='effect')),
    ADD CHECK (
        (trigger <> 'effect' AND event_id IS NOT NULL
            AND num_nonnulls(effect_profile_id,effect_revision,effect_actor,effect_generation)=0)
        OR (trigger='effect' AND event_id IS NULL AND route_id IS NULL AND replay_id IS NULL AND source_delivery_id IS NULL
            AND num_nonnulls(effect_profile_id,effect_revision,effect_actor,effect_generation)=4 AND effect_revision>0)
    ),
    ADD FOREIGN KEY (workspace_id,effect_profile_id) REFERENCES auth_profiles(workspace_id,id) DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE idempotency_keys ADD COLUMN effect_id uuid,
    ADD CHECK (effect_id IS NULL OR (replay_id IS NULL AND status=201 AND finished_at IS NOT NULL)),
    ADD FOREIGN KEY (workspace_id,effect_id) REFERENCES deliveries(workspace_id,id) DEFERRABLE INITIALLY DEFERRED;

CREATE FUNCTION protect_effect_start() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM workspaces WHERE id=OLD.workspace_id) THEN RETURN OLD; END IF;
    IF EXISTS (SELECT 1 FROM deliveries WHERE id=OLD.effect_id AND workspace_id=OLD.workspace_id
        AND (completed_at IS NULL OR completed_at>=statement_timestamp()-interval '24 hours') FOR NO KEY UPDATE) THEN
        RETURN NULL;
    END IF;
    RETURN OLD;
END;
$$;
CREATE TRIGGER protect_effect_start BEFORE DELETE ON idempotency_keys
FOR EACH ROW WHEN (OLD.effect_id IS NOT NULL) EXECUTE FUNCTION protect_effect_start();

-- Previous workers only set reviewed_claim. They never acquire this owner.
CREATE TRIGGER fence_effect_claim BEFORE UPDATE OF status ON deliveries
FOR EACH ROW WHEN (NEW.trigger='effect' AND NEW.status='running' AND
    current_setting('wrongendpoint.effect_claim',true) IS DISTINCT FROM '1')
EXECUTE FUNCTION suppress_unreviewed_dispatch();

CREATE FUNCTION require_effect_generation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (SELECT FROM execution_cutover c
        WHERE (c.phase='legacy' AND c.bootstrap_generation=NEW.effect_generation)
          OR (c.phase='active' AND c.generation=NEW.effect_generation AND session_user=ANY(c.runtime_roles))) THEN
        RAISE EXCEPTION 'effect generation is closed' USING ERRCODE='23514', CONSTRAINT='effect_generation';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER gate_effect_start BEFORE INSERT ON deliveries
FOR EACH ROW WHEN (NEW.trigger='effect') EXECUTE FUNCTION require_effect_generation();
