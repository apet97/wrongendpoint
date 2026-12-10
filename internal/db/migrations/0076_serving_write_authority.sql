-- Store a verifier, never the proof presented by a serving connection.
ALTER TABLE execution_cutover ADD COLUMN bootstrap_write_role name,
    ADD COLUMN serving_write_verifier text CHECK (serving_write_verifier ~ '^[a-f0-9]{64}$');

CREATE FUNCTION serving_write_authorized(c execution_cutover) RETURNS boolean
LANGUAGE sql STABLE SET search_path=pg_catalog AS $$
    SELECT coalesce(
        current_setting('session_replication_role')='origin'
        AND c.serving_write_verifier=encode(sha256(convert_to(current_setting('wrongendpoint.serving_proof',true),'UTF8')),'hex')
        AND CASE c.phase
            WHEN 'legacy' THEN c.bootstrap_generation IS NOT NULL AND c.bootstrap_write_role=session_user
            WHEN 'active' THEN session_user=ANY(c.runtime_roles) AND session_user<>c.migrator
            ELSE false
        END,false)
$$;

CREATE OR REPLACE FUNCTION mark_out_of_band_write() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE authorized boolean;
BEGIN
    IF TG_OP<>'TRUNCATE' THEN
        EXECUTE format('SELECT %I.serving_write_authorized(c) FROM %I.execution_cutover c',TG_TABLE_SCHEMA,TG_TABLE_SCHEMA)
            INTO authorized;
        IF authorized THEN
            RETURN NULL;
        END IF;
    END IF;
    EXECUTE format('UPDATE %I.installation_continuity SET marker=gen_random_uuid()',TG_TABLE_SCHEMA);
    RETURN NULL;
END
$$;

-- The trigger can change the witness as its owner. Broad grants on product
-- tables must not let runtime or restore roles rewrite the witness directly.
CREATE FUNCTION protect_installation_continuity() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF current_user<>(SELECT pg_get_userbyid(relowner) FROM pg_class WHERE oid=TG_RELID) THEN
        RAISE EXCEPTION 'installation continuity requires its owner' USING ERRCODE='42501';
    END IF;
    RETURN NULL;
END
$$;
CREATE TRIGGER installation_continuity_owner BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON installation_continuity
    FOR EACH STATEMENT EXECUTE FUNCTION protect_installation_continuity();
ALTER TABLE installation_continuity ENABLE ALWAYS TRIGGER installation_continuity_owner;
REVOKE EXECUTE ON FUNCTION protect_installation_continuity() FROM PUBLIC;
