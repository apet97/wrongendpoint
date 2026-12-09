CREATE TABLE publishers (
    workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    name text NOT NULL,
    PRIMARY KEY(workspace_id,id),
    UNIQUE(workspace_id,name)
);

CREATE TABLE publisher_topics (
    workspace_id uuid NOT NULL,
    publisher_id uuid NOT NULL,
    topic text NOT NULL,
    PRIMARY KEY(workspace_id,publisher_id,topic),
    FOREIGN KEY(workspace_id,publisher_id) REFERENCES publishers ON DELETE CASCADE
);

CREATE TABLE publisher_customers (
    workspace_id uuid NOT NULL,
    publisher_id uuid NOT NULL,
    id uuid NOT NULL,
    name text NOT NULL,
    portal_hash text UNIQUE,
    portal_generation uuid,
    portal_expires timestamptz,
    PRIMARY KEY(workspace_id,publisher_id,id),
    UNIQUE(workspace_id,publisher_id,name),
    FOREIGN KEY(workspace_id,publisher_id) REFERENCES publishers ON DELETE CASCADE
);

CREATE TABLE publisher_subscriptions (
    workspace_id uuid NOT NULL,
    publisher_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    id uuid NOT NULL,
    destination_id uuid NOT NULL,
    destination_revision bigint NOT NULL,
    topic text NOT NULL,
    deduplicates boolean NOT NULL,
    enabled boolean NOT NULL DEFAULT true,
    revoked_at timestamptz,
    PRIMARY KEY(workspace_id,publisher_id,id),
    FOREIGN KEY(workspace_id,publisher_id,customer_id) REFERENCES publisher_customers ON DELETE CASCADE,
    FOREIGN KEY(workspace_id,publisher_id,topic) REFERENCES publisher_topics ON DELETE CASCADE,
    FOREIGN KEY(workspace_id,destination_id) REFERENCES destinations(workspace_id,id) ON DELETE CASCADE
);

CREATE UNIQUE INDEX publisher_active_subscription ON publisher_subscriptions(workspace_id,publisher_id,customer_id,destination_id,topic)
    WHERE revoked_at IS NULL;

CREATE TABLE publisher_signing_keys (
    workspace_id uuid NOT NULL,
    publisher_id uuid NOT NULL,
    subscription_id uuid NOT NULL,
    id uuid PRIMARY KEY,
    ciphertext bytea NOT NULL,
    active_until timestamptz,
    FOREIGN KEY(workspace_id,publisher_id,subscription_id) REFERENCES publisher_subscriptions ON DELETE CASCADE
);
CREATE UNIQUE INDEX publisher_one_current_key ON publisher_signing_keys(workspace_id,publisher_id,subscription_id) WHERE active_until IS NULL;

CREATE TABLE publications (
    workspace_id uuid NOT NULL,
    publisher_id uuid NOT NULL,
    id uuid NOT NULL,
    actor_kind text NOT NULL CHECK(actor_kind IN ('user','token')),
    actor_id uuid NOT NULL,
    session_id uuid,
    generation uuid NOT NULL,
    start_hash text NOT NULL,
    request_hash text NOT NULL,
    topic text NOT NULL,
    payload_ciphertext bytea,
    delivery_count int NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY(workspace_id,publisher_id,id),
    UNIQUE(workspace_id,publisher_id,actor_kind,actor_id,start_hash),
    FOREIGN KEY(workspace_id,publisher_id,topic) REFERENCES publisher_topics ON DELETE CASCADE
);
CREATE INDEX publications_workspace_time ON publications(workspace_id,created_at);

CREATE TABLE named_tunnels (
    workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    name text NOT NULL,
    enrollment_hash text UNIQUE,
    enrollment_expires timestamptz,
    enrollment_generation uuid,
    consented_bindings uuid[] NOT NULL DEFAULT '{}',
    session_hash text UNIQUE,
    generation bigint NOT NULL DEFAULT 0,
    execution_generation uuid,
    expires_at timestamptz,
    dispatch_until timestamptz,
    revoked_at timestamptz,
    PRIMARY KEY(workspace_id,id),
    UNIQUE(workspace_id,name)
);

CREATE TABLE tunnel_bindings (
    workspace_id uuid NOT NULL,
    tunnel_id uuid NOT NULL,
    id uuid NOT NULL,
    name text NOT NULL,
    local_url text NOT NULL,
    method text NOT NULL CHECK(method IN ('GET','HEAD','POST','PUT','PATCH','DELETE')),
    action text NOT NULL CHECK(action IN ('execute','mirror','return')),
    source_id uuid NOT NULL,
    source_revision timestamptz,
    CHECK ((action='execute')=(source_revision IS NOT NULL)),
    revoked_at timestamptz,
    PRIMARY KEY(workspace_id,tunnel_id,id),
    UNIQUE(workspace_id,tunnel_id,name),
    FOREIGN KEY(workspace_id,tunnel_id) REFERENCES named_tunnels ON DELETE CASCADE
);

