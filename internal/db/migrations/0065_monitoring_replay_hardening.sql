ALTER TABLE monitors
    ADD COLUMN retired_at timestamptz,
    ADD COLUMN heartbeat_deferred_until timestamptz,
    DROP CONSTRAINT monitors_check,
    ADD CONSTRAINT monitor_owner CHECK (
        (retired_at IS NOT NULL AND NOT enabled AND num_nonnulls(schedule_id,heartbeat_digest,heartbeat_due,heartbeat_deferred_until)=0)
        OR (retired_at IS NULL AND kind='synthetic' AND schedule_id IS NOT NULL
            AND num_nonnulls(heartbeat_seconds,heartbeat_digest,heartbeat_due,heartbeat_deferred_until)=0)
        OR (retired_at IS NULL AND kind='heartbeat' AND schedule_id IS NULL
            AND num_nonnulls(heartbeat_seconds,heartbeat_digest)=2 AND tls_warning_days=0
            AND (heartbeat_deferred_until IS NULL OR heartbeat_due IS NOT NULL))
    );

-- Recover unambiguous deferrals from installations that stored the end of
-- maintenance in place of the sender deadline.
UPDATE monitors m SET heartbeat_due=o.observed_at,heartbeat_deferred_until=m.heartbeat_due
FROM (
    SELECT DISTINCT ON (workspace_id,monitor_id) workspace_id,monitor_id,observed_at,reason,maintenance
    FROM monitor_observations ORDER BY workspace_id,monitor_id,id DESC
) o
WHERE (m.workspace_id,m.id)=(o.workspace_id,o.monitor_id) AND m.kind='heartbeat' AND m.enabled
    AND o.reason='heartbeat_overdue' AND o.maintenance AND o.observed_at<m.heartbeat_due
    AND EXISTS(SELECT FROM monitor_maintenance w WHERE (w.workspace_id,w.monitor_id)=(m.workspace_id,m.id)
        AND w.starts_at<=o.observed_at AND w.ends_at=m.heartbeat_due);

DROP INDEX monitors_heartbeat_due;
CREATE INDEX monitors_heartbeat_due ON monitors(coalesce(heartbeat_deferred_until,heartbeat_due),id)
WHERE kind='heartbeat' AND enabled AND heartbeat_due IS NOT NULL;

-- The existing workflow row owns its pending observation. Terminal history
-- leaves the ready index as soon as projection commits.
ALTER TABLE workflow_runs ADD COLUMN monitor_projection_id uuid;
UPDATE workflow_runs r SET monitor_projection_id=m.id
FROM monitors m WHERE (r.workspace_id,r.schedule_id)=(m.workspace_id,m.schedule_id)
    AND (r.status IN ('running','waiting') OR r.scheduled_for>now()-interval '7 days')
    AND NOT EXISTS(SELECT FROM monitor_observations o WHERE (o.workspace_id,o.workflow_run_id)=(r.workspace_id,r.id));
CREATE INDEX workflow_monitor_projection_ready ON workflow_runs(scheduled_for,id)
WHERE monitor_projection_id IS NOT NULL AND status NOT IN ('running','waiting');

ALTER TABLE alert_firings ADD COLUMN next_attempt_at timestamptz NOT NULL DEFAULT now();
CREATE INDEX incident_alert_pending ON alert_firings(next_attempt_at,fired_at,id)
WHERE incident_id IS NOT NULL AND outcome='reserved';

-- A sequence pins the latest permitted retention. Subsequent retention edits
-- can shorten that period. Unlinked events retain the normal capture policy.
CREATE FUNCTION sequence_capture_cutoff(ws uuid, event uuid) RETURNS timestamptz
LANGUAGE sql STABLE AS $$
    SELECT min(least(i.expires_at,ev.received_at + interval '24 hours' *
        least(w.retention_days,coalesce(ep.retention_days,w.retention_days))))
    FROM sequence_replay_items i
    JOIN events ev ON (ev.workspace_id,ev.id)=(i.workspace_id,i.event_id)
    JOIN workspaces w ON w.id=ev.workspace_id
    LEFT JOIN endpoints ep ON (ep.workspace_id,ep.id)=(ev.workspace_id,ev.endpoint_id)
    WHERE (i.workspace_id,i.event_id)=(ws,event)
$$;

CREATE FUNCTION sequence_capture_visible(ws uuid, event uuid) RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT coalesce(sequence_capture_cutoff(ws,event)>statement_timestamp(),true)
$$;
