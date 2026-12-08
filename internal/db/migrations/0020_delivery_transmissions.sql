-- A legacy attempt can reserve one transmission. NULL on older attempts
-- preserves the fact that their transmission and credential use are unknown.
ALTER TABLE delivery_attempts
    ADD COLUMN transmission_reserved_at timestamptz,
    ADD COLUMN transmission_revision bigint,
    ADD COLUMN transmission_protected boolean,
    ADD CHECK (
        num_nonnulls(transmission_reserved_at, transmission_revision, transmission_protected) IN (0, 3)
        AND (transmission_revision IS NULL OR transmission_revision > 0)
    );
