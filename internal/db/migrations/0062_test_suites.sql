CREATE TABLE test_suites (
    workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    revision bigint NOT NULL CHECK (revision BETWEEN 1 AND 100),
    PRIMARY KEY(workspace_id,id)
);

CREATE TABLE test_suite_versions (
    workspace_id uuid NOT NULL,
    suite_id uuid NOT NULL,
    revision bigint NOT NULL CHECK (revision BETWEEN 1 AND 100),
    definition jsonb NOT NULL,
    cases jsonb NOT NULL,
    PRIMARY KEY(workspace_id,suite_id,revision),
    FOREIGN KEY(workspace_id,suite_id) REFERENCES test_suites(workspace_id,id) ON DELETE CASCADE
);

CREATE TABLE test_matrix_runs (
    workspace_id uuid NOT NULL,
    suite_id uuid NOT NULL,
    revision bigint NOT NULL,
    id uuid NOT NULL,
    actor_key text NOT NULL,
    start_hash text NOT NULL,
    status text NOT NULL CHECK(status IN ('running','passed','failed','incomplete')),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    deadline_at timestamptz NOT NULL,
    total int NOT NULL CHECK(total BETWEEN 1 AND 32),
    cases jsonb NOT NULL DEFAULT '[]',
    PRIMARY KEY(workspace_id,id),
    UNIQUE(workspace_id,suite_id,actor_key,start_hash),
    FOREIGN KEY(workspace_id,suite_id,revision) REFERENCES test_suite_versions(workspace_id,suite_id,revision) ON DELETE CASCADE
);

CREATE INDEX test_matrix_run_capacity ON test_matrix_runs(workspace_id,created_at);
CREATE INDEX test_matrix_run_retention ON test_matrix_runs(created_at);

CREATE TABLE test_suite_snapshots (
    workspace_id uuid NOT NULL,
    suite_id uuid NOT NULL,
    suite_revision bigint NOT NULL,
    row_name text NOT NULL,
    case_name text NOT NULL,
    revision bigint NOT NULL CHECK (revision>0),
    sha256 text NOT NULL,
    document text NOT NULL CHECK(octet_length(document)<=8192),
    PRIMARY KEY(workspace_id,suite_id,suite_revision,row_name,case_name),
    FOREIGN KEY(workspace_id,suite_id,suite_revision) REFERENCES test_suite_versions(workspace_id,suite_id,revision) ON DELETE CASCADE
);

ALTER TABLE mock_environments
    ADD COLUMN suite_expires_at timestamptz,
    ADD COLUMN suite_rules_revision bigint,
    ADD CHECK ((suite_expires_at IS NULL)=(suite_rules_revision IS NULL) AND (suite_expires_at IS NULL OR token IS NOT NULL));
CREATE INDEX mock_suite_expiry ON mock_environments(suite_expires_at) WHERE suite_expires_at IS NOT NULL;

ALTER TABLE stored_test_runs ADD COLUMN suite_fixture boolean NOT NULL DEFAULT false;
CREATE OR REPLACE VIEW visible_test_runs AS
SELECT id,workspace_id,test_case_id,test_name,runner,target_label,actor_label,created_at,capture_policy,
    coalesce(response_protected,unknown_receiver) AS response_protected,
    CASE WHEN unknown_receiver THEN 'error' ELSE status END AS status,
    CASE WHEN unknown_receiver THEN 0 ELSE duration_ms END AS duration_ms,
    CASE WHEN unknown_receiver THEN '[]'::jsonb ELSE results END AS results,
    CASE WHEN unknown_receiver THEN NULL ELSE response END AS response,
    CASE WHEN unknown_receiver THEN 'Historical receiver credentials are unknown. Response and assertions are protected.' ELSE error END AS error,
    suite_fixture
FROM (SELECT r.*, (response_protected IS NULL AND runner='server' AND target_label LIKE 'destination %') AS unknown_receiver
      FROM stored_test_runs r) classified;

CREATE OR REPLACE VIEW test_runs AS
SELECT id, workspace_id, test_case_id, test_name, status, runner, target_label, duration_ms,
       results, response, error, actor_label, created_at, capture_policy, response_protected, suite_fixture
FROM visible_test_runs;

CREATE OR REPLACE FUNCTION insert_visible_test_run() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO stored_test_runs (id, workspace_id, test_case_id, test_name, runner,
        target_label, actor_label, created_at, capture_policy, response_protected,
        status, duration_ms, results, response, error, suite_fixture)
    VALUES (NEW.id, NEW.workspace_id, NEW.test_case_id, NEW.test_name, NEW.runner,
        NEW.target_label, NEW.actor_label, NEW.created_at, NEW.capture_policy, NEW.response_protected,
        NEW.status, NEW.duration_ms, NEW.results, NEW.response, NEW.error, coalesce(NEW.suite_fixture,false));
    SELECT * INTO STRICT NEW FROM test_runs WHERE id=NEW.id;
    RETURN NEW;
END;
$$;
