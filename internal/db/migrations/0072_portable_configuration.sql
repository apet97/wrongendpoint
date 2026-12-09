CREATE TABLE configuration_versions (
    workspace_id uuid NOT NULL,
    environment_id uuid NOT NULL,
    version bigint NOT NULL CHECK (version>0),
    definition jsonb NOT NULL,
    bindings jsonb NOT NULL,
    source_environment_id uuid,
    source_version bigint,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY(workspace_id,environment_id,version),
    FOREIGN KEY(workspace_id,environment_id) REFERENCES environments(workspace_id,id) ON DELETE CASCADE
);

CREATE TABLE configuration_apply_receipts (
    workspace_id uuid NOT NULL,
    environment_id uuid NOT NULL,
    actor_id uuid NOT NULL,
    key_hash text NOT NULL,
    request_hash text NOT NULL,
    version bigint NOT NULL,
    changed boolean NOT NULL,
    expires_at timestamptz NOT NULL DEFAULT clock_timestamp()+interval '24 hours',
    PRIMARY KEY(workspace_id,environment_id,actor_id,key_hash),
    FOREIGN KEY(workspace_id,environment_id) REFERENCES environments(workspace_id,id) ON DELETE CASCADE
);
CREATE INDEX configuration_receipt_expiry ON configuration_apply_receipts(expires_at);

CREATE TABLE configuration_git_budget (
    workspace_id uuid PRIMARY KEY REFERENCES workspaces ON DELETE CASCADE,
    available_at timestamptz NOT NULL
);
