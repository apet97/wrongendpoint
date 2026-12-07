-- Old workers claim with UPDATE ... RETURNING. Suppress that transition for
-- reviewed rows unless this transaction uses the projection-aware claim.
CREATE FUNCTION fence_reviewed_claim() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RETURN NULL;
END;
$$;
CREATE TRIGGER fence_reviewed_claim BEFORE UPDATE OF status ON deliveries
FOR EACH ROW WHEN (NEW.status='running'
    AND (OLD.destination_version IS NOT NULL OR OLD.trigger='replay' OR OLD.manual_retries>0)
    AND current_setting('wrongendpoint.reviewed_claim',true) IS DISTINCT FROM '1')
EXECUTE FUNCTION fence_reviewed_claim();

-- Unknown destination results may include credential-derived assertions,
-- even if the case or the destination has since changed. Preserve the stored
-- history and expose only the indeterminate outcome through result queries.
ALTER TABLE test_runs ADD COLUMN response_protected boolean;
CREATE VIEW visible_test_runs AS
SELECT id,workspace_id,test_case_id,test_name,runner,target_label,actor_label,created_at,capture_policy,
    coalesce(response_protected,unknown_receiver) AS response_protected,
    CASE WHEN unknown_receiver THEN 'error' ELSE status END AS status,
    CASE WHEN unknown_receiver THEN 0 ELSE duration_ms END AS duration_ms,
    CASE WHEN unknown_receiver THEN '[]'::jsonb ELSE results END AS results,
    CASE WHEN unknown_receiver THEN NULL ELSE response END AS response,
    CASE WHEN unknown_receiver THEN 'Historical receiver credentials are unknown. Response and assertions are protected.' ELSE error END AS error
FROM (SELECT r.*, (response_protected IS NULL AND runner='server' AND target_label LIKE 'destination %') AS unknown_receiver
      FROM test_runs r) classified;

-- Expired rotations can accumulate indefinitely. Both the capacity check
-- and admission can stop after a bounded number of active index entries.
CREATE INDEX endpoint_secrets_active_idx ON endpoint_secrets
    (endpoint_id, (coalesce(expires_at,'infinity'::timestamptz)));

CREATE FUNCTION limit_endpoint_secrets() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- Secret writes already advance the workspace revision. Take that same
    -- lock before inspecting the count and serialize with capture admission.
    PERFORM 1 FROM workspaces WHERE id=NEW.workspace_id FOR NO KEY UPDATE;
    IF coalesce(NEW.expires_at,'infinity') > clock_timestamp() AND EXISTS (
        SELECT 1 FROM endpoint_secrets WHERE endpoint_id=NEW.endpoint_id
          AND coalesce(expires_at,'infinity') > statement_timestamp()
          AND id<>NEW.id ORDER BY coalesce(expires_at,'infinity') OFFSET 4 LIMIT 1) THEN
        RAISE EXCEPTION 'active signing key limit reached' USING ERRCODE='23514', CONSTRAINT='endpoint_secrets_active_limit';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER limit_endpoint_secrets BEFORE INSERT OR UPDATE OF expires_at ON endpoint_secrets
FOR EACH ROW EXECUTE FUNCTION limit_endpoint_secrets();
