ALTER TABLE action_approvals ADD COLUMN client_binding text;
ALTER TABLE client_runs ADD COLUMN collection_id uuid,
    ADD COLUMN chain_source_run_id uuid;

-- A hold must survive the capture and its cascading delivery/attempt payloads.
ALTER TABLE delivery_upgrade_holds
    DROP CONSTRAINT delivery_upgrade_holds_workspace_id_delivery_id_fkey,
    ADD FOREIGN KEY (workspace_id) REFERENCES workspaces(id) ON DELETE CASCADE,
    ADD COLUMN purged_at timestamptz,
    ADD COLUMN settled_at timestamptz,
    ADD COLUMN transmission_id uuid,
    ADD COLUMN capture_start_id uuid,
    ADD COLUMN replay_id uuid;

CREATE INDEX delivery_upgrade_holds_capture_start ON delivery_upgrade_holds(workspace_id,capture_start_id) WHERE capture_start_id IS NOT NULL;
CREATE INDEX delivery_upgrade_holds_replay ON delivery_upgrade_holds(workspace_id,replay_id) WHERE replay_id IS NOT NULL;

CREATE OR REPLACE FUNCTION preserve_capture_start() RETURNS trigger LANGUAGE plpgsql AS $$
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
    IF EXISTS (SELECT FROM delivery_upgrade_holds h WHERE h.workspace_id=OLD.workspace_id AND h.capture_start_id=OLD.capture_event_id) THEN
        RETURN NULL;
    END IF;
    UPDATE deliveries SET capture_start_expired=true WHERE id=ANY(related);
    RETURN OLD;
END;
$$;

-- Keep saved test identity and clear its copied evidence with the source.
CREATE INDEX test_cases_capture ON test_cases(workspace_id,source_event_id) WHERE source_event_id IS NOT NULL;

CREATE FUNCTION scrub_capture_test_evidence(ws uuid, event uuid) RETURNS void LANGUAGE sql AS $$
    WITH scrubbed AS (
        UPDATE test_cases SET request='{"method":"GET","path":"/"}',sensitive_ciphertext=NULL,
            assertions='[]',signing=NULL,name='Expired capture test',description='',updated_at=clock_timestamp()
        WHERE workspace_id=ws AND source_event_id=event
        RETURNING workspace_id,id)
    DELETE FROM stored_test_runs r USING scrubbed s WHERE (r.workspace_id,r.test_case_id)=(s.workspace_id,s.id)
$$;

SELECT scrub_capture_test_evidence(t.workspace_id,t.source_event_id)
FROM (SELECT DISTINCT workspace_id,source_event_id FROM test_cases WHERE source_event_id IS NOT NULL) t
WHERE NOT EXISTS (SELECT FROM events e WHERE (e.workspace_id,e.id)=(t.workspace_id,t.source_event_id));

CREATE FUNCTION scrub_deleted_capture_tests() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT FROM workspaces WHERE id=OLD.workspace_id) THEN
        PERFORM scrub_capture_test_evidence(OLD.workspace_id,OLD.id);
    END IF;
    RETURN OLD;
END;
$$;
CREATE TRIGGER scrub_deleted_capture_tests BEFORE DELETE ON events
FOR EACH ROW EXECUTE FUNCTION scrub_deleted_capture_tests();

CREATE FUNCTION require_test_capture_source() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.source_event_id IS NOT NULL THEN
        PERFORM 1 FROM events WHERE workspace_id=NEW.workspace_id AND id=NEW.source_event_id FOR KEY SHARE;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'capture evidence is unavailable' USING ERRCODE='23503';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER require_test_capture_source BEFORE INSERT OR UPDATE OF source_event_id ON test_cases
FOR EACH ROW EXECUTE FUNCTION require_test_capture_source();

-- A test run finishing concurrently must either commit before the scrub or
-- fail its attempt to retain receiver data after the source is gone.
CREATE FUNCTION require_test_run_capture_source() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE capture_id uuid;
BEGIN
    SELECT source_event_id INTO capture_id FROM test_cases WHERE workspace_id=NEW.workspace_id AND id=NEW.test_case_id;
    IF capture_id IS NOT NULL THEN
        PERFORM 1 FROM events WHERE workspace_id=NEW.workspace_id AND id=capture_id FOR KEY SHARE;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'capture evidence is unavailable' USING ERRCODE='23503';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER require_test_run_capture_source BEFORE INSERT ON stored_test_runs
FOR EACH ROW EXECUTE FUNCTION require_test_run_capture_source();
