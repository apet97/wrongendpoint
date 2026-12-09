ALTER TABLE tunnel_bindings ADD COLUMN allowed_headers text[] NOT NULL DEFAULT '{}'
    CHECK (cardinality(allowed_headers) <= 32);

-- Walk full configuration and management lists without scanning earlier pages.
CREATE INDEX named_tunnels_page ON named_tunnels(workspace_id,id);
CREATE INDEX tunnel_bindings_page ON tunnel_bindings(workspace_id,tunnel_id,id);
CREATE INDEX tunnel_jobs_page ON deliveries(workspace_id,tunnel_id,id) WHERE trigger='tunnel';

-- Close the gap between a durable reservation and the first wire write.
-- Row locks also protect the write itself. The window survives a lost worker
-- connection and never exceeds the attempt lease.
ALTER TABLE delivery_attempts
    ADD COLUMN publisher_write_until timestamptz,
    ADD COLUMN publisher_key_ids uuid[],
    ADD CHECK ((publisher_write_until IS NULL AND publisher_key_ids IS NULL)
        OR (publisher_write_until IS NOT NULL AND publisher_key_ids IS NOT NULL
            AND cardinality(publisher_key_ids) BETWEEN 1 AND 2
            AND publisher_write_until <= lease_expires_at AND transmission_reserved_at IS NOT NULL));
CREATE INDEX publisher_armed_attempts ON delivery_attempts(workspace_id,delivery_id)
    WHERE publisher_write_until IS NOT NULL;

CREATE FUNCTION fence_publisher_write() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE busy boolean;
BEGIN
    IF TG_TABLE_NAME='destinations' THEN
        SELECT EXISTS(SELECT FROM deliveries d JOIN delivery_attempts a
            ON (a.workspace_id,a.delivery_id)=(d.workspace_id,d.id)
            WHERE d.workspace_id=OLD.workspace_id AND d.destination_id=OLD.id AND d.trigger='publish'
              AND a.publisher_write_until>clock_timestamp()) INTO busy;
    ELSIF TG_TABLE_NAME='publisher_subscriptions' THEN
        SELECT EXISTS(SELECT FROM deliveries d JOIN delivery_attempts a
            ON (a.workspace_id,a.delivery_id)=(d.workspace_id,d.id)
            WHERE d.workspace_id=OLD.workspace_id AND d.publisher_id=OLD.publisher_id AND d.subscription_id=OLD.id
              AND a.publisher_write_until>clock_timestamp()) INTO busy;
    ELSE
        SELECT EXISTS(SELECT FROM deliveries d JOIN delivery_attempts a
            ON (a.workspace_id,a.delivery_id)=(d.workspace_id,d.id)
            WHERE d.workspace_id=OLD.workspace_id AND d.publisher_id=OLD.publisher_id AND d.subscription_id=OLD.subscription_id
              AND OLD.id=ANY(a.publisher_key_ids) AND a.publisher_write_until>clock_timestamp()) INTO busy;
    END IF;
    IF busy THEN
        RAISE EXCEPTION USING ERRCODE='23514', CONSTRAINT='publisher_write_window', MESSAGE='publication write in progress';
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER fence_publisher_destination BEFORE UPDATE OR DELETE ON destinations
    FOR EACH ROW EXECUTE FUNCTION fence_publisher_write();
CREATE TRIGGER fence_publisher_subscription BEFORE UPDATE OR DELETE ON publisher_subscriptions
    FOR EACH ROW EXECUTE FUNCTION fence_publisher_write();
CREATE TRIGGER fence_publisher_key BEFORE UPDATE OR DELETE ON publisher_signing_keys
    FOR EACH ROW EXECUTE FUNCTION fence_publisher_write();
