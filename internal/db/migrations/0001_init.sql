-- WrongEndpoint initial schema.
-- Every tenant-owned table carries workspace_id. All application queries filter on it.
-- References between tenant-owned tables are composite foreign keys that include
-- workspace_id, so the database itself rejects any cross-workspace reference.

CREATE EXTENSION IF NOT EXISTS pg_trgm;

-- ---------------------------------------------------------------- identity

CREATE TABLE users (
    id                uuid PRIMARY KEY,
    email             text NOT NULL,
    name              text NOT NULL DEFAULT '',
    password_hash     text NOT NULL,
    is_instance_admin boolean NOT NULL DEFAULT false,
    is_demo           boolean NOT NULL DEFAULT false,
    disabled_at       timestamptz,
    created_at        timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX users_email_key ON users (lower(email));

CREATE TABLE sessions (
    id           uuid PRIMARY KEY,
    token_hash   bytea NOT NULL UNIQUE,
    user_id      uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    ip           text NOT NULL DEFAULT '',
    user_agent   text NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL
);
CREATE INDEX sessions_user_idx ON sessions (user_id);
CREATE INDEX sessions_expiry_idx ON sessions (expires_at);

CREATE TABLE workspaces (
    id                  uuid PRIMARY KEY,
    name                text NOT NULL,
    retention_days      integer NOT NULL DEFAULT 30 CHECK (retention_days BETWEEN 1 AND 3650),
    max_events          bigint NOT NULL DEFAULT 1000000 CHECK (max_events >= 0),
    max_storage_bytes   bigint NOT NULL DEFAULT 5368709120 CHECK (max_storage_bytes >= 0),
    max_body_bytes      integer NOT NULL DEFAULT 1048576 CHECK (max_body_bytes BETWEEN 1024 AND 33554432),
    max_endpoints       integer NOT NULL DEFAULT 100,
    max_destinations    integer NOT NULL DEFAULT 100,
    max_mocks           integer NOT NULL DEFAULT 100,
    ingest_rate_per_sec integer NOT NULL DEFAULT 100 CHECK (ingest_rate_per_sec BETWEEN 1 AND 100000),
    is_demo             boolean NOT NULL DEFAULT false,
    expires_at          timestamptz,
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now()
);

-- Soft usage counters. Updated in batches by the API process and reconciled by the janitor.
CREATE TABLE workspace_usage (
    workspace_id  uuid PRIMARY KEY REFERENCES workspaces (id) ON DELETE CASCADE,
    event_count   bigint NOT NULL DEFAULT 0,
    storage_bytes bigint NOT NULL DEFAULT 0,
    reconciled_at timestamptz
) WITH (fillfactor = 50);

CREATE TABLE memberships (
    workspace_id uuid NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    user_id      uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    role         text NOT NULL CHECK (role IN ('owner', 'admin', 'member', 'viewer')),
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, user_id)
);
CREATE INDEX memberships_user_idx ON memberships (user_id);

CREATE TABLE invitations (
    id           uuid PRIMARY KEY,
    workspace_id uuid NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    email        text NOT NULL,
    role         text NOT NULL CHECK (role IN ('admin', 'member', 'viewer')),
    token_hash   bytea NOT NULL UNIQUE,
    invited_by   uuid REFERENCES users (id) ON DELETE SET NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,
    accepted_at  timestamptz,
    revoked_at   timestamptz
);
CREATE INDEX invitations_ws_idx ON invitations (workspace_id);

CREATE TABLE api_tokens (
    id           uuid PRIMARY KEY,
    workspace_id uuid NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    user_id      uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    name         text NOT NULL,
    prefix       text NOT NULL,
    token_hash   bytea NOT NULL UNIQUE,
    scopes       text[] NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz,
    revoked_at   timestamptz,
    last_used_at timestamptz
);
CREATE INDEX api_tokens_ws_idx ON api_tokens (workspace_id);

