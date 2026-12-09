CREATE TABLE workflows (
    workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    revision bigint NOT NULL CHECK(revision>0),
    PRIMARY KEY(workspace_id,id)
);

CREATE TABLE workflow_versions (
    workspace_id uuid NOT NULL,
    workflow_id uuid NOT NULL,
    revision bigint NOT NULL CHECK(revision>0),
    name text NOT NULL,
    steps jsonb NOT NULL,
    PRIMARY KEY(workspace_id,workflow_id,revision),
    FOREIGN KEY(workspace_id,workflow_id) REFERENCES workflows(workspace_id,id) ON DELETE CASCADE
);

CREATE TABLE workflow_triggers (
    workspace_id uuid NOT NULL,
    workflow_id uuid NOT NULL,
    endpoint_id uuid NOT NULL,
    revision bigint NOT NULL CHECK(revision>0),
    enabled boolean NOT NULL,
    allow_unsigned boolean NOT NULL,
    allow_internal boolean NOT NULL,
    actor_kind text NOT NULL CHECK(actor_kind IN ('user','token')),
    actor_id uuid NOT NULL,
    actor_user_id uuid NOT NULL,
    PRIMARY KEY(workspace_id,workflow_id),
    FOREIGN KEY(workspace_id,workflow_id) REFERENCES workflows(workspace_id,id) ON DELETE CASCADE,
    FOREIGN KEY(workspace_id,endpoint_id) REFERENCES endpoints(workspace_id,id) ON DELETE CASCADE
);
CREATE INDEX workflow_trigger_endpoint ON workflow_triggers(workspace_id,endpoint_id) WHERE enabled;

CREATE TABLE workflow_capture_starts (
    workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    event_id uuid NOT NULL,
    workflow_id uuid NOT NULL,
    revision bigint NOT NULL,
    trigger_revision bigint NOT NULL,
    endpoint_id uuid NOT NULL,
    eligibility text NOT NULL CHECK(eligibility IN ('signed','unsigned','internal')),
    signature_policy jsonb,
    key_id uuid,
    key_generation bigint,
    initiator_kind text,
    initiator_id uuid,
    initiator_origin text CHECK(initiator_origin IN ('api','test')),
    actor_kind text NOT NULL CHECK(actor_kind IN ('user','token')),
    actor_id uuid NOT NULL,
    actor_user_id uuid NOT NULL,
    generation uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    run_id uuid NOT NULL,
    consumed_at timestamptz,
    PRIMARY KEY(workspace_id,event_id,workflow_id),
    CHECK ((eligibility='signed')=(num_nonnulls(key_id,key_generation)=2)),
    CHECK ((eligibility='internal')=(num_nonnulls(initiator_kind,initiator_id,initiator_origin)=3)),
    FOREIGN KEY(workspace_id,workflow_id,revision) REFERENCES workflow_versions(workspace_id,workflow_id,revision) ON DELETE CASCADE
);
CREATE INDEX workflow_capture_ready ON workflow_capture_starts(created_at,run_id) WHERE consumed_at IS NULL;
CREATE UNIQUE INDEX workflow_capture_run ON workflow_capture_starts(workspace_id,run_id);

CREATE TABLE workflow_schedules (
    workspace_id uuid NOT NULL,
    id uuid NOT NULL,
    workflow_id uuid NOT NULL,
    revision bigint NOT NULL CHECK(revision>0),
    name text NOT NULL,
    first_at timestamptz NOT NULL,
    every_seconds int NOT NULL CHECK(every_seconds BETWEEN 60 AND 2592000),
    next_at timestamptz NOT NULL,
    defer_until timestamptz,
    misfire text NOT NULL CHECK(misfire IN ('skip','once')),
    enabled boolean NOT NULL DEFAULT true,
    actor_kind text NOT NULL CHECK(actor_kind IN ('user','token')),
    actor_id uuid NOT NULL,
    actor_user_id uuid NOT NULL,
    PRIMARY KEY(workspace_id,id),
    FOREIGN KEY(workspace_id,workflow_id,revision) REFERENCES workflow_versions(workspace_id,workflow_id,revision) ON DELETE CASCADE
);
CREATE INDEX workflow_schedule_due ON workflow_schedules(next_at,id) WHERE enabled;

