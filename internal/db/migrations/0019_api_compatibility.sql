-- A retry may acquire its first binding, but it cannot replace one. Older
-- writers also lack the authority check for retrying an original release.
ALTER FUNCTION fence_reviewed_claim() RENAME TO suppress_unreviewed_dispatch;
CREATE TRIGGER fence_reviewed_retry BEFORE UPDATE OF status, destination_version ON deliveries
FOR EACH ROW WHEN (
    (OLD.destination_version IS NOT NULL AND NEW.destination_version IS DISTINCT FROM OLD.destination_version)
    OR (OLD.status IN ('dead','cancelled') AND NEW.status='pending'
        AND current_setting('wrongendpoint.reviewed_retry',true) IS DISTINCT FROM '1'))
EXECUTE FUNCTION suppress_unreviewed_dispatch();

-- Already-running APIs read and write test_runs, including INSERT ... RETURNING.
-- Put the same projection on that name without rewriting historical payloads.
-- The existing view and tenant/case cascades follow the renamed table by OID.
ALTER TABLE test_runs RENAME TO stored_test_runs;
CREATE VIEW test_runs AS
SELECT id, workspace_id, test_case_id, test_name, status, runner, target_label, duration_ms,
       results, response, error, actor_label, created_at, capture_policy, response_protected
FROM visible_test_runs;

-- Preserve the defaults supplied by the run relation to older writers.
ALTER VIEW test_runs ALTER COLUMN test_name SET DEFAULT '';
ALTER VIEW test_runs ALTER COLUMN runner SET DEFAULT 'server';
ALTER VIEW test_runs ALTER COLUMN target_label SET DEFAULT '';
ALTER VIEW test_runs ALTER COLUMN duration_ms SET DEFAULT 0;
ALTER VIEW test_runs ALTER COLUMN results SET DEFAULT '[]'::jsonb;
ALTER VIEW test_runs ALTER COLUMN error SET DEFAULT '';
ALTER VIEW test_runs ALTER COLUMN actor_label SET DEFAULT '';
ALTER VIEW test_runs ALTER COLUMN created_at SET DEFAULT now();

CREATE FUNCTION insert_visible_test_run() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO stored_test_runs (id, workspace_id, test_case_id, test_name, runner,
        target_label, actor_label, created_at, capture_policy, response_protected,
        status, duration_ms, results, response, error)
    VALUES (NEW.id, NEW.workspace_id, NEW.test_case_id, NEW.test_name, NEW.runner,
        NEW.target_label, NEW.actor_label, NEW.created_at, NEW.capture_policy, NEW.response_protected,
        NEW.status, NEW.duration_ms, NEW.results, NEW.response, NEW.error);
    SELECT * INTO STRICT NEW FROM test_runs WHERE id=NEW.id;
    RETURN NEW;
END;
$$;
CREATE TRIGGER insert_visible_test_run INSTEAD OF INSERT ON test_runs
FOR EACH ROW EXECUTE FUNCTION insert_visible_test_run();

-- Both generations of the retention job delete runs through this name.
CREATE RULE delete_expired_test_runs AS ON DELETE TO test_runs DO INSTEAD
    DELETE FROM stored_test_runs WHERE id=OLD.id;