CREATE TABLE audit_log (
    id           uuid PRIMARY KEY,
    workspace_id uuid NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    actor_type   text NOT NULL,            -- user | token | system
    actor_id     uuid,
    actor_label  text NOT NULL DEFAULT '',
    action       text NOT NULL,
    target_type  text NOT NULL DEFAULT '',
    target_id    text NOT NULL DEFAULT '',
    detail       jsonb NOT NULL DEFAULT '{}',
    ip           text NOT NULL DEFAULT '',
    request_id   text NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX audit_log_ws_idx ON audit_log (workspace_id, id DESC);

CREATE TABLE projects (
    id           uuid PRIMARY KEY,
    workspace_id uuid NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    name         text NOT NULL,
    description  text NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, name),
    UNIQUE (workspace_id, id)
);

CREATE TABLE idempotency_keys (
    workspace_id uuid NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    key          text NOT NULL,
    request_hash bytea NOT NULL,
    status       integer,
    response     bytea,
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, key)
);
CREATE INDEX idempotency_keys_age_idx ON idempotency_keys (created_at);

-- ---------------------------------------------------------------- inbox

CREATE TABLE endpoints (
    id                 uuid PRIMARY KEY,
    workspace_id       uuid NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    project_id         uuid,
    name               text NOT NULL,
    description        text NOT NULL DEFAULT '',
    token              text NOT NULL UNIQUE,
    response_status    integer NOT NULL DEFAULT 200 CHECK (response_status BETWEEN 100 AND 599),
    response_headers   jsonb NOT NULL DEFAULT '{}',
    response_body      text NOT NULL DEFAULT '',
    response_delay_ms  integer NOT NULL DEFAULT 0 CHECK (response_delay_ms BETWEEN 0 AND 30000),
    verification       jsonb NOT NULL DEFAULT '{"provider":"none"}',
    reject_invalid     boolean NOT NULL DEFAULT false,
    request_schema     jsonb,
    redaction          jsonb NOT NULL DEFAULT '{}',
    retention_days     integer CHECK (retention_days BETWEEN 1 AND 3650),
    max_body_bytes     integer CHECK (max_body_bytes BETWEEN 1024 AND 33554432),
    rate_limit_per_sec integer CHECK (rate_limit_per_sec BETWEEN 1 AND 100000),
    paused             boolean NOT NULL DEFAULT false,
    archived_at        timestamptz,
    created_by         uuid REFERENCES users (id) ON DELETE SET NULL,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, id),
    FOREIGN KEY (workspace_id, project_id) REFERENCES projects (workspace_id, id) ON DELETE SET NULL (project_id)
);

CREATE TABLE endpoint_secrets (
    id           uuid PRIMARY KEY,
    workspace_id uuid NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    endpoint_id  uuid NOT NULL,
    label        text NOT NULL DEFAULT '',
    ciphertext   bytea NOT NULL,
    hint         text NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz,
    FOREIGN KEY (workspace_id, endpoint_id) REFERENCES endpoints (workspace_id, id) ON DELETE CASCADE
);
CREATE INDEX endpoint_secrets_ep_idx ON endpoint_secrets (endpoint_id);

CREATE TABLE mocks (
    id              uuid PRIMARY KEY,
    workspace_id    uuid NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    project_id      uuid,
    name            text NOT NULL,
    description     text NOT NULL DEFAULT '',
    token           text NOT NULL UNIQUE,
    enabled         boolean NOT NULL DEFAULT true,
    record_requests boolean NOT NULL DEFAULT true,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, id),
    FOREIGN KEY (workspace_id, project_id) REFERENCES projects (workspace_id, id) ON DELETE SET NULL (project_id)
);

CREATE TABLE mock_rules (
    id            uuid PRIMARY KEY,
    workspace_id  uuid NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    mock_id       uuid NOT NULL,
    name          text NOT NULL DEFAULT '',
    enabled       boolean NOT NULL DEFAULT true,
    priority      integer NOT NULL DEFAULT 0,
    method        text NOT NULL DEFAULT '*',
    path          text NOT NULL,
    conditions    jsonb NOT NULL DEFAULT '{}',
    responses     jsonb NOT NULL DEFAULT '[]',
    sequence_mode text NOT NULL DEFAULT 'cycle' CHECK (sequence_mode IN ('cycle', 'hold_last', 'random')),
    hit_count     bigint NOT NULL DEFAULT 0,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (workspace_id, mock_id) REFERENCES mocks (workspace_id, id) ON DELETE CASCADE
);
CREATE INDEX mock_rules_mock_idx ON mock_rules (mock_id);