CREATE TABLE workflow_runs (
    workspace_id uuid NOT NULL,
    id uuid NOT NULL,
    workflow_id uuid NOT NULL,
    revision bigint NOT NULL,
    root_id uuid NOT NULL,
    parent_id uuid,
    depth int NOT NULL CHECK(depth BETWEEN 0 AND 4),
    source text NOT NULL CHECK(source IN ('manual','capture','schedule','subflow')),
    source_event_id uuid,
    schedule_id uuid,
    scheduled_for timestamptz,
    actor_kind text NOT NULL CHECK(actor_kind IN ('user','token')),
    actor_id uuid NOT NULL,
    actor_user_id uuid NOT NULL,
    start_key text,
    request_hash text,
    input jsonb,
    spent int NOT NULL DEFAULT 0 CHECK(spent BETWEEN 0 AND 32),
    remaining int NOT NULL CHECK(remaining BETWEEN 0 AND 32),
    remaining_children int NOT NULL CHECK(remaining_children BETWEEN 0 AND 16),
    generation uuid NOT NULL,
    status text NOT NULL CHECK(status IN ('running','waiting','succeeded','failed','cancelled','held','evidence_unavailable')),
    cancel_requested boolean NOT NULL DEFAULT false,
    next_tick timestamptz NOT NULL,
    created_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    completed_at timestamptz,
    PRIMARY KEY(workspace_id,id),
    FOREIGN KEY(workspace_id,workflow_id,revision) REFERENCES workflow_versions(workspace_id,workflow_id,revision),
    FOREIGN KEY(workspace_id,root_id) REFERENCES workflow_runs(workspace_id,id) ON DELETE CASCADE,
    FOREIGN KEY(workspace_id,parent_id) REFERENCES workflow_runs(workspace_id,id) ON DELETE CASCADE,
    UNIQUE(workspace_id,schedule_id,scheduled_for),
    UNIQUE(workspace_id,workflow_id,actor_kind,actor_id,start_key)
);
CREATE INDEX workflow_run_ready ON workflow_runs(next_tick,id) WHERE status IN ('running','waiting');
CREATE INDEX workflow_run_root ON workflow_runs(workspace_id,root_id);
CREATE INDEX workflow_run_history ON workflow_runs(workspace_id,workflow_id,created_at DESC,id DESC);
CREATE INDEX workflow_run_expires ON workflow_runs(expires_at) WHERE input IS NOT NULL;

CREATE TABLE workflow_steps (
    workspace_id uuid NOT NULL,
    run_id uuid NOT NULL,
    step_id text NOT NULL,
    iteration int NOT NULL DEFAULT 1 CHECK(iteration BETWEEN 1 AND 8),
    status text NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','waiting','blocked','running','succeeded','skipped','failed','cancelled','held','evidence_unavailable')),
    ready_at timestamptz,
    delivery_id uuid,
    child_id uuid,
    approval_user_id uuid,
    approval_session_id uuid,
    approval_expires_at timestamptz,
    PRIMARY KEY(workspace_id,run_id,step_id,iteration),
    FOREIGN KEY(workspace_id,run_id) REFERENCES workflow_runs(workspace_id,id) ON DELETE CASCADE,
    UNIQUE(workspace_id,delivery_id),
    CHECK(num_nonnulls(approval_user_id,approval_session_id,approval_expires_at) IN (0,3))
);
CREATE INDEX workflow_run_approval ON workflow_steps(workspace_id,run_id) WHERE approval_user_id IS NOT NULL;

-- Keep the original endpoint-send operation bound while an eligible
-- consumer can still start or finish work. The existing capture trigger
-- separately protects deliveries and their upgrade holds.
CREATE FUNCTION preserve_workflow_capture_start() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS(SELECT FROM workspaces WHERE id=OLD.workspace_id) THEN RETURN OLD; END IF;
    IF EXISTS (SELECT FROM workflow_capture_starts c LEFT JOIN workflow_runs r
        ON (r.workspace_id,r.id)=(c.workspace_id,c.run_id)
        WHERE c.workspace_id=OLD.workspace_id AND c.event_id=OLD.capture_event_id
          AND (c.consumed_at IS NULL OR (r.id IS NOT NULL AND
            (r.completed_at IS NULL OR r.completed_at>=clock_timestamp()-interval '24 hours'))))
    THEN RETURN NULL; END IF;
    RETURN OLD;
END
$$;
CREATE TRIGGER preserve_workflow_capture_start BEFORE DELETE ON idempotency_keys
FOR EACH ROW WHEN (OLD.capture_event_id IS NOT NULL) EXECUTE FUNCTION preserve_workflow_capture_start();
