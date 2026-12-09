ALTER TABLE endpoints ADD COLUMN expires_at timestamptz;

ALTER TABLE events ADD COLUMN exchange jsonb,
    ADD COLUMN exchange_response_state text CHECK (exchange_response_state IN ('available','pending','unknown','missing')),
    ADD COLUMN capture_eligibility text CHECK (capture_eligibility IN
        ('signed','unsigned','diagnostic','rejected','indeterminate'));

-- This is a payload-free admission receipt. Keeping it independently of
-- event retention lets the consumer settle a missing capture deterministically.
CREATE TABLE capture_observers (
    workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    endpoint_id uuid NOT NULL,
    name text NOT NULL,
    revision bigint NOT NULL DEFAULT 1,
    enabled boolean NOT NULL DEFAULT true,
    allow_unsigned boolean NOT NULL DEFAULT false,
    PRIMARY KEY (workspace_id,id),
    FOREIGN KEY (workspace_id,endpoint_id) REFERENCES endpoints(workspace_id,id) ON DELETE CASCADE
);
CREATE INDEX capture_observers_endpoint ON capture_observers(workspace_id,endpoint_id) WHERE enabled;

CREATE TABLE capture_observations (
    workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    event_id uuid NOT NULL,
    observer_id uuid NOT NULL,
    revision bigint NOT NULL,
    direction text NOT NULL CHECK (direction IN ('request','response')),
    admitted_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    observed_at timestamptz,
    disposition text CHECK (disposition IN ('observed','evidence_unavailable')),
    PRIMARY KEY(workspace_id,event_id,observer_id,revision,direction)
);
CREATE INDEX capture_observations_pending ON capture_observations(admitted_at) WHERE observed_at IS NULL;

CREATE TABLE capture_shares (
    workspace_id uuid NOT NULL,
    id uuid NOT NULL,
    event_id uuid NOT NULL,
    token_hash bytea NOT NULL UNIQUE,
    expires_at timestamptz NOT NULL,
    PRIMARY KEY(workspace_id,id),
    FOREIGN KEY(workspace_id,event_id) REFERENCES events(workspace_id,id) ON DELETE CASCADE
);
CREATE INDEX capture_shares_event ON capture_shares(workspace_id,event_id);

CREATE TABLE mapping_profiles (
    workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    name text NOT NULL,
    revision bigint NOT NULL DEFAULT 1,
    PRIMARY KEY(workspace_id,id)
);
CREATE TABLE mapping_revisions (
    workspace_id uuid NOT NULL,
    id uuid NOT NULL,
    revision bigint NOT NULL,
    name text NOT NULL,
    definition jsonb NOT NULL,
    PRIMARY KEY(workspace_id,id,revision),
    FOREIGN KEY(workspace_id,id) REFERENCES mapping_profiles(workspace_id,id) ON DELETE CASCADE
);

ALTER TABLE capture_shares ADD COLUMN policy_revision bigint NOT NULL;

ALTER TABLE events ADD COLUMN exchange_bytes integer NOT NULL DEFAULT 0 CHECK (exchange_bytes>=0),
    ADD COLUMN admitted_at timestamptz;

CREATE OR REPLACE FUNCTION enforce_capture_budget() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE reserved uuid;
BEGIN
    IF NOT capture_budget_active() THEN RETURN NULL; END IF;
    IF TG_OP='DELETE' THEN
        UPDATE workspace_usage SET event_count=greatest(0,event_count-1),
            storage_bytes=greatest(0,storage_bytes-OLD.body_size-OLD.exchange_bytes)
        WHERE workspace_id=OLD.workspace_id;
        RETURN NULL;
    END IF;
    UPDATE workspace_usage u SET event_count=u.event_count+1,storage_bytes=u.storage_bytes+NEW.body_size+NEW.exchange_bytes
    FROM workspaces w WHERE u.workspace_id=NEW.workspace_id AND w.id=u.workspace_id
        AND (w.max_events=0 OR u.event_count<w.max_events)
        AND (w.max_storage_bytes=0 OR u.storage_bytes+NEW.body_size+NEW.exchange_bytes<=w.max_storage_bytes)
    RETURNING u.workspace_id INTO reserved;
    IF reserved IS NULL THEN
        RAISE EXCEPTION 'workspace capture budget exhausted' USING ERRCODE='23514',CONSTRAINT='capture_budget';
    END IF;
    RETURN NULL;
END;
$$;