CREATE TABLE events (
    id                  uuid PRIMARY KEY,          -- UUIDv7, time ordered
    workspace_id        uuid NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    source              text NOT NULL CHECK (source IN ('endpoint', 'mock')),
    endpoint_id         uuid,
    mock_id             uuid,
    mock_rule_id        uuid,
    origin              text NOT NULL DEFAULT 'ingest', -- ingest | api | test | demo
    received_at         timestamptz NOT NULL,
    method              text NOT NULL,
    path                text NOT NULL,
    query               text NOT NULL DEFAULT '',
    headers             jsonb NOT NULL,            -- ordered [[name, value], ...] as received
    body                bytea NOT NULL,            -- original bytes, never modified
    body_size           integer NOT NULL,
    body_text           text,                      -- bounded UTF-8 copy used only for search
    content_type        text NOT NULL DEFAULT '',
    remote_addr         text NOT NULL DEFAULT '',
    host                text NOT NULL DEFAULT '',
    proto               text NOT NULL DEFAULT '',
    tls                 boolean NOT NULL DEFAULT false,
    user_agent          text NOT NULL DEFAULT '',
    request_id          text NOT NULL DEFAULT '',
    verification_status text NOT NULL DEFAULT 'none', -- none | valid | invalid | missing | expired | error
    verification        jsonb,
    schema_status       text NOT NULL DEFAULT 'none', -- none | valid | invalid | skipped
    schema_errors       jsonb,
    accepted            boolean NOT NULL DEFAULT true, -- false when the request was recorded but rejected
    response_status     integer NOT NULL DEFAULT 0,
    response_delay_ms   integer NOT NULL DEFAULT 0,
    route_count         integer NOT NULL DEFAULT 0,
    CHECK ((source = 'endpoint' AND endpoint_id IS NOT NULL) OR (source = 'mock' AND mock_id IS NOT NULL)),
    UNIQUE (workspace_id, id),
    FOREIGN KEY (workspace_id, endpoint_id) REFERENCES endpoints (workspace_id, id) ON DELETE CASCADE,
    FOREIGN KEY (workspace_id, mock_id) REFERENCES mocks (workspace_id, id) ON DELETE CASCADE
);
CREATE INDEX events_endpoint_idx ON events (endpoint_id, id DESC) WHERE endpoint_id IS NOT NULL;
CREATE INDEX events_mock_idx ON events (mock_id, id DESC) WHERE mock_id IS NOT NULL;
CREATE INDEX events_received_idx ON events (received_at);
CREATE INDEX events_body_trgm_idx ON events USING gin (body_text gin_trgm_ops);

-- ---------------------------------------------------------------- routing

CREATE TABLE destinations (
    id                  uuid PRIMARY KEY,
    workspace_id        uuid NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    project_id          uuid,
    name                text NOT NULL,
    description         text NOT NULL DEFAULT '',
    url                 text NOT NULL,
    auth_type           text NOT NULL DEFAULT 'none' CHECK (auth_type IN ('none', 'bearer', 'basic', 'header', 'hmac')),
    auth_ciphertext     bytea,
    auth_hint           text NOT NULL DEFAULT '',
    timeout_ms          integer NOT NULL DEFAULT 15000 CHECK (timeout_ms BETWEEN 100 AND 60000),
    max_concurrency     integer NOT NULL DEFAULT 5 CHECK (max_concurrency BETWEEN 1 AND 100),
    rate_limit_per_sec  double precision NOT NULL DEFAULT 0 CHECK (rate_limit_per_sec >= 0 AND rate_limit_per_sec <= 10000),
    retry_policy        jsonb NOT NULL DEFAULT '{}',
    paused              boolean NOT NULL DEFAULT false,
    verification_code   text NOT NULL,
    verified_at         timestamptz,
    verification_method text NOT NULL DEFAULT '',
    archived_at         timestamptz,
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, id),
    FOREIGN KEY (workspace_id, project_id) REFERENCES projects (workspace_id, id) ON DELETE SET NULL (project_id)
);

