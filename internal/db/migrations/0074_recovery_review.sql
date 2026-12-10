CREATE TABLE recovery_review_batches (
    generation uuid NOT NULL,
    sequence integer NOT NULL CHECK (sequence BETWEEN 1 AND 10000),
    selection jsonb NOT NULL,
    PRIMARY KEY (generation, sequence)
);

-- Only the separately credentialed schema owner can access the signed evidence.
ALTER TABLE recovery_review_batches ENABLE ROW LEVEL SECURITY;

CREATE OR REPLACE FUNCTION preserve_upgrade_hold() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT FROM delivery_upgrade_holds
        WHERE (workspace_id,delivery_id)=(OLD.workspace_id,OLD.id) AND settled_at IS NULL) THEN
        RETURN NULL;
    END IF;
    RETURN NEW;
END;
$$;
