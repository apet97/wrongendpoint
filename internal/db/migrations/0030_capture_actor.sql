ALTER TABLE events ADD COLUMN initiating_actor_kind text,
    ADD COLUMN initiating_actor_id uuid,
    ADD COLUMN verification_revision bigint,
    ADD CHECK (num_nonnulls(initiating_actor_kind,initiating_actor_id) IN (0,2)),
    ADD CONSTRAINT capture_actor_origin CHECK (initiating_actor_kind IS NULL OR (initiating_actor_kind IN ('user','token') AND origin IN ('api','test')));

ALTER TABLE installation_audit ADD COLUMN database_actor text;

CREATE FUNCTION capture_actor_current(w uuid, kind text, actor uuid, grant_name text)
RETURNS boolean LANGUAGE sql STABLE AS $$
    SELECT CASE kind
    WHEN 'user' THEN EXISTS(
        SELECT FROM memberships m JOIN users u ON u.id=m.user_id
        WHERE m.workspace_id=w AND m.user_id=actor AND m.role IN ('owner','admin','member') AND u.disabled_at IS NULL
    )
    WHEN 'token' THEN EXISTS(
        SELECT FROM api_tokens t JOIN memberships m ON (m.workspace_id,m.user_id)=(t.workspace_id,t.user_id)
            JOIN users u ON u.id=t.user_id
        WHERE t.workspace_id=w AND t.id=actor AND m.role IN ('owner','admin','member') AND u.disabled_at IS NULL
            AND t.revoked_at IS NULL AND (t.expires_at IS NULL OR t.expires_at>statement_timestamp())
            AND (grant_name=ANY(t.scopes) OR '*'=ANY(t.scopes))
    )
    ELSE actor IS NULL END
$$;
