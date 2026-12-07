-- Installation records deliberately have no tenant-owned foreign keys.
CREATE TABLE installation_audit (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id uuid NOT NULL,
    actor_id uuid,
    action text NOT NULL,
    request_id text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX installation_audit_time ON installation_audit(created_at);

-- Covers owner deletion and maintenance expiry, including older callers.
CREATE FUNCTION record_workspace_deletion() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO installation_audit(workspace_id, actor_id, action, request_id)
    VALUES (OLD.id, nullif(current_setting('wrongendpoint.actor', true), '')::uuid,
            'workspace.delete', coalesce(nullif(current_setting('wrongendpoint.request', true), ''), gen_random_uuid()::text));
    RETURN OLD;
END;
$$;
CREATE TRIGGER audit_workspace_deletion BEFORE DELETE ON workspaces
FOR EACH ROW EXECUTE FUNCTION record_workspace_deletion();

ALTER TABLE api_tokens ADD COLUMN approval_required boolean NOT NULL DEFAULT false;
ALTER TABLE workspaces ADD COLUMN approval_revision bigint NOT NULL DEFAULT 1;

CREATE FUNCTION invalidate_action_approvals() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE workspaces SET approval_revision = approval_revision + 1
    WHERE id = coalesce(NEW.workspace_id, OLD.workspace_id);
    RETURN NULL;
END;
$$;
DO $$
DECLARE resource text;
BEGIN
    FOREACH resource IN ARRAY ARRAY['memberships','endpoints','endpoint_secrets','routes','route_destinations',
                                    'destinations','mocks','test_cases','projects']
    LOOP
        EXECUTE format('CREATE TRIGGER invalidate_approvals AFTER INSERT OR UPDATE OR DELETE ON %I
                        FOR EACH ROW EXECUTE FUNCTION invalidate_action_approvals()', resource);
    END LOOP;
END;
$$;
CREATE TRIGGER invalidate_approvals AFTER INSERT OR DELETE OR UPDATE OF updated_at ON mock_rules
FOR EACH ROW EXECUTE FUNCTION invalidate_action_approvals();
CREATE TRIGGER invalidate_approvals AFTER INSERT OR DELETE OR UPDATE OF token_hash, scopes, revoked_at, expires_at ON api_tokens
FOR EACH ROW EXECUTE FUNCTION invalidate_action_approvals();

CREATE TABLE action_approvals (
    nonce_hash text PRIMARY KEY,
    workspace_id uuid NOT NULL REFERENCES workspaces ON DELETE CASCADE,
    approver_id uuid NOT NULL REFERENCES users ON DELETE CASCADE,
    actor_kind text NOT NULL CHECK (actor_kind IN ('token','user')),
    actor_id uuid NOT NULL,
    operation text NOT NULL,
    path text NOT NULL,
    body_hash text NOT NULL,
    revision bigint NOT NULL,
    budget integer NOT NULL CHECK (budget BETWEEN 1 AND 5000),
    expires_at timestamptz NOT NULL
);
CREATE INDEX action_approval_expiry ON action_approvals(expires_at);

CREATE FUNCTION advance_workspace_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.approval_revision := OLD.approval_revision + 1;
    RETURN NEW;
END;
$$;
CREATE TRIGGER advance_workspace_revision BEFORE UPDATE ON workspaces
FOR EACH ROW EXECUTE FUNCTION advance_workspace_revision();
