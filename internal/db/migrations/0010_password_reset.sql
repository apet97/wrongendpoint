CREATE TABLE password_reset_links (
    id uuid PRIMARY KEY,
    token_hash bytea UNIQUE,
    user_id uuid REFERENCES users(id) ON DELETE SET NULL,
    issued_by uuid REFERENCES users(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    used_at timestamptz,
    revoked_at timestamptz,
    issue_request_id text NOT NULL,
    use_request_id text
);
CREATE INDEX password_reset_by_user ON password_reset_links(user_id) WHERE token_hash IS NOT NULL;
CREATE INDEX password_reset_history ON password_reset_links(created_at DESC, id DESC);