-- Narrow, frequently updated per-destination state. The row doubles as the claim lock
-- that serializes transitions into 'running' for one destination.
CREATE TABLE destination_state (
    destination_id       uuid PRIMARY KEY,
    workspace_id         uuid NOT NULL,
    rate_tat             timestamptz NOT NULL DEFAULT 'epoch',
    consecutive_failures integer NOT NULL DEFAULT 0,
    last_success_at      timestamptz,
    last_failure_at      timestamptz,
    last_error           text NOT NULL DEFAULT '',
    FOREIGN KEY (workspace_id, destination_id) REFERENCES destinations (workspace_id, id) ON DELETE CASCADE
) WITH (fillfactor = 50);

CREATE TABLE routes (
    id           uuid PRIMARY KEY,
    workspace_id uuid NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    endpoint_id  uuid NOT NULL,
    name         text NOT NULL,
    enabled      boolean NOT NULL DEFAULT true,
    position     integer NOT NULL DEFAULT 0,
    filter       jsonb NOT NULL DEFAULT '{}',
    transform    jsonb NOT NULL DEFAULT '{}',
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, id),
    FOREIGN KEY (workspace_id, endpoint_id) REFERENCES endpoints (workspace_id, id) ON DELETE CASCADE
);
CREATE INDEX routes_endpoint_idx ON routes (endpoint_id);

CREATE TABLE route_destinations (
    route_id       uuid NOT NULL,
    destination_id uuid NOT NULL,
    workspace_id   uuid NOT NULL,
    PRIMARY KEY (route_id, destination_id),
    FOREIGN KEY (workspace_id, route_id) REFERENCES routes (workspace_id, id) ON DELETE CASCADE,
    FOREIGN KEY (workspace_id, destination_id) REFERENCES destinations (workspace_id, id) ON DELETE CASCADE
);
CREATE INDEX route_destinations_dest_idx ON route_destinations (destination_id);

-- ---------------------------------------------------------------- delivery

CREATE TABLE replays (
    id             uuid PRIMARY KEY,
    workspace_id   uuid NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    kind           text NOT NULL CHECK (kind IN ('events', 'deliveries')),
    target         text NOT NULL CHECK (target IN ('routes', 'destination', 'original')),
    destination_id uuid,
    modified       boolean NOT NULL DEFAULT false,
    modifications  jsonb,
    note           text NOT NULL DEFAULT '',
    event_count    integer NOT NULL DEFAULT 0,
    delivery_count integer NOT NULL DEFAULT 0,
    actor_type     text NOT NULL DEFAULT 'user',
    actor_id       uuid,
    actor_label    text NOT NULL DEFAULT '',
    created_at     timestamptz NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, id),
    FOREIGN KEY (workspace_id, destination_id) REFERENCES destinations (workspace_id, id) ON DELETE SET NULL (destination_id)
);

CREATE TABLE deliveries (
    id                 uuid PRIMARY KEY,
    workspace_id       uuid NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    event_id           uuid NOT NULL,
    destination_id     uuid NOT NULL,
    route_id           uuid,
    replay_id          uuid,
    source_delivery_id uuid,                       -- provenance when replaying a delivery
    trigger            text NOT NULL CHECK (trigger IN ('route', 'replay')),
    status             text NOT NULL CHECK (status IN ('pending', 'running', 'succeeded', 'dead', 'cancelled')),
    attempt_count      integer NOT NULL DEFAULT 0,
    max_attempts       integer NOT NULL,
    next_attempt_at    timestamptz NOT NULL,
    deadline_at        timestamptz NOT NULL,
    lease_owner        text,
    lease_expires_at   timestamptz,
    transform          jsonb,                      -- snapshot of the route transform
    request_override   jsonb,                      -- explicit edits made by a replay
    body_override      bytea,
    last_status_code   integer,
    last_error         text NOT NULL DEFAULT '',
    last_error_kind    text NOT NULL DEFAULT '',
    manual_retries     integer NOT NULL DEFAULT 0,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    completed_at       timestamptz,
    CHECK ((status = 'running') = (lease_owner IS NOT NULL)),
    CHECK ((status = 'running') = (lease_expires_at IS NOT NULL)),
    UNIQUE (workspace_id, id),
    FOREIGN KEY (workspace_id, event_id) REFERENCES events (workspace_id, id) ON DELETE CASCADE,
    FOREIGN KEY (workspace_id, destination_id) REFERENCES destinations (workspace_id, id) ON DELETE CASCADE,
    FOREIGN KEY (workspace_id, route_id) REFERENCES routes (workspace_id, id) ON DELETE SET NULL (route_id),
    FOREIGN KEY (workspace_id, replay_id) REFERENCES replays (workspace_id, id) ON DELETE SET NULL (replay_id)
);
-- The claim index stays proportional to queue depth, not table size.
CREATE INDEX deliveries_claim_idx ON deliveries (destination_id, next_attempt_at, id) WHERE status = 'pending';
CREATE INDEX deliveries_running_idx ON deliveries (destination_id, lease_expires_at) WHERE status = 'running';
CREATE INDEX deliveries_ws_status_idx ON deliveries (workspace_id, status, id DESC);
CREATE INDEX deliveries_event_idx ON deliveries (event_id);
CREATE INDEX deliveries_dead_idx ON deliveries (destination_id, id DESC) WHERE status = 'dead';
CREATE INDEX deliveries_replay_idx ON deliveries (replay_id) WHERE replay_id IS NOT NULL;

