ALTER TABLE execution_cutover ADD COLUMN IF NOT EXISTS recovery_required boolean NOT NULL DEFAULT false;
ALTER TABLE execution_cutover ADD COLUMN IF NOT EXISTS recovery_reconciled_at timestamptz;

CREATE INDEX workflow_run_source_correlation ON workflow_runs(workspace_id,source_event_id,id) WHERE source_event_id IS NOT NULL;
CREATE INDEX incident_observation_correlation ON incident_timeline(workspace_id,observation_id,incident_id) WHERE observation_id IS NOT NULL;

ALTER TABLE execution_cutover ADD COLUMN IF NOT EXISTS primary_authority_required boolean NOT NULL DEFAULT false;
ALTER TABLE installation_audit ADD COLUMN target_id uuid;

CREATE FUNCTION protect_cutover_audit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF session_user<>(SELECT pg_get_userbyid(nspowner) FROM pg_namespace WHERE nspname=TG_TABLE_SCHEMA) THEN
        IF TG_OP='TRUNCATE' THEN
            RAISE EXCEPTION 'installation cutover audit requires its owner' USING ERRCODE='42501';
        END IF;
        IF (TG_OP<>'INSERT' AND OLD.action LIKE 'cutover.%') OR (TG_OP<>'DELETE' AND NEW.action LIKE 'cutover.%') THEN
            RAISE EXCEPTION 'installation cutover audit requires its owner' USING ERRCODE='42501';
        END IF;
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER protect_cutover_audit_rows BEFORE INSERT OR UPDATE OR DELETE ON installation_audit
    FOR EACH ROW EXECUTE FUNCTION protect_cutover_audit();
CREATE TRIGGER protect_cutover_audit_table BEFORE TRUNCATE ON installation_audit
    FOR EACH STATEMENT EXECUTE FUNCTION protect_cutover_audit();

-- A logical backup restored to a different database or schema does not carry
-- the original installation's bootstrap authority with it.
ALTER TABLE execution_cutover ADD COLUMN bootstrap_cluster_id text,
    ADD COLUMN bootstrap_timeline text,
    ADD COLUMN bootstrap_database_oid oid,
    ADD COLUMN bootstrap_schema text;
UPDATE execution_cutover SET bootstrap_cluster_id=p.cluster_id,bootstrap_timeline=p.timeline,
    bootstrap_database_oid=(SELECT oid FROM pg_database WHERE datname=current_database()),bootstrap_schema=current_schema()
FROM execution_primary() p WHERE phase='legacy';
