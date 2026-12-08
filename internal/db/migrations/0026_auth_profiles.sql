CREATE TABLE environments (
    workspace_id uuid NOT NULL REFERENCES workspaces ON DELETE CASCADE,
    id uuid NOT NULL PRIMARY KEY,
    name text NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    UNIQUE (workspace_id,id),
    UNIQUE (workspace_id,name)
);
CREATE TABLE environment_secrets (
    workspace_id uuid NOT NULL,
    environment_id uuid NOT NULL,
    id uuid NOT NULL PRIMARY KEY,
    name text NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    revision bigint NOT NULL DEFAULT 1 CHECK (revision>0),
    auth_type text NOT NULL CHECK (auth_type IN ('bearer','basic','header','hmac')),
    ciphertext bytea NOT NULL,
    revoked_at timestamptz,
    UNIQUE (workspace_id,environment_id,id),
    UNIQUE (workspace_id,environment_id,name),
    FOREIGN KEY (workspace_id,environment_id) REFERENCES environments(workspace_id,id) ON DELETE CASCADE
);
CREATE TABLE auth_profiles (
    workspace_id uuid NOT NULL,
    environment_id uuid NOT NULL,
    id uuid NOT NULL PRIMARY KEY,
    name text NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    revision bigint NOT NULL DEFAULT 1 CHECK (revision>0),
    secret_id uuid NOT NULL,
    secret_revision bigint NOT NULL CHECK (secret_revision>0),
    origin text NOT NULL,
    action text NOT NULL CHECK (action='destination.test'),
    revoked_at timestamptz,
    UNIQUE (workspace_id,name),
    FOREIGN KEY (workspace_id,environment_id,secret_id)
        REFERENCES environment_secrets(workspace_id,environment_id,id) ON DELETE CASCADE
);
CREATE INDEX auth_profiles_secret ON auth_profiles(workspace_id,environment_id,secret_id);

CREATE FUNCTION check_environment_secret_key() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM enforce_encryption_key(NEW.ciphertext);
    RETURN NEW;
END;
$$;
CREATE TRIGGER check_environment_encryption_key BEFORE INSERT OR UPDATE OF ciphertext ON environment_secrets
FOR EACH ROW EXECUTE FUNCTION check_environment_secret_key();
CREATE INDEX environment_secret_keys ON environment_secrets(ciphertext_key_id(ciphertext),id);

CREATE TRIGGER invalidate_environment_approvals AFTER INSERT OR DELETE OR UPDATE ON environments
FOR EACH ROW EXECUTE FUNCTION invalidate_action_approvals();
CREATE TRIGGER invalidate_profile_approvals AFTER INSERT OR DELETE OR UPDATE ON auth_profiles
FOR EACH ROW EXECUTE FUNCTION invalidate_action_approvals();
CREATE TRIGGER invalidate_environment_secret_approvals AFTER INSERT OR DELETE OR UPDATE OF revision,revoked_at ON environment_secrets
FOR EACH ROW EXECUTE FUNCTION invalidate_action_approvals();
