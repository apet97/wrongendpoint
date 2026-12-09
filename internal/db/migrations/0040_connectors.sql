CREATE TABLE connector_bindings (
    id uuid NOT NULL,
    workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    action text NOT NULL CHECK (action IN ('http.post','postgres.insert','kafka.produce','nats.publish',
        'mqtt.publish','amqp.publish','s3.put','smtp.send','slack.webhook','pumble.webhook','teams.webhook','discord.webhook')),
    version integer NOT NULL CHECK (version=1),
    name text NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    generation uuid NOT NULL,
    issuer text NOT NULL,
    document jsonb NOT NULL,
    expires_at timestamptz NOT NULL,
    revoked_at timestamptz,
    PRIMARY KEY (workspace_id,id)
);

-- Connector actions are synchronous owners of the shared attempt ledger.
-- The owner XOR keeps their rows unavailable to legacy delivery claim paths.
DO $$
DECLARE check_name name;
BEGIN
    SELECT conname INTO STRICT check_name FROM pg_constraint
    WHERE conrelid='deliveries'::regclass AND contype='c'
      AND pg_get_constraintdef(oid) LIKE '%source_delivery_id IS NULL%synchronous_action%alert.send%';
    EXECUTE format('ALTER TABLE deliveries DROP CONSTRAINT %I',check_name);
END
$$;
ALTER TABLE deliveries
    DROP CONSTRAINT deliveries_synchronous_identity,
    ALTER COLUMN destination_id DROP NOT NULL,
    ADD COLUMN connector_id uuid,
    ADD FOREIGN KEY (workspace_id,connector_id) REFERENCES connector_bindings(workspace_id,id),
    ADD CONSTRAINT deliveries_binding_owner CHECK (
        (connector_id IS NULL AND destination_id IS NOT NULL AND synchronous_action IS DISTINCT FROM 'connector.invoke')
        OR (connector_id IS NOT NULL AND destination_id IS NULL AND trigger='synchronous'
            AND synchronous_action IS NOT NULL AND synchronous_action='connector.invoke' AND max_attempts=1)),
    ADD CONSTRAINT deliveries_synchronous_owner CHECK (
        (trigger='synchronous' AND event_id IS NULL AND route_id IS NULL AND replay_id IS NULL
          AND source_delivery_id IS NULL AND synchronous_action IS NOT NULL
          AND synchronous_action IN ('destination.test','alert.send','connector.invoke'))
        OR (trigger<>'synchronous' AND event_id IS NOT NULL AND synchronous_action IS NULL)
        OR (trigger='effect' AND event_id IS NULL AND synchronous_action IS NULL)),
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
                   OR (synchronous_action='connector.invoke' AND synchronous_scope='connectors:invoke')))))));

CREATE INDEX connector_invocations_page ON deliveries(workspace_id,connector_id,id DESC) WHERE connector_id IS NOT NULL;
ALTER TABLE workspace_transmission_budget ADD COLUMN connector_bytes bigint NOT NULL DEFAULT 0 CHECK (connector_bytes>=0);
