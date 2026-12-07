DELETE FROM action_approvals WHERE actor_kind='user' AND actor_id=approver_id;
ALTER TABLE action_approvals
    ADD CHECK (actor_kind <> 'user' OR actor_id <> approver_id),
    ADD COLUMN replay_set text NOT NULL DEFAULT '';

ALTER TABLE destinations ADD COLUMN dispatch_version bigint NOT NULL DEFAULT 1;
CREATE FUNCTION advance_dispatch_version() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.dispatch_version := OLD.dispatch_version + 1;
    RETURN NEW;
END;
$$;
CREATE TRIGGER advance_dispatch_version BEFORE UPDATE OF url, auth_type, auth_ciphertext,
    verified_at, verification_method, archived_at ON destinations
FOR EACH ROW EXECUTE FUNCTION advance_dispatch_version();

ALTER TABLE deliveries
    ADD COLUMN destination_version bigint,
    ADD COLUMN replay_projection jsonb,
    ADD COLUMN release_original boolean NOT NULL DEFAULT false,
    ADD CHECK (NOT release_original OR (trigger='replay' AND destination_version IS NOT NULL AND replay_projection IS NULL));
-- Historical replay/retry work has no reviewed version. It needs a fresh decision.
UPDATE deliveries SET destination_version=0
WHERE (trigger='replay' OR manual_retries>0) AND status IN ('pending','running');

ALTER TABLE test_runs ADD COLUMN capture_policy jsonb;
-- The same policy snapshot is used for execution and for visibility of its history.
CREATE FUNCTION test_capture_policy(c test_cases) RETURNS jsonb LANGUAGE sql STABLE AS $$
    SELECT jsonb_build_array(coalesce(src.redaction,'{}'),coalesce(dst.redaction,'{}'))
    FROM events ev
    LEFT JOIN endpoints src ON src.workspace_id=ev.workspace_id AND src.id=ev.endpoint_id
    LEFT JOIN endpoints dst ON dst.workspace_id=ev.workspace_id
        AND dst.id=CASE WHEN c.target->>'type'='endpoint' THEN (c.target->>'id')::uuid END
    WHERE ev.workspace_id=c.workspace_id AND ev.id=c.source_event_id
        AND (c.target->>'type' IS DISTINCT FROM 'endpoint' OR dst.id IS NOT NULL)
$$;