CREATE TABLE delivery_attempts (
    id                 uuid PRIMARY KEY,
    workspace_id       uuid NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    delivery_id        uuid NOT NULL,
    attempt            integer NOT NULL,
    status             text NOT NULL CHECK (status IN ('running', 'succeeded', 'failed', 'lost')),
    worker_id          text NOT NULL DEFAULT '',
    started_at         timestamptz NOT NULL DEFAULT now(),
    finished_at        timestamptz,
    duration_ms        integer,
    request_method     text NOT NULL DEFAULT '',
    request_url        text NOT NULL DEFAULT '',
    request_headers    jsonb,
    request_body_size  integer NOT NULL DEFAULT 0,
    response_status    integer,
    response_headers   jsonb,
    response_body      bytea,
    response_truncated boolean NOT NULL DEFAULT false,
    remote_addr        text NOT NULL DEFAULT '',
    error_kind         text NOT NULL DEFAULT '',
    error_message      text NOT NULL DEFAULT '',
    will_retry         boolean NOT NULL DEFAULT false,
    UNIQUE (delivery_id, attempt),
    FOREIGN KEY (workspace_id, delivery_id) REFERENCES deliveries (workspace_id, id) ON DELETE CASCADE
);
CREATE INDEX delivery_attempts_ws_time_idx ON delivery_attempts (workspace_id, started_at);

-- ---------------------------------------------------------------- testing tools

CREATE TABLE test_cases (
    id              uuid PRIMARY KEY,
    workspace_id    uuid NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    project_id      uuid,
    name            text NOT NULL,
    description     text NOT NULL DEFAULT '',
    target          jsonb NOT NULL,
    request         jsonb NOT NULL,
    signing         jsonb,
    assertions      jsonb NOT NULL DEFAULT '[]',
    source_event_id uuid,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, id),
    FOREIGN KEY (workspace_id, project_id) REFERENCES projects (workspace_id, id) ON DELETE SET NULL (project_id)
);

CREATE TABLE test_runs (
    id           uuid PRIMARY KEY,
    workspace_id uuid NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    test_case_id uuid,
    test_name    text NOT NULL DEFAULT '',
    status       text NOT NULL CHECK (status IN ('passed', 'failed', 'error')),
    runner       text NOT NULL DEFAULT 'server',   -- server | cli
    target_label text NOT NULL DEFAULT '',
    duration_ms  integer NOT NULL DEFAULT 0,
    results      jsonb NOT NULL DEFAULT '[]',
    response     jsonb,
    error        text NOT NULL DEFAULT '',
    actor_label  text NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (workspace_id, test_case_id) REFERENCES test_cases (workspace_id, id) ON DELETE CASCADE
);
CREATE INDEX test_runs_ws_idx ON test_runs (workspace_id, id DESC);
CREATE INDEX test_runs_case_idx ON test_runs (test_case_id, id DESC);
