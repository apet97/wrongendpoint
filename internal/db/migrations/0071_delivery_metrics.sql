CREATE TABLE delivery_metric_deltas (
    epoch uuid NOT NULL,
    shard smallint NOT NULL CHECK (shard BETWEEN 0 AND 63),
    succeeded bigint NOT NULL DEFAULT 0,
    failed bigint NOT NULL DEFAULT 0,
    lost bigint NOT NULL DEFAULT 0,
    reaped bigint NOT NULL DEFAULT 0,
    retries bigint NOT NULL DEFAULT 0,
    completed bigint NOT NULL DEFAULT 0,
    dead bigint NOT NULL DEFAULT 0,
    cancelled bigint NOT NULL DEFAULT 0,
    latency_count bigint NOT NULL DEFAULT 0,
    latency_ms bigint NOT NULL DEFAULT 0,
    latency_buckets bigint[] NOT NULL DEFAULT array_fill(0::bigint, ARRAY[16]),
    PRIMARY KEY (epoch,shard)
) WITH (fillfactor=75);

-- No resource, receiver, workspace or worker identifiers are retained here.
-- A backend updates only one counter row per transaction, even for lease batches.
CREATE FUNCTION collect_delivery_delta() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    generation_id uuid;
    new_outcome text;
    latency integer;
    slot integer;
    bins bigint[] := array_fill(0::bigint, ARRAY[16]);
    terminal boolean := false;
    retry boolean := false;
BEGIN
    IF OLD.status=NEW.status THEN
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME='delivery_attempts' THEN
        IF OLD.status NOT IN ('running','lost') OR NEW.status NOT IN ('succeeded','failed','lost') THEN
            RETURN NEW;
        END IF;
        new_outcome := NEW.status;
        retry := NEW.will_retry;
        IF NEW.status<>'lost' THEN
            latency := NEW.duration_ms;
        END IF;
    ELSE
        IF NEW.status NOT IN ('succeeded','dead','cancelled') THEN
            RETURN NEW;
        END IF;
        new_outcome := NEW.status;
        terminal := true;
    END IF;
    SELECT coalesce(generation,bootstrap_generation) INTO generation_id FROM execution_cutover;
    IF generation_id IS NULL THEN
        RETURN NEW;
    END IF;
    IF latency IS NOT NULL THEN
        slot := width_bucket(latency, ARRAY[2,3,6,11,26,51,101,251,501,1001,2501,5001,10001,30001,60001])+1;
        bins[slot] := 1;
    END IF;
    INSERT INTO delivery_metric_deltas AS d
        (epoch,shard,succeeded,failed,lost,reaped,retries,completed,dead,cancelled,latency_count,latency_ms,latency_buckets)
    VALUES (generation_id,(pg_backend_pid()%64)::smallint,
        (NOT terminal AND new_outcome='succeeded')::int,
        (NOT terminal AND new_outcome='failed')::int,
        (NOT terminal AND new_outcome='lost')::int,
        (NOT terminal AND new_outcome='lost' AND current_setting('wrongendpoint.metrics_reap',true) IS NOT DISTINCT FROM '1')::int,
        retry::int,
        (terminal AND new_outcome='succeeded')::int,
        (terminal AND new_outcome='dead')::int,
        (terminal AND new_outcome='cancelled')::int,
        (latency IS NOT NULL)::int,coalesce(latency,0),bins)
    ON CONFLICT(epoch,shard) DO UPDATE SET
        succeeded=d.succeeded+excluded.succeeded, failed=d.failed+excluded.failed,
        lost=d.lost+excluded.lost, reaped=d.reaped+excluded.reaped, retries=d.retries+excluded.retries,
        completed=d.completed+excluded.completed, dead=d.dead+excluded.dead, cancelled=d.cancelled+excluded.cancelled,
        latency_count=d.latency_count+excluded.latency_count, latency_ms=d.latency_ms+excluded.latency_ms,
        latency_buckets=CASE WHEN slot IS NULL THEN d.latency_buckets
            ELSE (SELECT array_agg(d.latency_buckets[i]+bins[i] ORDER BY i) FROM generate_series(1,16) i) END;
    RETURN NEW;
END;
$$;

CREATE TRIGGER delivery_attempt_metric AFTER UPDATE OF status ON delivery_attempts
    FOR EACH ROW WHEN (OLD.status IS DISTINCT FROM NEW.status) EXECUTE FUNCTION collect_delivery_delta();
CREATE TRIGGER delivery_terminal_metric AFTER UPDATE OF status ON deliveries
    FOR EACH ROW WHEN (OLD.status IS DISTINCT FROM NEW.status) EXECUTE FUNCTION collect_delivery_delta();
