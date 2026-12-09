ALTER TABLE mocks ADD COLUMN profile text NOT NULL DEFAULT 'dynamic' CHECK (profile IN ('strict','dynamic'));
ALTER TABLE mock_rules ADD COLUMN transition jsonb;

-- The default environment retains the original mock URL and sequence position.
-- Named environments have independent bearer URLs, pinned inputs and state.
CREATE TABLE mock_environments (
    workspace_id uuid NOT NULL,
    mock_id uuid NOT NULL,
    id uuid NOT NULL,
    token text UNIQUE,
    name text NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    pinned_clock timestamptz NOT NULL,
    pinned_id text NOT NULL CHECK (length(pinned_id) BETWEEN 1 AND 100),
    seed integer NOT NULL,
    sequences jsonb NOT NULL DEFAULT '{}',
    scenarios jsonb NOT NULL DEFAULT '{}',
    PRIMARY KEY (workspace_id,mock_id,id),
    FOREIGN KEY (workspace_id,mock_id) REFERENCES mocks(workspace_id,id) ON DELETE CASCADE,
    CHECK ((id=mock_id)=(token IS NULL)),
    CHECK (token IS NULL OR left(token,2)='f_')
);
INSERT INTO mock_environments(workspace_id,mock_id,id,name,pinned_clock,pinned_id,seed,sequences)
SELECT m.workspace_id,m.id,m.id,'Default','2000-01-01T00:00:00Z',m.id::text,0,
    coalesce((SELECT jsonb_object_agg(r.id::text,r.hit_count) FROM mock_rules r
        WHERE (r.workspace_id,r.mock_id)=(m.workspace_id,m.id) AND r.hit_count>0),'{}')
FROM mocks m;
