CREATE TABLE monitors (
    workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    name text NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    kind text NOT NULL CHECK (kind IN ('synthetic','heartbeat')),
    schedule_id uuid,
    heartbeat_seconds integer CHECK (heartbeat_seconds BETWEEN 10 AND 2592000),
    heartbeat_digest text UNIQUE,
    heartbeat_due timestamptz,
    tls_warning_days integer NOT NULL DEFAULT 0 CHECK (tls_warning_days BETWEEN 0 AND 90),
    incident_window_seconds integer NOT NULL CHECK (incident_window_seconds BETWEEN 60 AND 86400),
    enabled boolean NOT NULL DEFAULT true,
    PRIMARY KEY (workspace_id,id),
    UNIQUE (workspace_id,schedule_id),
    FOREIGN KEY (workspace_id,schedule_id) REFERENCES workflow_schedules(workspace_id,id) ON DELETE CASCADE,
    CHECK ((kind='synthetic' AND schedule_id IS NOT NULL AND num_nonnulls(heartbeat_seconds,heartbeat_digest,heartbeat_due)=0)
        OR (kind='heartbeat' AND schedule_id IS NULL AND num_nonnulls(heartbeat_seconds,heartbeat_digest)=2 AND tls_warning_days=0))
);
CREATE INDEX monitors_heartbeat_due ON monitors(heartbeat_due,id) WHERE kind='heartbeat' AND enabled AND heartbeat_due IS NOT NULL;

CREATE TABLE monitor_maintenance (
    workspace_id uuid NOT NULL,
    monitor_id uuid NOT NULL,
    id uuid NOT NULL,
    starts_at timestamptz NOT NULL,
    ends_at timestamptz NOT NULL,
    PRIMARY KEY (workspace_id,monitor_id,id),
    FOREIGN KEY (workspace_id,monitor_id) REFERENCES monitors(workspace_id,id) ON DELETE CASCADE,
    CHECK (ends_at>starts_at AND ends_at<=starts_at+interval '30 days')
);

CREATE TABLE monitor_observations (
    workspace_id uuid NOT NULL,
    monitor_id uuid NOT NULL,
    id uuid NOT NULL,
    observed_at timestamptz NOT NULL,
    status text NOT NULL CHECK (status IN ('up','down','unknown')),
    reason text NOT NULL CHECK (reason IN ('passed','failed','incomplete','tls_expiring','tls_expired','tls_unavailable','heartbeat_received','heartbeat_overdue')),
    maintenance boolean NOT NULL,
    workflow_run_id uuid,
    certificate_expires_at timestamptz,
    PRIMARY KEY (workspace_id,monitor_id,id),
    UNIQUE (workspace_id,workflow_run_id),
    FOREIGN KEY (workspace_id,monitor_id) REFERENCES monitors(workspace_id,id) ON DELETE CASCADE
);
CREATE INDEX monitor_observation_history ON monitor_observations(workspace_id,monitor_id,observed_at DESC,id DESC);
CREATE INDEX monitor_observation_retention ON monitor_observations(observed_at);

CREATE TABLE status_pages (
    workspace_id uuid NOT NULL,
    monitor_id uuid NOT NULL,
    public_name text NOT NULL CHECK (length(public_name) BETWEEN 1 AND 100),
    capability_digest text NOT NULL UNIQUE,
    PRIMARY KEY (workspace_id,monitor_id),
    FOREIGN KEY (workspace_id,monitor_id) REFERENCES monitors(workspace_id,id) ON DELETE CASCADE
);

CREATE TABLE incidents (
    workspace_id uuid NOT NULL,
    id uuid NOT NULL,
    monitor_id uuid NOT NULL,
    opened_at timestamptz NOT NULL,
    group_until timestamptz NOT NULL,
    last_seen_at timestamptz NOT NULL,
    failures integer NOT NULL CHECK (failures>0),
    resolved_at timestamptz,
    PRIMARY KEY (workspace_id,id),
    FOREIGN KEY (workspace_id,monitor_id) REFERENCES monitors(workspace_id,id) ON DELETE CASCADE
);
CREATE INDEX incidents_monitor_window ON incidents(workspace_id,monitor_id,opened_at DESC);
CREATE INDEX incidents_retention ON incidents(last_seen_at);

CREATE TABLE incident_timeline (
    workspace_id uuid NOT NULL,
    incident_id uuid NOT NULL,
    id uuid NOT NULL,
    at timestamptz NOT NULL DEFAULT clock_timestamp(),
    kind text NOT NULL CHECK(kind IN ('opened','failure','resolved','reopened')),
    observation_id uuid,
    actor_id uuid,
    PRIMARY KEY (workspace_id,incident_id,id),
    FOREIGN KEY (workspace_id,incident_id) REFERENCES incidents(workspace_id,id) ON DELETE CASCADE
);

ALTER TABLE alert_rules DROP CONSTRAINT alert_rules_kind_check;
ALTER TABLE alert_rules ADD COLUMN monitor_id uuid, ADD COLUMN monitor_destination_revision bigint;
ALTER TABLE alert_rules ADD FOREIGN KEY (workspace_id,monitor_id) REFERENCES monitors(workspace_id,id) ON DELETE CASCADE;
ALTER TABLE alert_rules ADD CHECK (kind IN ('destination_failing','dead_letters_over','queue_oldest_due_over','monitor_incident'));
ALTER TABLE alert_rules ADD CHECK ((monitor_id IS NOT NULL)=(kind='monitor_incident'));
ALTER TABLE alert_firings ADD COLUMN incident_id uuid;
-- Keep the deduplication key for as long as the incident can be considered for alerting.
CREATE TABLE incident_alerts (
    workspace_id uuid NOT NULL,
    incident_id uuid NOT NULL,
    rule_id uuid NOT NULL REFERENCES alert_rules(id) ON DELETE CASCADE,
    PRIMARY KEY (workspace_id,incident_id,rule_id),
    FOREIGN KEY (workspace_id,incident_id) REFERENCES incidents(workspace_id,id) ON DELETE CASCADE
);

