-- External authority incorporates this row's database-assigned transaction
-- identity. SQL dumps copy columns, not xmin. Even reloading this exact row
-- cannot re-establish the authority held outside the database.
CREATE TABLE installation_continuity (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    marker uuid NOT NULL DEFAULT gen_random_uuid()
);
INSERT INTO installation_continuity DEFAULT VALUES;

CREATE FUNCTION mark_out_of_band_write() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE rewrap boolean;
BEGIN
    IF TG_OP<>'TRUNCATE' AND current_setting('session_replication_role')='origin' THEN
        IF current_setting('wrongendpoint.runtime',true)='serving' THEN
            RETURN NULL;
        END IF;
        -- The audited ciphertext maintenance path changes only envelopes.
        IF TG_OP='UPDATE' AND current_setting('wrongendpoint.encryption_rewrap',true)='1'
            AND TG_TABLE_NAME IN ('deliveries','destinations','environment_secrets','endpoint_secrets',
                'user_mfa','oidc_logins','publications','proxy_exchanges') THEN
            EXECUTE format('SELECT phase=''active'' AND migrator=session_user FROM %I.execution_cutover',TG_TABLE_SCHEMA)
                INTO rewrap;
            IF rewrap THEN
                RETURN NULL;
            END IF;
        END IF;
    END IF;
    EXECUTE format('UPDATE %I.installation_continuity SET marker=gen_random_uuid()',TG_TABLE_SCHEMA);
    RETURN NULL;
END
$$;

DO $$
DECLARE resource text;
BEGIN
    FOREACH resource IN ARRAY ARRAY[
        'execution_cutover','api_tokens','sessions','users','memberships','invitations',
        'workspaces','destinations','auth_profiles','environment_secrets','endpoints','endpoint_secrets',
        'user_mfa','mfa_recovery_codes','oidc_identities','oidc_logins','password_reset_links',
        'action_approvals','execution_approvals','idempotency_keys','execution_roots','self_return_envelopes',
        'deliveries','delivery_attempts','delivery_upgrade_holds','connector_bindings',
        'named_tunnels','tunnel_jobs','tunnel_bindings','tunnel_connect_receipts',
        'publisher_customers','publisher_subscriptions','publications','proxy_routes','proxy_exchanges',
        'performance_grants','performance_runs','performance_samples','alert_rules',
        'workflow_schedules','workflow_triggers','workflow_runs','capture_shares','status_pages','monitors','mocks'
    ] LOOP
        EXECUTE format('CREATE TRIGGER installation_continuity_write BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON %I
            FOR EACH STATEMENT EXECUTE FUNCTION mark_out_of_band_write()',resource);
        EXECUTE format('ALTER TABLE %I ENABLE ALWAYS TRIGGER installation_continuity_write',resource);
    END LOOP;
END
$$;
REVOKE EXECUTE ON FUNCTION mark_out_of_band_write() FROM PUBLIC;

CREATE INDEX installation_cutover_audit_generation ON installation_audit(request_id,created_at,id)
    WHERE action LIKE 'cutover.%';
