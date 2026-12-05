ALTER TABLE delivery_attempts ADD COLUMN lease_expires_at timestamptz;
CREATE INDEX delivery_attempts_inflight_idx ON delivery_attempts (delivery_id, lease_expires_at)
    WHERE status IN ('running', 'lost');
