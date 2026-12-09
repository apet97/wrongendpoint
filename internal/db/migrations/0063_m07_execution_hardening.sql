ALTER TABLE deliveries ADD COLUMN workflow_result_authorized boolean NOT NULL DEFAULT false;
CREATE INDEX workflow_connector_workspace_ready ON deliveries(workspace_id,next_attempt_at,id)
WHERE trigger='workflow' AND connector_id IS NOT NULL AND status='pending';

ALTER TABLE workflow_runs ADD COLUMN protected_connector_result boolean NOT NULL DEFAULT false;
UPDATE workflow_runs root SET protected_connector_result=true
FROM workflow_runs r JOIN workflow_steps st ON (st.workspace_id,st.run_id)=(r.workspace_id,r.id)
JOIN deliveries d ON (d.workspace_id,d.id)=(st.workspace_id,st.delivery_id)
JOIN connector_bindings b ON (b.workspace_id,b.id)=(d.workspace_id,d.connector_id)
WHERE (root.workspace_id,root.id)=(r.workspace_id,r.root_id) AND b.document ? 'secret_id'
    AND EXISTS (SELECT FROM delivery_attempts a WHERE (a.workspace_id,a.delivery_id)=(d.workspace_id,d.id)
        AND a.transmission_reserved_at IS NOT NULL);

-- Recover only never-started work that was stopped by a held connector.
-- Explicit cancellation and started steps remain fenced.
UPDATE workflow_steps st SET status='pending'
FROM workflow_runs r JOIN workflow_runs root ON (root.workspace_id,root.id)=(r.workspace_id,r.root_id)
WHERE (st.workspace_id,st.run_id)=(r.workspace_id,r.id) AND r.status='held' AND root.status='held'
  AND NOT root.cancel_requested AND NOT r.cancel_requested AND st.status='cancelled'
  AND num_nonnulls(st.delivery_id,st.child_id,st.publication_id)=0
  AND EXISTS(SELECT FROM workflow_runs h JOIN workflow_steps hs ON (hs.workspace_id,hs.run_id)=(h.workspace_id,h.id)
    JOIN deliveries d ON (d.workspace_id,d.id)=(hs.workspace_id,hs.delivery_id)
    WHERE (h.workspace_id,h.root_id)=(root.workspace_id,root.id) AND hs.status='held' AND d.connector_id IS NOT NULL);

ALTER TABLE test_matrix_runs
    ADD COLUMN actor_session uuid,
    ADD COLUMN generation uuid,
    ADD COLUMN claimed_at timestamptz,
    ADD COLUMN finished_at timestamptz,
    ADD COLUMN report_expired boolean NOT NULL DEFAULT false,
    ADD COLUMN receiver_operations uuid[] NOT NULL DEFAULT '{}',
    ADD CHECK (cardinality(receiver_operations)<=total);

-- A legacy running row might already have reserved receiver work. Never enqueue it again.
UPDATE test_matrix_runs SET status=CASE WHEN status='running' THEN 'incomplete' ELSE status END,
    finished_at=least(deadline_at,clock_timestamp());
CREATE INDEX test_matrix_ready ON test_matrix_runs(created_at,id)
WHERE status='running' AND claimed_at IS NULL;
CREATE INDEX test_matrix_finished ON test_matrix_runs(finished_at)
WHERE status<>'running' AND NOT report_expired;
DROP INDEX test_matrix_run_capacity;
CREATE INDEX test_matrix_run_capacity ON test_matrix_runs(workspace_id,created_at) WHERE NOT report_expired;
DROP INDEX test_matrix_run_retention;

CREATE TABLE test_suite_mock_revisions (
    workspace_id uuid NOT NULL,
    mock_id uuid NOT NULL,
    revision bigint NOT NULL,
    rules jsonb NOT NULL CHECK(jsonb_array_length(rules)<=500),
    rules_bytes bigint NOT NULL CHECK(rules_bytes BETWEEN 0 AND 8388608),
    PRIMARY KEY(workspace_id,mock_id,revision),
    FOREIGN KEY(workspace_id,mock_id) REFERENCES mocks(workspace_id,id) ON DELETE CASCADE
);