ALTER TABLE delivery_attempts ADD COLUMN certificate_expires_at timestamptz;

ALTER TABLE replays ADD COLUMN is_sequence boolean NOT NULL DEFAULT false;

CREATE TABLE sequence_replay_items (
    workspace_id uuid NOT NULL,
    replay_id uuid NOT NULL,
    position int NOT NULL CHECK (position BETWEEN 1 AND 50),
    delivery_id uuid NOT NULL,
    event_id uuid NOT NULL,
    destination_id uuid NOT NULL,
    destination_revision bigint NOT NULL,
    environment_id uuid,
    environment_revision bigint,
    generation uuid NOT NULL,
    due_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    archived_status text CHECK (archived_status IN ('succeeded','dead','cancelled','held','evidence_unavailable','confirmed_received','confirmed_not_received')),
    settled_at timestamptz,
    transmission_id uuid,
    PRIMARY KEY (workspace_id,delivery_id),
    UNIQUE (workspace_id,replay_id,position),
    FOREIGN KEY (workspace_id,replay_id) REFERENCES replays(workspace_id,id) ON DELETE CASCADE,
    CHECK (num_nonnulls(environment_id,environment_revision) IN (0,2))
);
CREATE INDEX sequence_item_expiry ON sequence_replay_items(expires_at,delivery_id) WHERE archived_status IS NULL;
CREATE INDEX sequence_source_expiry ON sequence_replay_items(workspace_id,event_id,expires_at);
CREATE INDEX sequence_held_source ON sequence_replay_items(workspace_id,event_id,destination_id) WHERE archived_status='held';

ALTER TABLE deliveries ADD COLUMN sequence_replay_item uuid,
    ADD FOREIGN KEY (workspace_id,sequence_replay_item) REFERENCES sequence_replay_items(workspace_id,delivery_id) ON DELETE CASCADE,
    ADD CHECK (sequence_replay_item IS NULL OR (trigger='replay' AND sequence_replay_item=id AND max_attempts=1)),
    DROP CONSTRAINT deliveries_status_check,
    ADD CONSTRAINT deliveries_status_check CHECK (status IN ('pending','running','succeeded','dead','cancelled') OR
        (status='held' AND (trigger IN ('effect','synchronous','publish','tunnel','gateway','workflow')
          OR gateway_partition IS NOT NULL OR sequence_replay_item IS NOT NULL)));
CREATE INDEX sequence_delivery_owner ON deliveries(workspace_id,sequence_replay_item) WHERE sequence_replay_item IS NOT NULL;

-- A source may be deleted by retention, an endpoint cascade, or an explicit
-- deletion. Preserve only the disposition and wire identity in the receipt.
CREATE FUNCTION archive_sequence_delivery() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE reserved uuid;
BEGIN
    IF OLD.sequence_replay_item IS NULL THEN RETURN OLD; END IF;
    SELECT a.id INTO reserved FROM delivery_attempts a WHERE (a.workspace_id,a.delivery_id)=(OLD.workspace_id,OLD.id)
        AND a.transmission_reserved_at IS NOT NULL ORDER BY a.attempt DESC LIMIT 1;
    UPDATE sequence_replay_items SET
        archived_status=coalesce(archived_status,CASE
            WHEN OLD.status='held' OR (OLD.status='running' AND reserved IS NOT NULL) THEN 'held'
            WHEN OLD.last_error_kind='evidence_unavailable' OR OLD.status IN ('pending','running') THEN 'evidence_unavailable'
            ELSE OLD.status END),
        settled_at=CASE WHEN OLD.status='held' OR (OLD.status='running' AND reserved IS NOT NULL) THEN settled_at
            ELSE coalesce(settled_at,OLD.completed_at,clock_timestamp()) END,
        transmission_id=coalesce(transmission_id,reserved)
    WHERE (workspace_id,delivery_id)=(OLD.workspace_id,OLD.id);
    RETURN OLD;
END;
$$;
CREATE TRIGGER archive_sequence_delivery BEFORE DELETE ON deliveries FOR EACH ROW EXECUTE FUNCTION archive_sequence_delivery();

CREATE FUNCTION preserve_sequence_start() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT FROM workspaces WHERE id=OLD.workspace_id) AND EXISTS (
        SELECT FROM sequence_replay_items i LEFT JOIN deliveries d ON (d.workspace_id,d.id)=(i.workspace_id,i.delivery_id)
        WHERE (i.workspace_id,i.replay_id)=(OLD.workspace_id,OLD.replay_id)
          AND coalesce(i.settled_at,d.completed_at,'infinity')>=clock_timestamp()-interval '24 hours'
    ) THEN RETURN NULL; END IF;
    RETURN OLD;
END;
$$;
CREATE TRIGGER preserve_sequence_start BEFORE DELETE ON idempotency_keys
FOR EACH ROW WHEN (OLD.replay_id IS NOT NULL) EXECUTE FUNCTION preserve_sequence_start();
