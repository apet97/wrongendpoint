ALTER TABLE idempotency_keys
    ADD COLUMN generation uuid NOT NULL DEFAULT gen_random_uuid(),
    ADD COLUMN finished_at timestamptz,
    ADD COLUMN replay_id uuid,
    ADD CHECK (replay_id IS NULL OR (status = 201 AND finished_at IS NOT NULL));

-- An older API can try to take over a reservation by updating its hash.
-- Return zero affected rows so it follows its existing conflict path.
CREATE FUNCTION preserve_start_fingerprint() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RETURN NULL;
END;
$$;
CREATE TRIGGER preserve_start_fingerprint BEFORE UPDATE OF request_hash ON idempotency_keys
FOR EACH ROW WHEN (OLD.actor <> 'system:search-repair')
EXECUTE FUNCTION preserve_start_fingerprint();

-- Keep replay identities even when an older janitor runs. Taking the
-- delivery locks serializes expiry with a manual retry or late settlement.
CREATE FUNCTION preserve_open_replay_start() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE delivery record;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM workspaces WHERE id=OLD.workspace_id) THEN
        RETURN OLD;
    END IF;
    IF OLD.finished_at >= statement_timestamp() - interval '24 hours' THEN
        RETURN NULL;
    END IF;
    FOR delivery IN
        SELECT completed_at FROM deliveries
        WHERE workspace_id=OLD.workspace_id AND replay_id=OLD.replay_id
        ORDER BY id FOR NO KEY UPDATE
    LOOP
        IF delivery.completed_at IS NULL OR delivery.completed_at >= statement_timestamp() - interval '24 hours' THEN
            RETURN NULL;
        END IF;
    END LOOP;
    RETURN OLD;
END;
$$;
CREATE TRIGGER preserve_open_replay_start BEFORE DELETE ON idempotency_keys
FOR EACH ROW WHEN (OLD.replay_id IS NOT NULL)
EXECUTE FUNCTION preserve_open_replay_start();
