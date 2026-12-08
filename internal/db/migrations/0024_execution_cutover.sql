CREATE TABLE IF NOT EXISTS execution_cutover (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    phase text NOT NULL CHECK (phase IN ('legacy','closed','active')),
    generation uuid,
    cluster_id text,
    timeline text,
    database_oid oid,
    migrator text,
    baseline_roles text[],
    runtime_roles text[],
    reconciled_at timestamptz,
    CHECK ((phase = 'legacy') = (generation IS NULL))
);
INSERT INTO execution_cutover(phase) VALUES ('legacy') ON CONFLICT DO NOTHING;

-- The runtime reads the identity without inheriting the migrator's privileges.
CREATE OR REPLACE FUNCTION execution_primary() RETURNS TABLE(cluster_id text, timeline text)
LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT system_identifier::text,
        CASE WHEN NOT pg_is_in_recovery() THEN left(pg_walfile_name(pg_current_wal_lsn()),8) END
    FROM pg_control_system()
$$;

CREATE TABLE IF NOT EXISTS delivery_upgrade_holds (
    workspace_id uuid NOT NULL,
    delivery_id uuid NOT NULL,
    generation uuid NOT NULL,
    held_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (delivery_id),
    FOREIGN KEY (workspace_id,delivery_id) REFERENCES deliveries(workspace_id,id) ON DELETE CASCADE
);
