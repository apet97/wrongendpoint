ALTER TABLE delivery_attempts ADD COLUMN protected_response_status integer CHECK(protected_response_status BETWEEN 100 AND 599);
CREATE INDEX protected_response_expiry ON delivery_attempts(finished_at) WHERE protected_response_status IS NOT NULL;
