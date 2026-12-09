ALTER TABLE routes ADD COLUMN gateway jsonb NOT NULL DEFAULT '{"mode":"single"}',
    ADD COLUMN revision bigint NOT NULL DEFAULT 1;

DO $$
DECLARE check_name text;
BEGIN
    SELECT conname INTO STRICT check_name FROM pg_constraint
    WHERE conrelid='deliveries'::regclass AND contype='c' AND pg_get_constraintdef(oid) LIKE '%status%held%';
    EXECUTE format('ALTER TABLE deliveries DROP CONSTRAINT %I',check_name);
END
$$;

CREATE SEQUENCE gateway_admission_seq;
ALTER TABLE deliveries
    ADD COLUMN gateway_route_id uuid,
    ADD COLUMN gateway_partition text,
    ADD COLUMN gateway_seq bigint,
    ADD COLUMN gateway_priority smallint NOT NULL DEFAULT 0 CHECK (gateway_priority BETWEEN 0 AND 9),
    ADD COLUMN automation_generation uuid,
    DROP CONSTRAINT deliveries_trigger_check,
    DROP CONSTRAINT deliveries_synchronous_owner,
    ADD CONSTRAINT deliveries_trigger_check CHECK (trigger IN ('route','replay','effect','synchronous','publish','tunnel','gateway','workflow')),
    ADD CONSTRAINT deliveries_status_check CHECK (status IN ('pending','running','succeeded','dead','cancelled') OR
        (status='held' AND trigger IN ('effect','synchronous','publish','tunnel','gateway','workflow'))),
    ADD CONSTRAINT deliveries_synchronous_owner CHECK (
        (trigger='synchronous' AND event_id IS NULL AND route_id IS NULL AND replay_id IS NULL
            AND source_delivery_id IS NULL AND synchronous_action IS NOT NULL
            AND synchronous_action IN ('destination.test','alert.send','connector.invoke','http_client.run','proxy.forward','proxy.mirror'))
        OR (trigger IN ('route','replay') AND event_id IS NOT NULL AND synchronous_action IS NULL)
        OR (trigger IN ('effect','publish','tunnel','gateway','workflow') AND event_id IS NULL AND synchronous_action IS NULL)),
    ADD CONSTRAINT automation_delivery_owner CHECK (
        (trigger IN ('gateway','workflow'))=(automation_generation IS NOT NULL) AND
        (trigger NOT IN ('gateway','workflow') OR (destination_version IS NOT NULL AND route_id IS NULL
            AND replay_id IS NULL AND source_delivery_id IS NULL AND connector_id IS NULL)));

CREATE TRIGGER fence_automation_claim BEFORE UPDATE OF status ON deliveries
FOR EACH ROW WHEN (NEW.trigger IN ('gateway','workflow') AND NEW.status='running' AND
    current_setting('wrongendpoint.effect_claim',true) IS DISTINCT FROM '1')
EXECUTE FUNCTION suppress_unreviewed_dispatch();

-- Unaware reapers must not turn a reserved automation transmission into
-- pending work. The settlement owner marks the transaction explicitly.
CREATE TRIGGER fence_automation_settlement BEFORE UPDATE OF status ON deliveries
FOR EACH ROW WHEN (OLD.trigger IN ('gateway','workflow') AND OLD.status='running' AND NEW.status<>OLD.status AND
    current_setting('wrongendpoint.automation_settle',true) IS DISTINCT FROM '1')
EXECUTE FUNCTION suppress_unreviewed_dispatch();

-- Use UTC timestamp arithmetic so the priority ordering can use an
-- immutable index. Every retry re-enters the same ordering by its ready time.
CREATE INDEX gateway_priority_claim ON deliveries
    (destination_id, ((next_attempt_at AT TIME ZONE 'UTC') - make_interval(secs=>gateway_priority*5)), id)
WHERE status='pending';

CREATE INDEX gateway_active_owner ON deliveries(workspace_id,id)
WHERE trigger='gateway' AND status IN ('pending','running','held');

CREATE INDEX gateway_delivery_partition ON deliveries(destination_id,gateway_route_id,gateway_partition,gateway_seq)
WHERE gateway_partition IS NOT NULL AND status IN ('pending','running','held');

CREATE TABLE gateway_dedup (
    workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    route_id uuid NOT NULL,
    destination_id uuid NOT NULL,
    revision bigint NOT NULL,
    key_hash text NOT NULL,
    delivery_id uuid NOT NULL,
    expires_at timestamptz NOT NULL,
    PRIMARY KEY(workspace_id,route_id,destination_id,revision,key_hash)
);
CREATE INDEX gateway_dedup_expires ON gateway_dedup(expires_at);

CREATE TABLE gateway_groups (
    workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    route_id uuid NOT NULL,
    destination_id uuid NOT NULL,
    revision bigint NOT NULL,
    key_hash text NOT NULL,
    mode text NOT NULL CHECK(mode IN ('batch','count')),
    window_start timestamptz NOT NULL,
    window_end timestamptz NOT NULL,
    receiver_dedup boolean NOT NULL,
    member_limit int NOT NULL CHECK(member_limit BETWEEN 1 AND 4096),
    member_count int NOT NULL CHECK(member_count BETWEEN 0 AND member_limit),
    closed_at timestamptz,
    PRIMARY KEY(workspace_id,id)
);
CREATE UNIQUE INDEX gateway_group_window ON gateway_groups(workspace_id,route_id,destination_id,revision,key_hash,window_start)
WHERE mode='count' OR closed_at IS NULL;
CREATE INDEX gateway_flush ON gateway_groups(window_end) WHERE closed_at IS NULL;
CREATE INDEX gateway_group_retention ON gateway_groups(closed_at) WHERE closed_at IS NOT NULL;

CREATE TABLE gateway_dispositions (
    workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    event_id uuid NOT NULL,
    route_id uuid NOT NULL,
    destination_id uuid NOT NULL,
    revision bigint NOT NULL,
    delivery_id uuid,
    disposition text NOT NULL CHECK(disposition IN ('admitted','duplicate','late_after_close','invalid_key')),
    at timestamptz NOT NULL,
    PRIMARY KEY(workspace_id,id),
    UNIQUE(workspace_id,event_id,route_id,destination_id)
);
CREATE INDEX gateway_member ON gateway_dispositions(workspace_id,delivery_id,id) WHERE disposition='admitted';
CREATE INDEX gateway_disposition_retention ON gateway_dispositions(at);
