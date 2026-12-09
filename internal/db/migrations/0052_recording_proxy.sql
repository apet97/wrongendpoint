-- Extend shared synchronous ownership while retaining connector and
-- publication/tunnel ownership from the preceding migrations.
ALTER TABLE deliveries
    DROP CONSTRAINT deliveries_synchronous_owner,
    DROP CONSTRAINT deliveries_synchronous_identity,
    ADD CONSTRAINT deliveries_synchronous_owner CHECK (
        (trigger='synchronous' AND event_id IS NULL AND route_id IS NULL AND replay_id IS NULL
            AND source_delivery_id IS NULL AND synchronous_action IS NOT NULL
            AND synchronous_action IN ('destination.test','alert.send','connector.invoke','http_client.run','proxy.forward','proxy.mirror'))
        OR (trigger IN ('route','replay') AND event_id IS NOT NULL AND synchronous_action IS NULL)
        OR (trigger IN ('effect','publish','tunnel') AND event_id IS NULL AND synchronous_action IS NULL)),
    ADD CONSTRAINT deliveries_synchronous_identity CHECK (
        (NOT synchronous_reveal OR coalesce(synchronous_scope='destinations:write',false)) AND (
        (trigger<>'synchronous' AND num_nonnulls(synchronous_actor_kind,synchronous_actor_id,synchronous_session_id,synchronous_scope,synchronous_generation)=0)
        OR (trigger='synchronous' AND synchronous_actor_kind IS NOT NULL AND synchronous_generation IS NOT NULL AND (
            (synchronous_actor_kind='legacy' AND connector_id IS NULL AND num_nonnulls(synchronous_actor_id,synchronous_session_id,synchronous_scope)=0)
            OR (synchronous_action='alert.send' AND synchronous_actor_kind='system'
                AND num_nonnulls(synchronous_actor_id,synchronous_session_id,synchronous_scope)=0)
            OR (synchronous_actor_kind IN ('user','token') AND synchronous_actor_id IS NOT NULL AND synchronous_scope IS NOT NULL
                AND (synchronous_actor_kind='user')=(synchronous_session_id IS NOT NULL)
                AND ((synchronous_action='destination.test' AND synchronous_scope IN ('destinations:write','tests:write'))
                    OR (synchronous_action='connector.invoke' AND synchronous_scope='connectors:invoke')
                    OR (synchronous_action='http_client.run' AND synchronous_scope='http-client:run')
                    OR (synchronous_action='proxy.forward' AND synchronous_scope='proxy:forward' AND synchronous_actor_kind='token')
                    OR (synchronous_action='proxy.mirror' AND synchronous_scope='proxy:mirror' AND synchronous_actor_kind='token')))))));

ALTER TABLE auth_profiles DROP CONSTRAINT auth_profiles_action_check;
ALTER TABLE auth_profiles ADD CONSTRAINT auth_profiles_action_check CHECK (action IN ('destination.test','http_client.run','proxy.forward'));

CREATE TABLE proxy_routes (
    workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    revision bigint NOT NULL DEFAULT 1 CHECK (revision>0),
    definition jsonb NOT NULL,
    destination_id uuid NOT NULL,
    destination_revision bigint NOT NULL,
    shadow_destination_id uuid,
    shadow_destination_revision bigint,
    profile_id uuid,
    profile_revision bigint,
    PRIMARY KEY(workspace_id,id),
    FOREIGN KEY(workspace_id,destination_id) REFERENCES destinations(workspace_id,id),
    FOREIGN KEY(workspace_id,shadow_destination_id) REFERENCES destinations(workspace_id,id),
    FOREIGN KEY(workspace_id,profile_id) REFERENCES auth_profiles(workspace_id,id),
    CHECK ((shadow_destination_id IS NULL)=(shadow_destination_revision IS NULL)),
    CHECK (destination_id<>shadow_destination_id),
    CHECK ((profile_id IS NULL)=(profile_revision IS NULL))
);

CREATE TABLE proxy_exchanges (
    workspace_id uuid NOT NULL,
    id uuid NOT NULL,
    route_id uuid NOT NULL,
    route_revision bigint NOT NULL,
    parent_id uuid,
    mutate boolean NOT NULL,
    mirror boolean NOT NULL,
    raw boolean NOT NULL,
    used_profile boolean NOT NULL,
    upstream_state text NOT NULL DEFAULT 'pending'
        CHECK (upstream_state IN ('pending','complete','incomplete','unknown','blocked')),
    client_state text NOT NULL DEFAULT 'pending'
        CHECK (client_state IN ('pending','writing','complete','incomplete')),
    client_outcome text,
    shadow_outcome text CHECK (shadow_outcome IN ('blocked','skipped')),
    expires_at timestamptz NOT NULL DEFAULT clock_timestamp()+interval '24 hours',
    evidence bytea,
    retained_bytes integer NOT NULL DEFAULT 1048576 CHECK (retained_bytes BETWEEN 0 AND 1048576),
    PRIMARY KEY(workspace_id,id),
    UNIQUE(workspace_id,parent_id),
    FOREIGN KEY(workspace_id,id) REFERENCES deliveries(workspace_id,id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
    CHECK (id<>parent_id),
    CHECK (parent_id IS NULL OR (NOT mutate AND NOT mirror AND NOT raw AND NOT used_profile))
);
CREATE INDEX proxy_exchanges_route ON proxy_exchanges(workspace_id,route_id,id DESC);
CREATE INDEX proxy_exchanges_expiry ON proxy_exchanges(expires_at) WHERE retained_bytes>0;
CREATE FUNCTION check_proxy_evidence_key() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.evidence IS NOT NULL THEN
        PERFORM enforce_encryption_key(NEW.evidence);
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER check_proxy_evidence_encryption BEFORE INSERT OR UPDATE OF evidence ON proxy_exchanges
    FOR EACH ROW EXECUTE FUNCTION check_proxy_evidence_key();
-- Proxy and HTTP Client share the bounded receiver evidence allowance.
CREATE TRIGGER charge_proxy_evidence_storage AFTER INSERT OR UPDATE OF retained_bytes OR DELETE ON proxy_exchanges
    FOR EACH ROW EXECUTE FUNCTION charge_client_result_storage();

ALTER TABLE self_return_envelopes ADD COLUMN proxy_return boolean NOT NULL DEFAULT false;
