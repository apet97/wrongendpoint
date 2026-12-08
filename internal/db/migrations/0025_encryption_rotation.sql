CREATE TABLE encryption_state (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    active_key integer NOT NULL CHECK (active_key >= 0)
);
INSERT INTO encryption_state(active_key) VALUES (0);

CREATE FUNCTION ciphertext_key_id(c bytea) RETURNS integer
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
    SELECT CASE WHEN octet_length(c) >= 29 THEN
        CASE WHEN get_byte(c,0)=1 THEN 0
             WHEN get_byte(c,0)=2 AND octet_length(c)>=33 THEN
                 CASE WHEN get_byte(c,1)<128 THEN
                     nullif((get_byte(c,1)<<24)|(get_byte(c,2)<<16)|(get_byte(c,3)<<8)|get_byte(c,4),0)
                 END
        END
    END
$$;

-- Inspect only the changed ciphertext. The share lock keeps the write and
-- active key switch in one serial order, including commits on old replicas.
CREATE FUNCTION enforce_encryption_key(cipher bytea) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE expected integer;
BEGIN
    IF cipher IS NULL THEN RETURN; END IF;
    PERFORM pg_advisory_xact_lock_shared(917431,hashtext(current_schema()));
    SELECT active_key INTO STRICT expected FROM encryption_state;
    IF expected <> 0 AND ciphertext_key_id(cipher) IS DISTINCT FROM expected THEN
        RAISE EXCEPTION 'ciphertext uses a stale encryption key' USING ERRCODE='23514';
    END IF;
END;
$$;

CREATE FUNCTION check_owned_ciphertext() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE encrypted bytea;
BEGIN
    -- These smaller owners each have one ciphertext. Row identifiers are not
    -- included in the error or audit record.
    CASE TG_TABLE_NAME
        WHEN 'endpoint_secrets' THEN encrypted := NEW.ciphertext;
        WHEN 'destinations' THEN encrypted := NEW.auth_ciphertext;
        WHEN 'test_cases' THEN encrypted := NEW.sensitive_ciphertext;
        WHEN 'user_mfa' THEN encrypted := NEW.secret;
        WHEN 'oidc_logins' THEN encrypted := NEW.verifier_secret;
    END CASE;
    PERFORM enforce_encryption_key(encrypted);
    RETURN NEW;
END;
$$;

CREATE TRIGGER check_endpoint_encryption_key BEFORE INSERT OR UPDATE OF ciphertext ON endpoint_secrets
FOR EACH ROW EXECUTE FUNCTION check_owned_ciphertext();
CREATE TRIGGER check_destination_encryption_key BEFORE INSERT OR UPDATE OF auth_ciphertext ON destinations
FOR EACH ROW EXECUTE FUNCTION check_owned_ciphertext();
CREATE TRIGGER check_test_encryption_key BEFORE INSERT OR UPDATE OF sensitive_ciphertext ON test_cases
FOR EACH ROW EXECUTE FUNCTION check_owned_ciphertext();
CREATE TRIGGER check_mfa_encryption_key BEFORE INSERT OR UPDATE OF secret ON user_mfa
FOR EACH ROW EXECUTE FUNCTION check_owned_ciphertext();
CREATE TRIGGER check_oidc_encryption_key BEFORE INSERT OR UPDATE OF verifier_secret ON oidc_logins
FOR EACH ROW EXECUTE FUNCTION check_owned_ciphertext();

CREATE FUNCTION check_sealed_event_key() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='INSERT' THEN
        PERFORM enforce_encryption_key(NEW.sealed_meta);
        PERFORM enforce_encryption_key(NEW.sealed_details);
        PERFORM enforce_encryption_key(NEW.body);
    ELSE
        IF NEW.sealed_meta IS DISTINCT FROM OLD.sealed_meta THEN PERFORM enforce_encryption_key(NEW.sealed_meta); END IF;
        IF NEW.sealed_details IS DISTINCT FROM OLD.sealed_details THEN PERFORM enforce_encryption_key(NEW.sealed_details); END IF;
        IF NEW.body IS DISTINCT FROM OLD.body THEN PERFORM enforce_encryption_key(NEW.body); END IF;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER check_event_encryption_key BEFORE INSERT OR UPDATE OF sealed_meta,sealed_details,body ON events
FOR EACH ROW WHEN (NEW.sealed_meta IS NOT NULL) EXECUTE FUNCTION check_sealed_event_key();

CREATE INDEX endpoint_secret_keys ON endpoint_secrets(ciphertext_key_id(ciphertext),id);
CREATE INDEX destination_auth_keys ON destinations(ciphertext_key_id(auth_ciphertext),id) WHERE auth_ciphertext IS NOT NULL;
CREATE INDEX saved_header_keys ON test_cases(ciphertext_key_id(sensitive_ciphertext),id) WHERE sensitive_ciphertext IS NOT NULL;
CREATE INDEX mfa_secret_keys ON user_mfa(ciphertext_key_id(secret),user_id);
CREATE INDEX oidc_verifier_keys ON oidc_logins(ciphertext_key_id(verifier_secret),state_hash);
CREATE INDEX event_summary_keys ON events(ciphertext_key_id(sealed_meta),id) WHERE sealed_meta IS NOT NULL;
CREATE INDEX event_detail_keys ON events(ciphertext_key_id(sealed_details),id) WHERE sealed_meta IS NOT NULL;
CREATE INDEX event_body_keys ON events(ciphertext_key_id(body),id) WHERE sealed_meta IS NOT NULL;

-- An authenticated rewrap changes the encryption envelope, while the
-- destination's authentication material and approved binding stay the same.
CREATE OR REPLACE FUNCTION advance_dispatch_version() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.auth_ciphertext IS DISTINCT FROM OLD.auth_ciphertext
        AND (NEW.url,NEW.auth_type,NEW.verified_at,NEW.verification_method,NEW.proof_revision,NEW.archived_at)
            IS NOT DISTINCT FROM
            (OLD.url,OLD.auth_type,OLD.verified_at,OLD.verification_method,OLD.proof_revision,OLD.archived_at)
        AND current_setting('wrongendpoint.encryption_rewrap',true)='1'
        AND EXISTS (SELECT 1 FROM execution_cutover WHERE phase='active' AND migrator=session_user) THEN
        RETURN NEW;
    END IF;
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
