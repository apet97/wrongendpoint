ALTER TABLE workspaces ADD COLUMN outbound_slots integer NOT NULL DEFAULT 128 CHECK (outbound_slots>0);
ALTER TABLE workspaces ADD COLUMN outbound_per_minute integer NOT NULL DEFAULT 30000 CHECK (outbound_per_minute>0);

CREATE TABLE workspace_transmission_budget (
    workspace_id uuid PRIMARY KEY REFERENCES workspaces ON DELETE CASCADE,
    minute timestamptz NOT NULL,
    transmissions integer NOT NULL CHECK (transmissions>0)
);
CREATE INDEX workspace_attempt_lease ON delivery_attempts(workspace_id,lease_expires_at)
    WHERE status IN ('running','lost');

-- An unresolved upgrade hold cannot be cancelled, reaped or turned into a
-- retry by a role that has no independent reconciliation evidence.
CREATE FUNCTION preserve_upgrade_hold() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM delivery_upgrade_holds WHERE delivery_id=OLD.id) THEN RETURN NULL; END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER preserve_upgrade_hold BEFORE UPDATE OF status ON deliveries
FOR EACH ROW WHEN (OLD.status IS DISTINCT FROM NEW.status) EXECUTE FUNCTION preserve_upgrade_hold();
