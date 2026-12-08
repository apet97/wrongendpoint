-- Extend shared synchronous ownership with a separate client action and scope.
DO $$
DECLARE check_name name;
BEGIN
    SELECT conname INTO STRICT check_name FROM pg_constraint
        WHERE conrelid='deliveries'::regclass AND contype='c'
          AND pg_get_constraintdef(oid) LIKE '%synchronous_action IS NOT NULL%';
    EXECUTE format('ALTER TABLE deliveries DROP CONSTRAINT %I',check_name);
END
$$;
ALTER TABLE deliveries ADD CONSTRAINT delivery_operation_owner CHECK (
    (trigger='synchronous' AND event_id IS NULL AND route_id IS NULL AND replay_id IS NULL
        AND source_delivery_id IS NULL AND synchronous_action IS NOT NULL
        AND synchronous_action IN ('destination.test','alert.send','http_client.run'))
    OR (trigger<>'synchronous' AND event_id IS NOT NULL AND synchronous_action IS NULL)
    OR (trigger='effect' AND event_id IS NULL AND synchronous_action IS NULL));

ALTER TABLE deliveries DROP CONSTRAINT deliveries_synchronous_identity;
ALTER TABLE deliveries ADD CONSTRAINT deliveries_synchronous_identity CHECK (
    (NOT synchronous_reveal OR coalesce(synchronous_scope='destinations:write',false)) AND (
    (trigger<>'synchronous' AND num_nonnulls(synchronous_actor_kind,synchronous_actor_id,synchronous_session_id,synchronous_scope,synchronous_generation)=0)
    OR (trigger='synchronous' AND synchronous_actor_kind IS NOT NULL AND synchronous_generation IS NOT NULL AND (
        (synchronous_actor_kind='legacy' AND num_nonnulls(synchronous_actor_id,synchronous_session_id,synchronous_scope)=0)
        OR (synchronous_action='alert.send' AND synchronous_actor_kind='system'
            AND num_nonnulls(synchronous_actor_id,synchronous_session_id,synchronous_scope)=0)
        OR (synchronous_actor_kind IN ('user','token') AND synchronous_actor_id IS NOT NULL
            AND (synchronous_actor_kind='user')=(synchronous_session_id IS NOT NULL)
            AND synchronous_scope IS NOT NULL AND (
                (synchronous_action='destination.test' AND synchronous_scope IN ('destinations:write','tests:write'))
                OR (synchronous_action='http_client.run' AND synchronous_scope='http-client:run')
            ))
    )))
);

ALTER TABLE auth_profiles DROP CONSTRAINT auth_profiles_action_check;
ALTER TABLE auth_profiles ADD CONSTRAINT auth_profiles_action_check CHECK (action IN ('destination.test','http_client.run'));

CREATE TABLE client_collections (
    workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    name text NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    PRIMARY KEY(workspace_id,id)
);

CREATE TABLE client_requests (
    workspace_id uuid NOT NULL,
    id uuid NOT NULL,
    collection_id uuid NOT NULL,
    revision bigint NOT NULL DEFAULT 1,
    destination_id uuid NOT NULL,
    profile_id uuid,
    definition jsonb NOT NULL,
    PRIMARY KEY(workspace_id,id),
    FOREIGN KEY (workspace_id,collection_id) REFERENCES client_collections(workspace_id,id) ON DELETE CASCADE,
    FOREIGN KEY (workspace_id,destination_id) REFERENCES destinations(workspace_id,id) ON DELETE CASCADE,
    FOREIGN KEY (workspace_id,profile_id) REFERENCES auth_profiles(workspace_id,id)
);
CREATE INDEX client_requests_collection ON client_requests(workspace_id,collection_id,id);

CREATE TABLE client_runs (
    workspace_id uuid NOT NULL,
    id uuid NOT NULL,
    request_id uuid NOT NULL,
    revision bigint NOT NULL,
    profile_id uuid,
    profile_revision bigint,
    chain_depth int NOT NULL DEFAULT 0 CHECK (chain_depth BETWEEN 0 AND 4),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    result_ciphertext bytea,
    result_expires_at timestamptz NOT NULL DEFAULT clock_timestamp()+interval '24 hours',
    PRIMARY KEY(workspace_id,id),
    FOREIGN KEY (workspace_id,id) REFERENCES deliveries(workspace_id,id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED
);
CREATE INDEX client_runs_request ON client_runs(workspace_id,request_id,id DESC);
CREATE INDEX client_runs_result_expiry ON client_runs(result_expires_at) WHERE result_ciphertext IS NOT NULL;

CREATE FUNCTION check_client_result_key() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.result_ciphertext IS NOT NULL THEN
        PERFORM enforce_encryption_key(NEW.result_ciphertext);
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER check_client_result_encryption BEFORE INSERT OR UPDATE OF result_ciphertext ON client_runs
FOR EACH ROW EXECUTE FUNCTION check_client_result_key();

ALTER TABLE workspace_usage ADD COLUMN client_retained_bytes bigint NOT NULL DEFAULT 0;
ALTER TABLE client_runs ADD COLUMN retained_bytes integer NOT NULL DEFAULT 1048576 CHECK (retained_bytes BETWEEN 0 AND 1048576);

CREATE FUNCTION charge_client_result_storage() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE ws uuid;
DECLARE charge bigint;
BEGIN
    IF TG_OP='INSERT' THEN
        ws := NEW.workspace_id;
        charge := NEW.retained_bytes;
    ELSIF TG_OP='UPDATE' THEN
        ws := NEW.workspace_id;
        charge := NEW.retained_bytes-OLD.retained_bytes;
    ELSE
        ws := OLD.workspace_id;
        charge := -OLD.retained_bytes;
    END IF;
    IF charge <= 0 THEN
        UPDATE workspace_usage SET client_retained_bytes=greatest(0,client_retained_bytes+charge) WHERE workspace_id=ws;
        RETURN NULL;
    END IF;
    UPDATE workspace_usage u SET client_retained_bytes=u.client_retained_bytes+charge
        FROM workspaces w WHERE w.id=u.workspace_id AND u.workspace_id=ws
        AND u.client_retained_bytes+charge<=least(coalesce(nullif(w.max_storage_bytes,0),67108864),67108864);
    IF NOT FOUND THEN
        RAISE EXCEPTION 'HTTP Client result storage limit exhausted' USING ERRCODE='23514',CONSTRAINT='client_result_budget';
    END IF;
    RETURN NULL;
END;
$$;
CREATE TRIGGER charge_client_result_storage AFTER INSERT OR UPDATE OF retained_bytes OR DELETE ON client_runs
FOR EACH ROW EXECUTE FUNCTION charge_client_result_storage();

ALTER TABLE environments ADD COLUMN client_variables jsonb NOT NULL DEFAULT '{}',
    ADD COLUMN client_variables_revision bigint NOT NULL DEFAULT 1;

ALTER TABLE client_runs ADD COLUMN environment_revision bigint;