ALTER TABLE deliveries
    ALTER destination_id DROP NOT NULL,
    ADD COLUMN publisher_id uuid,
    ADD COLUMN publication_id uuid,
    ADD COLUMN subscription_id uuid,
    ADD COLUMN tunnel_id uuid,
    ADD COLUMN tunnel_binding_id uuid,
    ADD FOREIGN KEY(workspace_id,publisher_id,publication_id) REFERENCES publications ON DELETE CASCADE,
    ADD FOREIGN KEY(workspace_id,publisher_id,subscription_id) REFERENCES publisher_subscriptions ON DELETE CASCADE,
    ADD FOREIGN KEY(workspace_id,tunnel_id,tunnel_binding_id) REFERENCES tunnel_bindings ON DELETE CASCADE;

DO $$
DECLARE check_name name;
BEGIN
    FOR check_name IN SELECT conname FROM pg_constraint
        WHERE conrelid='deliveries'::regclass AND contype='c'
          AND (conname='deliveries_trigger_check' OR pg_get_constraintdef(oid) LIKE '%status%held%')
    LOOP
        EXECUTE format('ALTER TABLE deliveries DROP CONSTRAINT %I',check_name);
    END LOOP;
END
$$;

ALTER TABLE deliveries
    DROP CONSTRAINT deliveries_synchronous_owner,
    DROP CONSTRAINT deliveries_binding_owner,
    ADD CONSTRAINT deliveries_binding_owner CHECK (
        (connector_id IS NULL AND synchronous_action IS DISTINCT FROM 'connector.invoke')
        OR (connector_id IS NOT NULL AND destination_id IS NULL AND trigger='synchronous'
            AND synchronous_action IS NOT NULL AND synchronous_action='connector.invoke' AND max_attempts=1)),
    ADD CHECK (trigger IN ('route','replay','effect','synchronous','publish','tunnel')),
    ADD CHECK (status IN ('pending','running','succeeded','dead','cancelled') OR
        (status='held' AND trigger IN ('effect','synchronous','publish','tunnel'))),
    ADD CONSTRAINT deliveries_synchronous_owner CHECK ((trigger='synchronous' AND event_id IS NULL AND route_id IS NULL AND replay_id IS NULL
                  AND source_delivery_id IS NULL AND synchronous_action IS NOT NULL
                  AND synchronous_action IN ('destination.test','alert.send','connector.invoke'))
        OR (trigger IN ('route','replay') AND event_id IS NOT NULL AND synchronous_action IS NULL)
        OR (trigger IN ('effect','publish','tunnel') AND event_id IS NULL AND synchronous_action IS NULL)),
    ADD CHECK ((trigger='publish' AND num_nonnulls(publisher_id,publication_id,subscription_id)=3 AND destination_version IS NOT NULL
                AND route_id IS NULL AND replay_id IS NULL AND source_delivery_id IS NULL)
        OR (trigger<>'publish' AND num_nonnulls(publisher_id,publication_id,subscription_id)=0)),
    ADD CHECK ((trigger='tunnel' AND num_nonnulls(tunnel_id,tunnel_binding_id)=2 AND destination_id IS NULL AND destination_version IS NULL
                AND route_id IS NULL AND replay_id IS NULL AND source_delivery_id IS NULL)
        OR (trigger<>'tunnel' AND num_nonnulls(tunnel_id,tunnel_binding_id)=0
            AND (destination_id IS NOT NULL OR connector_id IS NOT NULL))),
    ADD UNIQUE(workspace_id,publisher_id,publication_id,subscription_id);

CREATE TRIGGER fence_new_owner_claim BEFORE UPDATE OF status ON deliveries
FOR EACH ROW WHEN (NEW.trigger IN ('publish','tunnel') AND NEW.status='running' AND
    current_setting('wrongendpoint.effect_claim',true) IS DISTINCT FROM '1')
EXECUTE FUNCTION suppress_unreviewed_dispatch();

CREATE INDEX tunnel_due ON deliveries(workspace_id,tunnel_id,next_attempt_at,id) WHERE trigger='tunnel' AND status='pending';
CREATE INDEX publisher_subscription_history ON deliveries(workspace_id,publisher_id,subscription_id,id) WHERE trigger='publish';

CREATE TABLE tunnel_jobs (
    workspace_id uuid NOT NULL,
    id uuid NOT NULL,
    actor_kind text NOT NULL CHECK(actor_kind IN ('user','token')),
    actor_id uuid NOT NULL,
    session_id uuid,
    generation uuid NOT NULL,
    start_hash text NOT NULL,
    request_hash text NOT NULL,
    source_event_id uuid,
    source_version timestamptz,
    PRIMARY KEY(workspace_id,id),
    UNIQUE(workspace_id,actor_kind,actor_id,start_hash),
    FOREIGN KEY(workspace_id,id) REFERENCES deliveries(workspace_id,id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED
);

ALTER TABLE self_return_envelopes
    ALTER destination_id DROP NOT NULL,
    ALTER destination_revision DROP NOT NULL,
    ADD COLUMN tunnel_generation bigint,
    ADD CHECK ((destination_id IS NOT NULL AND destination_revision IS NOT NULL AND tunnel_generation IS NULL)
        OR (destination_id IS NULL AND destination_revision IS NULL AND tunnel_generation IS NOT NULL AND tunnel_generation>0));
