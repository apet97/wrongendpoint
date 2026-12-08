ALTER TABLE deliveries ADD COLUMN effect_retry_until timestamptz,
    ADD CONSTRAINT effect_retry_owner CHECK(effect_retry_until IS NULL OR trigger='effect');
