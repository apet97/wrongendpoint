ALTER TABLE users ADD COLUMN mfa_enabled boolean NOT NULL DEFAULT false;
ALTER TABLE sessions ADD COLUMN mfa_verified boolean NOT NULL DEFAULT false;
ALTER TABLE workspaces ADD COLUMN require_mfa boolean NOT NULL DEFAULT false;

CREATE TABLE user_mfa (
    user_id uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    secret bytea NOT NULL,
    enrollment_session uuid,
    enrollment_until timestamptz,
    last_step bigint NOT NULL DEFAULT -1,
    challenge_hash bytea UNIQUE,
    challenge_until timestamptz,
    window_start timestamptz NOT NULL DEFAULT now(),
    failures integer NOT NULL DEFAULT 0 CHECK (failures >= 0)
);
CREATE TABLE mfa_recovery_codes (
    user_id uuid NOT NULL REFERENCES user_mfa(user_id) ON DELETE CASCADE,
    code_hash bytea NOT NULL,
    PRIMARY KEY (user_id, code_hash)
);
