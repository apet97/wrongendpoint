ALTER TABLE workspaces ADD COLUMN outbound_root_limit integer NOT NULL DEFAULT 1024 CHECK(outbound_root_limit BETWEEN 1 AND 100000);

CREATE TABLE execution_roots (
    workspace_id uuid NOT NULL REFERENCES workspaces ON DELETE CASCADE,
    root_event_id uuid NOT NULL,
    transmissions integer NOT NULL CHECK(transmissions>0),
    allowance integer NOT NULL CHECK(allowance>0),
    PRIMARY KEY(workspace_id,root_event_id)
);

ALTER TABLE events ADD COLUMN execution_root_id uuid,
    ADD COLUMN execution_parent_id uuid,
    ADD COLUMN execution_root_origin text,
    DROP CONSTRAINT capture_actor_origin,
    ADD CHECK (num_nonnulls(execution_root_id,execution_parent_id,execution_root_origin)=CASE WHEN origin='self_return' THEN 3 ELSE 0 END),
    ADD CHECK (initiating_actor_kind IS NULL OR (initiating_actor_kind IN ('user','token') AND origin IN ('api','test','self_return')));
CREATE INDEX return_events_root ON events(workspace_id,execution_root_id) WHERE execution_root_id IS NOT NULL;

CREATE TABLE self_return_envelopes (
    digest text PRIMARY KEY,
    workspace_id uuid NOT NULL,
    destination_id uuid NOT NULL,
    destination_revision bigint NOT NULL,
    endpoint_id uuid NOT NULL,
    attempt_id uuid NOT NULL UNIQUE REFERENCES delivery_attempts ON DELETE CASCADE,
    generation uuid NOT NULL,
    return_host text NOT NULL,
    endpoint_method text NOT NULL,
    content_type text NOT NULL,
    body_digest text NOT NULL,
    expires_at timestamptz NOT NULL,
    FOREIGN KEY(workspace_id,destination_id) REFERENCES destinations(workspace_id,id) ON DELETE CASCADE,
    FOREIGN KEY(workspace_id,endpoint_id) REFERENCES endpoints(workspace_id,id) ON DELETE CASCADE
);
CREATE INDEX return_envelope_expiry ON self_return_envelopes(expires_at);

CREATE OR REPLACE FUNCTION destination_proven(verified timestamptz, method text, proof bigint, revision bigint)
RETURNS boolean LANGUAGE sql STABLE AS $$
    SELECT verified IS NOT NULL AND method IN ('challenge','well_known','local_enrollment')
        AND proof IS NOT NULL AND proof = revision
        AND verified <= statement_timestamp()
        AND verified > statement_timestamp() - interval '720 hours'
$$;
