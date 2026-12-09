-- A 0064 worker stored the original maintenance end as the sender deadline.
-- Migration 0066 could recover it while the ended window still existed. The
-- janitor kept observations for longer than windows, and the end audit still
-- identifies the missing window after cleanup.
WITH recoverable AS (
    SELECT m.workspace_id,m.id,o.observed_at
    FROM monitors m
    JOIN LATERAL (
        SELECT observed_at,reason,maintenance FROM monitor_observations o
        WHERE (o.workspace_id,o.monitor_id)=(m.workspace_id,m.id)
        ORDER BY id DESC LIMIT 1
    ) o ON o.reason='heartbeat_overdue' AND o.maintenance
    WHERE m.kind='heartbeat' AND m.enabled AND m.retired_at IS NULL
        AND m.heartbeat_deferred_until IS NULL AND m.heartbeat_due>statement_timestamp()
        AND m.heartbeat_due<=o.observed_at+interval '30 days'
        AND NOT EXISTS(SELECT FROM monitor_maintenance w
            WHERE (w.workspace_id,w.monitor_id)=(m.workspace_id,m.id)
                AND w.starts_at<=o.observed_at AND w.ends_at>o.observed_at)
        AND EXISTS(SELECT FROM audit_log a WHERE a.workspace_id=m.workspace_id
            AND a.target_type='monitor' AND a.target_id=m.id::text AND a.action='monitor.maintenance_end'
            AND a.created_at>=o.observed_at AND a.created_at<statement_timestamp()-interval '7 days'
            AND a.detail->>'window_id' IS NOT NULL
            AND NOT EXISTS(SELECT FROM monitor_maintenance w
                WHERE (w.workspace_id,w.monitor_id)=(m.workspace_id,m.id) AND w.id::text=a.detail->>'window_id'))
        AND NOT EXISTS(SELECT FROM audit_log a WHERE a.workspace_id=m.workspace_id
            AND a.target_type='monitor' AND a.target_id=m.id::text AND a.action='monitor.state'
            AND a.detail->'enabled'='false'::jsonb AND a.created_at>=o.observed_at)
)
-- Resume at the upgrade time so the normal poll evaluates any maintenance
-- active now. Leave the original maintenance observation in history.
UPDATE monitors m SET heartbeat_due=r.observed_at,heartbeat_deferred_until=statement_timestamp()
FROM recoverable r WHERE (m.workspace_id,m.id)=(r.workspace_id,r.id);
