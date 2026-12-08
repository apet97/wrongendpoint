CREATE TABLE encryption_key_history (
    key_id integer PRIMARY KEY CHECK (key_id>=0),
    superseded_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    retired_at timestamptz,
    inventory_digest text,
    CHECK ((retired_at IS NULL)=(inventory_digest IS NULL))
);