ALTER TABLE mock_environments ADD COLUMN suite_source_id uuid;

-- Preserve only epochs whose exact rules still exist at upgrade. Already
-- overwritten epochs cannot be reconstructed from a revision number.
INSERT INTO test_suite_mock_revisions(workspace_id,mock_id,revision,rules,rules_bytes)
SELECT m.workspace_id,m.id,m.rules_revision,r.rules,greatest(m.rules_bytes,octet_length(r.rules::text))
FROM mocks m
JOIN LATERAL (SELECT coalesce(jsonb_agg(to_jsonb(r) - 'workspace_id' - 'configuration_bytes' ORDER BY r.id),'[]') AS rules
    FROM mock_rules r WHERE (r.workspace_id,r.mock_id)=(m.workspace_id,m.id)) r ON true
WHERE m.profile='strict' AND jsonb_array_length(r.rules)<=500
  AND greatest(m.rules_bytes,octet_length(r.rules::text))<=8388608
  AND EXISTS (SELECT FROM test_suite_versions v,
      jsonb_array_elements(v.cases) WITH ORDINALITY p(pin,n)
      WHERE v.workspace_id=m.workspace_id AND pin->>'mock_revision'=m.rules_revision::text
      AND EXISTS (SELECT FROM test_cases c WHERE c.workspace_id=v.workspace_id
          AND c.id::text=(v.definition->'cases'->(p.n::integer-1))->>'test_case_id' AND c.target->>'id'=m.id::text));

UPDATE test_suite_versions v SET cases=coalesce((
    SELECT jsonb_agg(CASE WHEN c.id IS NOT NULL THEN p.pin || jsonb_build_object(
        'case',to_jsonb(c) - 'workspace_id' - 'sensitive_ciphertext',
        'header_revision',coalesce(encode(sha256(c.sensitive_ciphertext),'hex'),''))
        ELSE p.pin END ORDER BY p.n)
    FROM jsonb_array_elements(v.cases) WITH ORDINALITY p(pin,n)
    LEFT JOIN test_cases c ON c.workspace_id=v.workspace_id
      AND c.id::text=(v.definition->'cases'->(p.n::integer-1))->>'test_case_id'
      AND c.updated_at=(p.pin->>'updated_at')::timestamptz
      AND coalesce(c.request->>'query','')=''
      AND coalesce(c.signing->>'secret','')=''
), '[]');

-- Earlier fixtures could promote a request query credential into an ordinary
-- response field. No field-level scrub can prove those observations safe.
UPDATE stored_test_runs SET response=NULL,results='[]',status='error',duration_ms=0,
    error='Historical fixture output is protected.',response_protected=true
WHERE suite_fixture;
DELETE FROM test_suite_snapshots;
UPDATE test_matrix_runs r SET status='incomplete',cases=coalesce((
    SELECT jsonb_agg(CASE WHEN t.suite_fixture OR c ? 'snapshot' THEN
        (c - 'actual_sha256' - 'expected_sha256' - 'snapshot_revision') ||
        '{"status":"error","failure":"Historical fixture output is protected.","snapshot":"unavailable"}'
        ELSE c END ORDER BY n)
    FROM jsonb_array_elements(r.cases) WITH ORDINALITY p(c,n)
    LEFT JOIN stored_test_runs t ON t.workspace_id=r.workspace_id AND t.id::text=c->>'test_run_id'
), '[]')
WHERE EXISTS (SELECT FROM jsonb_array_elements(r.cases) c
    LEFT JOIN stored_test_runs t ON t.workspace_id=r.workspace_id AND t.id::text=c->>'test_run_id'
    WHERE t.suite_fixture OR c ? 'snapshot');
