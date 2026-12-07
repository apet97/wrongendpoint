ALTER TABLE destinations ADD COLUMN proof_revision bigint;

CREATE FUNCTION destination_proven(verified timestamptz, method text, proof bigint, revision bigint)
RETURNS boolean LANGUAGE sql STABLE AS $$
    SELECT verified IS NOT NULL AND method IN ('challenge','well_known')
        AND proof IS NOT NULL AND proof = revision
        AND verified <= statement_timestamp()
        AND verified > statement_timestamp() - interval '720 hours'
$$;

CREATE TABLE verification_usage (
    workspace_id uuid PRIMARY KEY REFERENCES workspaces ON DELETE CASCADE,
    window_start timestamptz NOT NULL,
    sends integer NOT NULL CHECK (sends > 0)
);
ALTER TABLE destination_state
    ADD COLUMN verification_window_start timestamptz,
    ADD COLUMN verification_sends integer NOT NULL DEFAULT 0 CHECK (verification_sends >= 0);

CREATE OR REPLACE FUNCTION advance_dispatch_version() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    NEW.dispatch_version := OLD.dispatch_version + 1;
    IF NEW.url IS DISTINCT FROM OLD.url OR NEW.auth_type IS DISTINCT FROM OLD.auth_type
        OR NEW.auth_ciphertext IS DISTINCT FROM OLD.auth_ciphertext THEN
        NEW.verified_at := NULL;
        NEW.verification_method := '';
        NEW.proof_revision := NULL;
    END IF;
    RETURN NEW;
END;
$$;
