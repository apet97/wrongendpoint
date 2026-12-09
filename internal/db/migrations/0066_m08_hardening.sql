-- Preserve compact number lexemes across reload. JSONB renders exponents as
-- expanded decimals, which can exceed the observer's parsing budget.
ALTER TABLE customer_contract_revisions ALTER COLUMN document TYPE text USING document::text;

ALTER TABLE performance_grants ADD COLUMN next_reservation_at timestamptz,
    ADD COLUMN next_dispatch_at timestamptz;

ALTER TABLE performance_runs ALTER COLUMN timing_rule SET DEFAULT 'first_dispatch_to_observed_terminal_v2';
