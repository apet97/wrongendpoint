-- Only credentials predating the introduction of use classes are known to
-- be legacy provider keys. Preserve the class of keys explicitly issued on
-- installations that already have use classes.
ALTER TABLE endpoint_secrets DISABLE TRIGGER gate_verification_only_key;
UPDATE endpoint_secrets
SET use_class='verification_only'
WHERE use_class='test_signing'
  AND created_at <= (SELECT applied_at FROM schema_migrations WHERE version=29);
ALTER TABLE endpoint_secrets ENABLE TRIGGER gate_verification_only_key;
ALTER TABLE endpoint_secrets ALTER COLUMN use_class SET DEFAULT 'verification_only';

ALTER TABLE deliveries ADD COLUMN capture_start_expired boolean NOT NULL DEFAULT false;

CREATE FUNCTION preserve_capture_start() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    found_delivery record;
    related uuid[] := '{}';
BEGIN
    IF NOT EXISTS (SELECT FROM workspaces WHERE id=OLD.workspace_id) THEN RETURN OLD; END IF;
    IF OLD.finished_at >= statement_timestamp()-interval '24 hours' THEN RETURN NULL; END IF;
    -- Retry takes the same delivery row lock. If expiry wins, record that
    -- manual retry must use a newly reviewed replay instead.
    FOR found_delivery IN
        SELECT d.id,d.completed_at FROM events e
        JOIN deliveries d ON (d.workspace_id,d.event_id)=(e.workspace_id,e.id)
        WHERE e.workspace_id=OLD.workspace_id AND (e.id=OLD.capture_event_id OR e.execution_root_id=OLD.capture_event_id)
        ORDER BY d.id FOR NO KEY UPDATE OF d
    LOOP
        IF found_delivery.completed_at IS NULL OR found_delivery.completed_at>=statement_timestamp()-interval '24 hours' THEN
            RETURN NULL;
        END IF;
        related := array_append(related,found_delivery.id);
    END LOOP;
    UPDATE deliveries SET capture_start_expired=true WHERE id=ANY(related);
    RETURN OLD;
END;
$$;
CREATE TRIGGER preserve_capture_start BEFORE DELETE ON idempotency_keys
FOR EACH ROW WHEN (OLD.capture_event_id IS NOT NULL) EXECUTE FUNCTION preserve_capture_start();
CREATE TRIGGER fence_expired_capture_retry BEFORE UPDATE OF status ON deliveries
FOR EACH ROW WHEN (OLD.capture_start_expired AND OLD.status IN ('dead','cancelled') AND NEW.status='pending')
EXECUTE FUNCTION suppress_unreviewed_dispatch();

ALTER TABLE deliveries ADD COLUMN synchronous_actor_kind text,
    ADD COLUMN synchronous_actor_id uuid,
    ADD COLUMN synchronous_session_id uuid,
    ADD COLUMN synchronous_scope text,
    ADD COLUMN synchronous_reveal boolean NOT NULL DEFAULT false,
    ADD COLUMN synchronous_generation uuid;

-- A previously recorded hold can still be settled with evidence. It has no
-- authenticated principal and can never acquire a new transmission.
UPDATE deliveries SET synchronous_actor_kind='legacy',
    synchronous_generation=(SELECT coalesce(generation,bootstrap_generation) FROM execution_cutover)
WHERE trigger='synchronous';

ALTER TABLE deliveries ADD CONSTRAINT deliveries_synchronous_identity CHECK (
    (NOT synchronous_reveal OR coalesce(synchronous_scope='destinations:write',false)) AND (
    (trigger<>'synchronous' AND num_nonnulls(synchronous_actor_kind,synchronous_actor_id,synchronous_session_id,synchronous_scope,synchronous_generation)=0)
    OR (trigger='synchronous' AND synchronous_actor_kind IS NOT NULL AND synchronous_generation IS NOT NULL AND (
        (synchronous_actor_kind='legacy' AND num_nonnulls(synchronous_actor_id,synchronous_session_id,synchronous_scope)=0)
        OR (synchronous_action='alert.send' AND synchronous_actor_kind='system'
            AND num_nonnulls(synchronous_actor_id,synchronous_session_id,synchronous_scope)=0)
        OR (synchronous_action='destination.test' AND synchronous_actor_kind IN ('user','token')
            AND synchronous_actor_id IS NOT NULL AND synchronous_scope IS NOT NULL AND synchronous_scope IN ('destinations:write','tests:write')
            AND (synchronous_actor_kind='user')=(synchronous_session_id IS NOT NULL))
    )))
);

CREATE INDEX deliveries_held_receiver_operations ON deliveries(workspace_id,id)
WHERE trigger='synchronous' AND status='held';
