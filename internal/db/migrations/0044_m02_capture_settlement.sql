-- Every reader and the response writer use the same admission-relative cutoff.
ALTER TABLE events ADD COLUMN response_settle_by timestamptz;
UPDATE events SET response_settle_by=coalesce(admitted_at,received_at)+interval '1 minute'
WHERE exchange_response_state='pending';

-- Stamp the response window after the existing storage reservation and
-- return it with the insert. Unsigned captures need no extra heap update.
CREATE OR REPLACE FUNCTION enforce_capture_budget() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE reserved uuid;
BEGIN
    IF TG_OP='DELETE' THEN
        IF capture_budget_active() THEN
            UPDATE workspace_usage SET event_count=greatest(0,event_count-1),
                storage_bytes=greatest(0,storage_bytes-OLD.body_size-OLD.exchange_bytes)
            WHERE workspace_id=OLD.workspace_id;
        END IF;
        RETURN OLD;
    END IF;
    IF capture_budget_active() THEN
        UPDATE workspace_usage u SET event_count=u.event_count+1,storage_bytes=u.storage_bytes+NEW.body_size+NEW.exchange_bytes
        FROM workspaces w WHERE u.workspace_id=NEW.workspace_id AND w.id=u.workspace_id
            AND (w.max_events=0 OR u.event_count<w.max_events)
            AND (w.max_storage_bytes=0 OR u.storage_bytes+NEW.body_size+NEW.exchange_bytes<=w.max_storage_bytes)
        RETURNING u.workspace_id INTO reserved;
        IF reserved IS NULL THEN
            RAISE EXCEPTION 'workspace capture budget exhausted' USING ERRCODE='23514',CONSTRAINT='capture_budget';
        END IF;
    END IF;
    IF NEW.exchange_response_state='pending' THEN
        NEW.admitted_at := clock_timestamp();
        NEW.response_settle_by := NEW.admitted_at+interval '1 minute';
    END IF;
    RETURN NEW;
END;
$$;
DROP TRIGGER enforce_capture_budget ON events;
CREATE TRIGGER enforce_capture_budget BEFORE INSERT ON events
FOR EACH ROW EXECUTE FUNCTION enforce_capture_budget();
CREATE TRIGGER release_capture_budget AFTER DELETE ON events
FOR EACH ROW EXECUTE FUNCTION enforce_capture_budget();

-- An endpoint cascade deletes the same payload and attempts as event expiry.
-- Take the delivery lock before updating the hold, as receipt settlement does.
CREATE FUNCTION preserve_capture_holds_before_delete() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (SELECT FROM workspaces WHERE id=OLD.workspace_id) THEN
        RETURN OLD;
    END IF;
    WITH held AS MATERIALIZED (
        SELECT d.id,d.replay_id
        FROM deliveries d JOIN delivery_upgrade_holds h ON (h.workspace_id,h.delivery_id)=(d.workspace_id,d.id)
        WHERE (d.workspace_id,d.event_id)=(OLD.workspace_id,OLD.id)
        ORDER BY d.id FOR NO KEY UPDATE OF d
    )
    UPDATE delivery_upgrade_holds h
    SET purged_at=clock_timestamp(),capture_start_id=coalesce(OLD.execution_root_id,OLD.id),replay_id=d.replay_id,
        transmission_id=(SELECT a.id FROM delivery_attempts a WHERE (a.workspace_id,a.delivery_id)=(OLD.workspace_id,d.id)
                         AND (a.transmission_reserved_at IS NOT NULL OR a.request_method<>'' OR a.status='lost')
                         ORDER BY a.attempt DESC LIMIT 1)
    FROM held d WHERE (h.workspace_id,h.delivery_id)=(OLD.workspace_id,d.id);
    RETURN OLD;
END;
$$;
CREATE TRIGGER preserve_capture_holds_before_delete BEFORE DELETE ON events
FOR EACH ROW EXECUTE FUNCTION preserve_capture_holds_before_delete();

-- All HTTP Client dependencies now participate in the reviewed workspace
-- revision. The other bound resource types already use this trigger.
CREATE TRIGGER invalidate_client_request_approvals AFTER INSERT OR UPDATE OR DELETE ON client_requests
FOR EACH ROW EXECUTE FUNCTION invalidate_action_approvals();

-- Invalidate approvals issued before the reviewed binding was required.
DELETE FROM action_approvals WHERE operation='run-client-request';
