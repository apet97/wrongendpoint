CREATE INDEX delivery_attempts_live_expiry_idx ON delivery_attempts (lease_expires_at) INCLUDE (delivery_id)
    WHERE status IN ('running', 'lost') AND lease_expires_at IS NOT NULL;
