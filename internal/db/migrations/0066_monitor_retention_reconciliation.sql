-- A 0064 worker stored the original window end as the deadline. Match the
-- last suppressed miss to the surviving window history and resume at the
-- actual end. A later heartbeat or pause starts a different deadline.
WITH last_observation AS (
    SELECT DISTINCT ON (workspace_id,monitor_id) workspace_id,monitor_id,observed_at,reason,maintenance
    FROM monitor_observations ORDER BY workspace_id,monitor_id,id DESC
), deferrals AS (
    SELECT o.workspace_id,o.monitor_id,o.observed_at,max(w.ends_at) AS actual_end
    FROM last_observation o JOIN monitor_maintenance w
      ON (w.workspace_id,w.monitor_id)=(o.workspace_id,o.monitor_id)
      AND w.starts_at<=o.observed_at AND w.ends_at>o.observed_at
    WHERE o.reason='heartbeat_overdue' AND o.maintenance
    GROUP BY o.workspace_id,o.monitor_id,o.observed_at
)
UPDATE monitors m SET heartbeat_due=d.observed_at,heartbeat_deferred_until=d.actual_end
FROM deferrals d
WHERE (m.workspace_id,m.id)=(d.workspace_id,d.monitor_id) AND m.kind='heartbeat' AND m.enabled
    AND m.heartbeat_deferred_until IS NULL AND d.actual_end<m.heartbeat_due
    AND NOT EXISTS(SELECT FROM audit_log a WHERE a.workspace_id=m.workspace_id
        AND a.target_type='monitor' AND a.target_id=m.id::text AND a.action='monitor.state'
        AND a.detail->'enabled'='false'::jsonb AND a.created_at>=d.observed_at);

-- Store the lowest cutoff on each existing item while the evidence still
-- exists. The item already outlives the capture for held transmissions.
UPDATE sequence_replay_items i SET expires_at=ev.received_at + interval '24 hours' *
    least(w.retention_days,coalesce(ep.retention_days,w.retention_days))
FROM events ev JOIN workspaces w ON w.id=ev.workspace_id
LEFT JOIN endpoints ep ON (ep.workspace_id,ep.id)=(ev.workspace_id,ev.endpoint_id)
WHERE (i.workspace_id,i.event_id)=(ev.workspace_id,ev.id)
    AND i.expires_at>ev.received_at + interval '24 hours' * least(w.retention_days,coalesce(ep.retention_days,w.retention_days));

-- Retention edits pin the lower cutoff in the policy transaction. This
-- keeps evidence expired even if its capture is retained by another delivery.
CREATE FUNCTION pin_sequence_retention() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_TABLE_NAME='workspaces' THEN
        UPDATE sequence_replay_items i SET expires_at=ev.received_at + interval '24 hours' * NEW.retention_days
        FROM events ev
        WHERE i.workspace_id=NEW.id AND (ev.workspace_id,ev.id)=(i.workspace_id,i.event_id)
            AND i.expires_at>ev.received_at + interval '24 hours' * NEW.retention_days;
    ELSE
        PERFORM 1 FROM workspaces WHERE id=NEW.workspace_id FOR NO KEY UPDATE;
        UPDATE sequence_replay_items i SET expires_at=ev.received_at + interval '24 hours' * NEW.retention_days
        FROM events ev
        WHERE (i.workspace_id,ev.endpoint_id)=(NEW.workspace_id,NEW.id)
            AND (ev.workspace_id,ev.id)=(i.workspace_id,i.event_id)
            AND i.expires_at>ev.received_at + interval '24 hours' * NEW.retention_days;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER pin_workspace_sequence_retention AFTER UPDATE OF retention_days ON workspaces
FOR EACH ROW WHEN (NEW.retention_days<OLD.retention_days) EXECUTE FUNCTION pin_sequence_retention();
CREATE TRIGGER pin_endpoint_sequence_retention AFTER UPDATE OF retention_days ON endpoints
FOR EACH ROW WHEN (NEW.retention_days IS NOT NULL AND (OLD.retention_days IS NULL OR NEW.retention_days<OLD.retention_days))
EXECUTE FUNCTION pin_sequence_retention();
