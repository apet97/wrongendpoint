CREATE FUNCTION capture_budget_active() RETURNS boolean LANGUAGE sql STABLE AS $$
    SELECT phase='active' OR (phase='legacy' AND bootstrap_generation IS NOT NULL)
    FROM execution_cutover
$$;

CREATE FUNCTION enforce_capture_budget() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE reserved uuid;
BEGIN
    IF NOT capture_budget_active() THEN RETURN NULL; END IF;
    IF TG_OP='DELETE' THEN
        UPDATE workspace_usage SET event_count=greatest(0,event_count-1),
            storage_bytes=greatest(0,storage_bytes-OLD.body_size)
        WHERE workspace_id=OLD.workspace_id;
        RETURN NULL;
    END IF;
    UPDATE workspace_usage u SET event_count=u.event_count+1,storage_bytes=u.storage_bytes+NEW.body_size
    FROM workspaces w WHERE u.workspace_id=NEW.workspace_id AND w.id=u.workspace_id
        AND (w.max_events=0 OR u.event_count<w.max_events)
        AND (w.max_storage_bytes=0 OR u.storage_bytes+NEW.body_size<=w.max_storage_bytes)
    RETURNING u.workspace_id INTO reserved;
    IF reserved IS NULL THEN
        RAISE EXCEPTION 'workspace capture budget exhausted' USING ERRCODE='23514',CONSTRAINT='capture_budget';
    END IF;
    RETURN NULL;
END;
$$;
CREATE TRIGGER enforce_capture_budget AFTER INSERT OR DELETE ON events
FOR EACH ROW EXECUTE FUNCTION enforce_capture_budget();
