CREATE TABLE customer_contracts (
    workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    revision bigint NOT NULL CHECK (revision BETWEEN 1 AND 50),
    approved_revision bigint CHECK (approved_revision BETWEEN 1 AND revision),
    PRIMARY KEY (workspace_id,id)
);

CREATE TABLE customer_contract_revisions (
    workspace_id uuid NOT NULL,
    contract_id uuid NOT NULL,
    revision bigint NOT NULL,
    name text NOT NULL,
    approved_at timestamptz,
    document jsonb NOT NULL CHECK (octet_length(document::text)<=524288),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (workspace_id,contract_id,revision),
    FOREIGN KEY (workspace_id,contract_id) REFERENCES customer_contracts(workspace_id,id) ON DELETE CASCADE
);

CREATE TABLE customer_contract_bindings (
    workspace_id uuid NOT NULL,
    contract_id uuid NOT NULL,
    source text NOT NULL CHECK (source IN ('capture','proxy')),
    source_id uuid NOT NULL,
    allow_unsigned boolean NOT NULL DEFAULT false,
    PRIMARY KEY (workspace_id,source,source_id),
    FOREIGN KEY (workspace_id,contract_id) REFERENCES customer_contracts(workspace_id,id) ON DELETE CASCADE
);

CREATE TABLE customer_contract_observations (
    workspace_id uuid NOT NULL,
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    contract_id uuid NOT NULL,
    revision bigint NOT NULL,
    source text NOT NULL CHECK (source IN ('capture','proxy','consumer')),
    source_id uuid NOT NULL,
    evidence_id uuid NOT NULL,
    direction text NOT NULL CHECK (direction IN ('request','response')),
    finding jsonb,
    admitted_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    observed_at timestamptz,
    PRIMARY KEY (workspace_id,id),
    UNIQUE (workspace_id,contract_id,revision,source,evidence_id,direction),
    FOREIGN KEY (workspace_id,contract_id,revision)
        REFERENCES customer_contract_revisions(workspace_id,contract_id,revision) ON DELETE CASCADE,
    CHECK ((finding IS NULL)=(observed_at IS NULL))
);
CREATE INDEX customer_contract_pending ON customer_contract_observations (admitted_at,id) WHERE observed_at IS NULL;
CREATE INDEX customer_contract_history ON customer_contract_observations (workspace_id,contract_id,source,observed_at DESC,id DESC)
    WHERE observed_at IS NOT NULL;
CREATE INDEX customer_contract_history_expiry ON customer_contract_observations (observed_at) WHERE observed_at IS NOT NULL;

CREATE TABLE proxy_mock_conversions (
    workspace_id uuid NOT NULL,
    exchange_id uuid NOT NULL,
    mock_id uuid NOT NULL,
    rule_id uuid NOT NULL,
    route_id uuid NOT NULL,
    route_revision bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (workspace_id,exchange_id,mock_id),
    FOREIGN KEY (workspace_id,mock_id) REFERENCES mocks(workspace_id,id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX proxy_mock_conversion_rule ON proxy_mock_conversions (workspace_id,rule_id);
