ALTER TABLE endpoint_secrets ADD COLUMN use_class text NOT NULL DEFAULT 'test_signing'
    CHECK (use_class IN ('test_signing','verification_only'));

CREATE FUNCTION require_verification_only_generation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (SELECT FROM execution_cutover WHERE phase='active'
        OR (phase='legacy' AND bootstrap_generation IS NOT NULL)) THEN
        RAISE EXCEPTION 'verification-only keys require execution cutover' USING ERRCODE='23514',
            CONSTRAINT='verification_key_generation';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER gate_verification_only_key BEFORE INSERT OR UPDATE OF use_class ON endpoint_secrets
FOR EACH ROW WHEN (NEW.use_class='verification_only') EXECUTE FUNCTION require_verification_only_generation();
