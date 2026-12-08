CREATE TABLE portable_reviews (
    workspace_id uuid NOT NULL REFERENCES workspaces ON DELETE CASCADE,
    kind text NOT NULL CHECK(kind IN ('endpoint','destination','route','mock','mock_rule','test_case')),
    resource_id uuid NOT NULL,
    parent_id uuid,
    fingerprint text NOT NULL CHECK(fingerprint ~ '^[a-f0-9]{64}$'),
    CHECK((kind='mock_rule')=(parent_id IS NOT NULL)),
    PRIMARY KEY(workspace_id,kind,resource_id)
);
