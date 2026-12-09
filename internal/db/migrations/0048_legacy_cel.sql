ALTER TABLE deliveries ADD COLUMN rendered_transform bytea,
    ADD COLUMN rendered_destination_version bigint,
    ADD COLUMN rendered_redaction jsonb,
    ADD CHECK (num_nonnulls(rendered_transform,rendered_destination_version,rendered_redaction) IN (0,3));

CREATE FUNCTION check_rendered_transform_key() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.rendered_transform IS NOT NULL THEN
        PERFORM enforce_encryption_key(NEW.rendered_transform);
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER check_rendered_transform_encryption BEFORE INSERT OR UPDATE OF rendered_transform ON deliveries
FOR EACH ROW EXECUTE FUNCTION check_rendered_transform_key();

-- Conservatively hold previously attempted work whose volatile output cannot
-- be proven. The application also classifies checked ASTs before rendering.
INSERT INTO delivery_upgrade_holds(workspace_id,delivery_id,generation)
SELECT d.workspace_id,d.id,coalesce(c.generation,c.bootstrap_generation)
FROM deliveries d CROSS JOIN execution_cutover c
WHERE d.event_id IS NOT NULL AND d.status IN ('pending','running') AND d.attempt_count>0
    AND coalesce(c.generation,c.bootstrap_generation) IS NOT NULL
    AND d.transform::text ~ '(now|uuid|randomInt)[[:space:]]*\('
ON CONFLICT (delivery_id) DO NOTHING;

ALTER TABLE routes ADD COLUMN cel_mode text NOT NULL DEFAULT 'legacy-route-v1'
    CHECK (cel_mode IN ('strict-v1','legacy-route-v1'));
