ALTER TABLE deliveries
    DROP CONSTRAINT deliveries_synchronous_owner,
    DROP CONSTRAINT deliveries_synchronous_identity,
    ADD CONSTRAINT deliveries_synchronous_owner CHECK (
        (trigger='synchronous' AND event_id IS NULL AND route_id IS NULL AND replay_id IS NULL
            AND source_delivery_id IS NULL AND synchronous_action IS NOT NULL
            AND synchronous_action IN ('destination.test','alert.send','connector.invoke','http_client.run','proxy.forward','proxy.mirror','performance.run','contract.verify'))
        OR (trigger IN ('route','replay') AND event_id IS NOT NULL AND synchronous_action IS NULL)
        OR (trigger IN ('effect','publish','tunnel','gateway','workflow') AND event_id IS NULL AND synchronous_action IS NULL)),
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
                    OR (synchronous_action='performance.run' AND synchronous_scope='performance:load')
                    OR (synchronous_action='contract.verify' AND synchronous_scope='contracts:verify')
                    OR (synchronous_action='proxy.forward' AND synchronous_scope='proxy:forward' AND synchronous_actor_kind='token')
                    OR (synchronous_action='proxy.mirror' AND synchronous_scope='proxy:mirror' AND synchronous_actor_kind='token')))))));

CREATE TABLE performance_grants (
    workspace_id uuid NOT NULL,
    destination_id uuid NOT NULL,
    destination_revision bigint NOT NULL,
    revision bigint NOT NULL DEFAULT 1,
    enabled boolean NOT NULL,
    method text NOT NULL CHECK (method IN ('POST','GET')),
    max_rate int NOT NULL CHECK (max_rate BETWEEN 1 AND 40),
    max_concurrency int NOT NULL CHECK (max_concurrency BETWEEN 1 AND 16),
    max_transmissions int NOT NULL CHECK (max_transmissions BETWEEN 1 AND 2000),
    PRIMARY KEY (workspace_id,destination_id),
    FOREIGN KEY (workspace_id,destination_id) REFERENCES destinations(workspace_id,id) ON DELETE CASCADE
);

CREATE TABLE performance_profiles (
    workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    revision bigint NOT NULL CHECK (revision BETWEEN 1 AND 100),
    PRIMARY KEY (workspace_id,id)
);

CREATE TABLE performance_profile_revisions (
    workspace_id uuid NOT NULL,
    profile_id uuid NOT NULL,
    revision bigint NOT NULL,
    definition jsonb NOT NULL,
    PRIMARY KEY (workspace_id,profile_id,revision),
    FOREIGN KEY (workspace_id,profile_id) REFERENCES performance_profiles(workspace_id,id) ON DELETE CASCADE
);

CREATE TABLE performance_runs (
    workspace_id uuid NOT NULL,
    id uuid NOT NULL,
    profile_id uuid NOT NULL,
    profile_revision bigint NOT NULL,
    profile jsonb NOT NULL,
    actor_kind text NOT NULL CHECK (actor_kind IN ('user','token')),
    actor_id uuid NOT NULL,
    session_id uuid,
    generation uuid NOT NULL,
    start_key text NOT NULL,
    starts_at timestamptz NOT NULL,
    stage_end_at timestamptz NOT NULL,
    completed_at timestamptz,
    cancelled boolean NOT NULL DEFAULT false,
    timing_rule text NOT NULL DEFAULT 'first_dispatch_to_observed_terminal_v1',
    PRIMARY KEY (workspace_id,id),
    UNIQUE (workspace_id,actor_kind,actor_id,start_key),
    FOREIGN KEY (workspace_id,profile_id,profile_revision) REFERENCES performance_profile_revisions(workspace_id,profile_id,revision) ON DELETE CASCADE
);
CREATE UNIQUE INDEX performance_active_workspace ON performance_runs(workspace_id) WHERE completed_at IS NULL;
CREATE INDEX performance_run_history ON performance_runs(workspace_id,profile_id,id DESC);
CREATE INDEX performance_run_expiry ON performance_runs(completed_at) WHERE completed_at IS NOT NULL;

CREATE TABLE performance_samples (
    workspace_id uuid NOT NULL,
    run_id uuid NOT NULL,
    ordinal int NOT NULL CHECK (ordinal BETWEEN 1 AND 1000),
    stage int NOT NULL CHECK (stage BETWEEN 0 AND 7),
    concurrency int NOT NULL CHECK (concurrency BETWEEN 1 AND 16),
    due_at timestamptz NOT NULL,
    dispatch_by timestamptz NOT NULL,
    admitted_at timestamptz,
    claim_until timestamptz,
    started_at timestamptz,
    finished_at timestamptz,
    duration_us bigint CHECK (duration_us>=0),
    queue_us bigint CHECK (queue_us>=0),
    permits int NOT NULL DEFAULT 0 CHECK (permits BETWEEN 0 AND 2),
    dispatches int NOT NULL DEFAULT 0 CHECK (dispatches BETWEEN 0 AND permits),
    physical_sends int NOT NULL DEFAULT 0 CHECK (physical_sends BETWEEN 0 AND dispatches),
    last_effect_id uuid,
    outcome text NOT NULL DEFAULT 'queued'
        CHECK (outcome IN ('queued','claimed','succeeded','failed','timeout','cancelled','refused','unknown')),
    PRIMARY KEY (workspace_id,run_id,ordinal),
    FOREIGN KEY (workspace_id,run_id) REFERENCES performance_runs(workspace_id,id) ON DELETE CASCADE,
    CHECK (duration_us IS NULL OR (started_at IS NOT NULL AND finished_at IS NOT NULL))
);
CREATE INDEX performance_samples_due ON performance_samples (due_at,run_id,ordinal) WHERE outcome='queued';
CREATE INDEX performance_sample_effect ON performance_samples(workspace_id,last_effect_id) WHERE last_effect_id IS NOT NULL;
CREATE INDEX performance_samples_claimed ON performance_samples (workspace_id,run_id,claim_until) WHERE outcome='claimed';
