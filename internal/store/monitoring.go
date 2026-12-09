package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

const monitorCols = `id,name,kind,schedule_id,heartbeat_seconds,heartbeat_due,tls_warning_days,incident_window_seconds,enabled,retired_at`
const observationCols = `id,observed_at,status,reason,maintenance,workflow_run_id,certificate_expires_at`
const incidentCols = `id,monitor_id,opened_at,group_until,last_seen_at,failures,resolved_at`

var ErrMonitorInput = errors.New("Choose an unconditional workflow containing HTTP steps and optional delays. TLS checks require HTTPS for each destination.")

func (s *Store) Monitors(ctx context.Context, ws string, p PageParams) (api.Page[api.Monitor], error) {
	rows, err := queryAll[api.Monitor](ctx, s.DB(ctx), `SELECT `+monitorCols+`,EXISTS(SELECT FROM status_pages p
		WHERE (p.workspace_id,p.monitor_id)=(m.workspace_id,m.id)) AS status_published FROM monitors m
		WHERE workspace_id=$1 AND retired_at IS NULL AND ($2::uuid IS NULL OR id<$2) ORDER BY id DESC LIMIT $3`, ws, nullable(p.Cursor), p.limit()+1)
	return page(rows, p.limit(), func(m api.Monitor) string { return m.ID }), err
}

func (s *Store) CreateMonitor(ctx context.Context, ws string, b api.MonitorInput, actor WorkflowActor, heartbeatDigest string, checkTarget func(string) error) (*api.Monitor, error) {
	q := s.DB(ctx)
	if err := featureLock(ctx, q, ws); err != nil {
		return nil, err
	}
	var count int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM monitors WHERE workspace_id=$1 AND retired_at IS NULL`, ws).Scan(&count); err != nil {
		return nil, err
	}
	if count >= 64 {
		return nil, ErrFeatureBudget
	}
	var scheduleID string
	if b.Kind == "synthetic" {
		w, err := s.Workflow(ctx, ws, b.Schedule.WorkflowID, b.Schedule.Revision)
		if err != nil {
			return nil, err
		}
		hasHTTP := false
		for _, step := range w.Steps {
			if step.When != "" || step.Kind != "http" && step.Kind != "delay" && step.Kind != "join" {
				return nil, ErrMonitorInput
			}
			if step.Kind != "http" {
				continue
			}
			hasHTTP = true
			revision, err := workflowDestinationRevision(ctx, q, ws, step.DestinationID)
			if err != nil {
				return nil, err
			}
			if revision != step.DestinationRev {
				return nil, ErrDestinationBinding
			}
			var target string
			if err := q.QueryRow(ctx, `SELECT url FROM destinations WHERE workspace_id=$1 AND id=$2`,
				ws, step.DestinationID).Scan(&target); err != nil {
				return nil, err
			}
			if err := checkTarget(target); err != nil {
				return nil, err
			}
			if b.TLSWarningDays > 0 && !strings.HasPrefix(target, "https://") {
				return nil, ErrMonitorInput
			}
		}
		if !hasHTTP {
			return nil, ErrMonitorInput
		}
		schedule, err := s.SaveWorkflowSchedule(ctx, ws, *b.Schedule, actor)
		if errors.Is(err, ErrNotFound) {
			return nil, ErrFeatureBudget
		}
		if err != nil {
			return nil, err
		}
		scheduleID = schedule.ID
	}
	return queryOne[api.Monitor](ctx, q, `INSERT INTO monitors
		(workspace_id,id,name,kind,schedule_id,heartbeat_seconds,heartbeat_digest,heartbeat_due,tls_warning_days,incident_window_seconds)
		VALUES ($1,$2,$3,$4,$5,nullif($6,0),$7,clock_timestamp()+make_interval(secs=>nullif($6,0)),$8,$9)
		RETURNING `+monitorCols+`,false AS status_published`,
		ws, ids.New(), b.Name, b.Kind, nullable(scheduleID), b.HeartbeatSeconds, nullable(heartbeatDigest), b.TLSWarningDays, b.IncidentWindowSeconds)
}

func (s *Store) IsSyntheticMonitor(ctx context.Context, ws, id string) (bool, error) {
	m, err := s.monitor(ctx, s.DB(ctx), ws, id, false)
	return err == nil && m.Kind == "synthetic", err
}

func (s *Store) SetMonitorEnabled(ctx context.Context, ws, id string, enabled bool, actor WorkflowActor) (*api.Monitor, error) {
	q := s.DB(ctx)
	// Schedulers lock the schedule before consulting its monitor.
	var schedule *string
	if err := q.QueryRow(ctx, `SELECT schedule_id FROM monitors WHERE workspace_id=$1 AND id=$2`, ws, id).Scan(&schedule); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, mapErr(err)
	}
	if schedule != nil {
		if _, err := q.Exec(ctx, `UPDATE workflow_schedules SET enabled=$3,actor_kind=$4,actor_id=$5,actor_user_id=$6,
			defer_until=NULL WHERE workspace_id=$1 AND id=$2`, ws, *schedule, enabled, actor.Kind, actor.ID, actor.UserID); err != nil {
			return nil, err
		}
	}
	return queryOne[api.Monitor](ctx, q, `UPDATE monitors m SET enabled=$3,
		heartbeat_due=CASE WHEN kind='heartbeat' AND $3 AND NOT enabled THEN clock_timestamp()+make_interval(secs=>heartbeat_seconds)
			WHEN NOT $3 THEN NULL ELSE heartbeat_due END,
		heartbeat_deferred_until=CASE WHEN $3 AND enabled THEN heartbeat_deferred_until END
		WHERE workspace_id=$1 AND id=$2 AND retired_at IS NULL RETURNING `+monitorCols+`,
		EXISTS(SELECT FROM status_pages p WHERE (p.workspace_id,p.monitor_id)=(m.workspace_id,m.id)) AS status_published`, ws, id, enabled)
}

// RetireMonitor fences and removes the schedule in the same transaction as
// capability revocation. The monitor and observations still own their history.
func (s *Store) RetireMonitor(ctx context.Context, ws, id string) error {
	q := s.DB(ctx)
	if err := lockMonitorAlertEdits(ctx, q, ws); err != nil {
		return err
	}
	var schedule *string
	err := q.QueryRow(ctx, `SELECT schedule_id FROM monitors WHERE workspace_id=$1 AND id=$2 AND retired_at IS NULL`, ws, id).Scan(&schedule)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if schedule != nil {
		if _, err := q.Exec(ctx, `SELECT id FROM workflow_schedules WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, ws, schedule); err != nil {
			return err
		}
	}
	if err := affected(q.Exec(ctx, `UPDATE monitors SET retired_at=clock_timestamp(),enabled=false,schedule_id=NULL,
		heartbeat_digest=NULL,heartbeat_due=NULL,heartbeat_deferred_until=NULL
		WHERE workspace_id=$1 AND id=$2 AND retired_at IS NULL`, ws, id)); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `DELETE FROM status_pages WHERE workspace_id=$1 AND monitor_id=$2`, ws, id); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE alert_rules SET enabled=false,updated_at=clock_timestamp()
		WHERE workspace_id=$1 AND monitor_id=$2 AND enabled`, ws, id); err != nil {
		return err
	}
	if schedule != nil {
		_, err = q.Exec(ctx, `DELETE FROM workflow_schedules WHERE workspace_id=$1 AND id=$2`, ws, schedule)
	}
	return err
}

func (s *Store) RotateHeartbeat(ctx context.Context, ws, id, hash string) error {
	return affected(s.DB(ctx).Exec(ctx, `UPDATE monitors SET heartbeat_digest=$3 WHERE workspace_id=$1 AND id=$2 AND kind='heartbeat' AND retired_at IS NULL`, ws, id, hash))
}

func (s *Store) Observations(ctx context.Context, ws, id string, p PageParams) (api.Page[api.MonitorObservation], error) {
	if _, err := s.monitor(ctx, s.DB(ctx), ws, id, false); err != nil {
		return api.Page[api.MonitorObservation]{}, err
	}
	rows, err := queryAll[api.MonitorObservation](ctx, s.DB(ctx), `SELECT `+observationCols+` FROM monitor_observations
		WHERE workspace_id=$1 AND monitor_id=$2 AND ($3::uuid IS NULL OR id<$3) ORDER BY id DESC LIMIT $4`,
		ws, id, nullable(p.Cursor), p.limit()+1)
	return page(rows, p.limit(), func(o api.MonitorObservation) string { return o.ID }), err
}

func (s *Store) monitor(ctx context.Context, q DBTX, ws, id string, lock bool) (*api.Monitor, error) {
	sql := `SELECT ` + monitorCols + `,false AS status_published FROM monitors WHERE workspace_id=$1 AND id=$2`
	if lock {
		sql += ` FOR NO KEY UPDATE`
	}
	return queryOne[api.Monitor](ctx, q, sql, ws, id)
}

func (s *Store) SaveMaintenance(ctx context.Context, ws, id string, b api.MaintenanceInput) (*api.Maintenance, error) {
	q := s.DB(ctx)
	m, err := s.monitor(ctx, q, ws, id, true)
	if err != nil {
		return nil, err
	}
	if m.RetiredAt != nil {
		return nil, ErrNotFound
	}
	var allowed bool
	if err := q.QueryRow(ctx, `SELECT count(*)<32 FROM monitor_maintenance WHERE workspace_id=$1 AND monitor_id=$2`, ws, id).Scan(&allowed); err != nil {
		return nil, err
	}
	if !allowed {
		return nil, ErrFeatureBudget
	}
	return queryOne[api.Maintenance](ctx, q, `INSERT INTO monitor_maintenance(workspace_id,monitor_id,id,starts_at,ends_at)
		SELECT $1,$2,$3,greatest($4::timestamptz,ts),$5 FROM (SELECT clock_timestamp() AS ts) c WHERE $5>greatest($4,ts) RETURNING id,starts_at,ends_at`, ws, id, ids.New(), b.StartsAt, b.EndsAt)
}

func (s *Store) Maintenance(ctx context.Context, ws, id string) ([]api.Maintenance, error) {
	if _, err := s.monitor(ctx, s.DB(ctx), ws, id, false); err != nil {
		return nil, err
	}
	return queryAll[api.Maintenance](ctx, s.DB(ctx), `SELECT id,starts_at,ends_at FROM monitor_maintenance
		WHERE workspace_id=$1 AND monitor_id=$2 AND ends_at>now() ORDER BY starts_at,id`, ws, id)
}

func (s *Store) EndMaintenance(ctx context.Context, ws, id, window string) error {
	q := s.DB(ctx)
	m, err := s.monitor(ctx, q, ws, id, true)
	if err != nil {
		return err
	}
	if m.RetiredAt != nil {
		return ErrNotFound
	}
	var now time.Time
	if err := q.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		return err
	}
	tag, err := q.Exec(ctx, `DELETE FROM monitor_maintenance
		WHERE workspace_id=$1 AND monitor_id=$2 AND id=$3 AND starts_at>=$4`, ws, id, window, now)
	if err != nil || tag.RowsAffected() > 0 {
		return err
	}
	if err := affected(q.Exec(ctx, `UPDATE monitor_maintenance SET ends_at=$4
		WHERE workspace_id=$1 AND monitor_id=$2 AND id=$3 AND starts_at<$4 AND ends_at>$4`, ws, id, window, now)); err != nil {
		return err
	}
	// A sender can already be overdue. Shorten its deferral only as far as
	// the remaining active maintenance permits.
	_, err = q.Exec(ctx, `UPDATE monitors SET heartbeat_deferred_until=least(heartbeat_deferred_until,coalesce((
		SELECT max(ends_at) FROM monitor_maintenance WHERE workspace_id=$1 AND monitor_id=$2 AND starts_at<=$3 AND ends_at>$3
	),$3)) WHERE workspace_id=$1 AND id=$2 AND heartbeat_deferred_until>$3`, ws, id, now)
	return err
}

func (s *Store) PublishStatus(ctx context.Context, ws, monitorID, name, hash string) error {
	return affected(s.DB(ctx).Exec(ctx, `INSERT INTO status_pages(workspace_id,monitor_id,public_name,capability_digest)
		SELECT workspace_id,id,$3,$4 FROM monitors WHERE workspace_id=$1 AND id=$2 AND retired_at IS NULL FOR SHARE
		ON CONFLICT(workspace_id,monitor_id) DO UPDATE SET public_name=excluded.public_name,capability_digest=excluded.capability_digest`,
		ws, monitorID, name, hash))
}

func (s *Store) UnpublishStatus(ctx context.Context, ws, monitorID string) error {
	return affected(s.DB(ctx).Exec(ctx, `DELETE FROM status_pages WHERE workspace_id=$1 AND monitor_id=$2`, ws, monitorID))
}

func (s *Store) StatusProjection(ctx context.Context, hash string) (*api.StatusProjection, error) {
	return queryOne[api.StatusProjection](ctx, s.DB(ctx), `SELECT p.public_name AS name,
		CASE WHEN NOT m.enabled THEN 'paused'
			WHEN EXISTS(SELECT FROM monitor_maintenance w WHERE (w.workspace_id,w.monitor_id)=(p.workspace_id,p.monitor_id)
				AND now()>=w.starts_at AND now()<w.ends_at) THEN 'maintenance'
			ELSE coalesce((SELECT o.status FROM monitor_observations o WHERE (o.workspace_id,o.monitor_id)=(p.workspace_id,p.monitor_id)
				AND o.observed_at>now()-interval '30 days' ORDER BY o.observed_at DESC,o.id DESC LIMIT 1),'unknown') END AS state,
		coalesce((SELECT jsonb_agg(to_jsonb(day_stats) ORDER BY day) FROM (
			SELECT to_char(o.observed_at AT TIME ZONE 'UTC','YYYY-MM-DD') AS day,
				count(*) FILTER (WHERE o.status='up' AND NOT o.maintenance) AS up,
				count(*) FILTER (WHERE o.status='down' AND NOT o.maintenance) AS down,
				count(*) FILTER (WHERE o.maintenance) AS maintenance FROM monitor_observations o
			WHERE (o.workspace_id,o.monitor_id)=(p.workspace_id,p.monitor_id)
				AND o.observed_at>=date_trunc('day',now(),'UTC')-interval '29 days' GROUP BY 1
		) day_stats),'[]'::jsonb) AS history
		FROM status_pages p JOIN monitors m ON (m.workspace_id,m.id)=(p.workspace_id,p.monitor_id)
		JOIN workspaces ws ON ws.id=p.workspace_id WHERE p.capability_digest=$1 AND coalesce(ws.expires_at,'infinity')>now()`, hash)
}

func (s *Store) ReceiveHeartbeat(ctx context.Context, hash string) error {
	return s.Tx(ctx, func(tx pgx.Tx) error {
		var ws, id string
		err := tx.QueryRow(ctx, `SELECT m.workspace_id,m.id FROM monitors m JOIN workspaces w ON w.id=m.workspace_id
			WHERE m.heartbeat_digest=$1 AND m.enabled AND coalesce(w.expires_at,'infinity')>clock_timestamp()
			FOR NO KEY UPDATE OF m`, hash).Scan(&ws, &id)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return mapErr(err)
		}
		return s.observeHeartbeat(ctx, tx, ws, id, true)
	})
}

func (s *Store) observeHeartbeat(ctx context.Context, tx pgx.Tx, ws, id string, ping bool) error {
	m, err := s.monitor(ctx, tx, ws, id, true)
	if err != nil {
		return err
	}
	var now time.Time
	if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		return err
	}
	due := m.HeartbeatDue
	var deferred *time.Time
	if err := tx.QueryRow(ctx, `SELECT heartbeat_deferred_until FROM monitors WHERE workspace_id=$1 AND id=$2`, ws, id).Scan(&deferred); err != nil {
		return err
	}
	overdue := due != nil && !due.After(now)
	at := due
	if deferred != nil {
		at = deferred
	}
	for at != nil && !at.After(now) {
		if err := recordObservation(ctx, tx, ws, m, *at, "down", "heartbeat_overdue", nil, nil); err != nil {
			return err
		}
		// Each deferral advances to a window end. A late poll or ping can
		// cross multiple overlapping windows before it sees an unmasked miss.
		if err := tx.QueryRow(ctx, `SELECT max(ends_at) FROM monitor_maintenance WHERE workspace_id=$1 AND monitor_id=$2
			AND starts_at<=$3 AND ends_at>$3`, ws, id, *at).Scan(&deferred); err != nil {
			return err
		}
		at = deferred
		if at == nil {
			due = nil
		}
	}
	if ping {
		interval := time.Duration(*m.HeartbeatSeconds) * time.Second
		var recent bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM monitor_observations WHERE workspace_id=$1 AND monitor_id=$2
			AND status='up' AND observed_at>$3)`, ws, id, now.Add(-interval)).Scan(&recent); err != nil {
			return err
		}
		if overdue || m.HeartbeatDue == nil || !recent {
			if err := recordObservation(ctx, tx, ws, m, now, "up", "heartbeat_received", nil, nil); err != nil {
				return err
			}
		}
		next := now.Add(interval)
		due, deferred = &next, nil
	}
	_, err = tx.Exec(ctx, `UPDATE monitors SET heartbeat_due=$3,heartbeat_deferred_until=$4 WHERE workspace_id=$1 AND id=$2`, ws, id, due, deferred)
	return err
}

func (s *Store) PollMonitoring(ctx context.Context) error {
	if err := s.Tx(ctx, func(tx pgx.Tx) error {
		if err := s.checkExecution(ctx, tx); err != nil {
			return err
		}
		var ws, id string
		err := tx.QueryRow(ctx, `SELECT m.workspace_id,m.id FROM monitors m JOIN workspaces w ON w.id=m.workspace_id
			WHERE m.kind='heartbeat' AND m.enabled AND m.heartbeat_due IS NOT NULL
			AND coalesce(m.heartbeat_deferred_until,m.heartbeat_due)<=now() AND coalesce(w.expires_at,'infinity')>now()
			ORDER BY coalesce(m.heartbeat_deferred_until,m.heartbeat_due),m.id LIMIT 1 FOR NO KEY UPDATE OF m SKIP LOCKED`).Scan(&ws, &id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return s.observeHeartbeat(ctx, tx, ws, id, false)
	}); err != nil {
		return err
	}
	return s.projectSyntheticObservation(ctx)
}

// This predicate matches workflow_monitor_projection_ready. Previously
// projected history and active runs do not participate in an idle poll.
const dueMonitorProjection = `SELECT workspace_id,monitor_projection_id,id,scheduled_for,status FROM workflow_runs
	WHERE monitor_projection_id IS NOT NULL AND status NOT IN ('running','waiting')
	ORDER BY scheduled_for,id LIMIT 1 FOR NO KEY UPDATE SKIP LOCKED`

func (s *Store) projectSyntheticObservation(ctx context.Context) error {
	return s.Tx(ctx, func(tx pgx.Tx) error {
		if err := s.checkExecution(ctx, tx); err != nil {
			return err
		}
		var ws, id, run, status string
		var at time.Time
		err := tx.QueryRow(ctx, dueMonitorProjection).Scan(&ws, &id, &run, &at, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		m, err := s.monitor(ctx, tx, ws, id, true)
		if err != nil {
			return err
		}
		var expiry *time.Time
		reason := "incomplete"
		switch status {
		case "succeeded", "failed":
			if err := tx.QueryRow(ctx, `SELECT min(a.certificate_expires_at) FROM workflow_steps st JOIN deliveries d
				ON (d.workspace_id,d.id)=(st.workspace_id,st.delivery_id) JOIN delivery_attempts a
				ON (a.workspace_id,a.delivery_id,a.id)=(d.workspace_id,d.id,d.settled_attempt_id)
				WHERE (st.workspace_id,st.run_id)=($1,$2)`, ws, run).Scan(&expiry); err != nil {
				return err
			}
			if status == "failed" {
				status, reason = "down", "failed"
				if expiry != nil && !expiry.After(at) {
					reason = "tls_expired"
				}
			} else {
				status, reason = "up", "passed"
				if m.TLSWarningDays > 0 {
					if expiry == nil {
						status, reason = "down", "tls_unavailable"
					} else if !expiry.After(at.AddDate(0, 0, m.TLSWarningDays)) {
						status, reason = "down", "tls_expiring"
					}
				}
			}
		default:
			status = "unknown"
		}
		if err := recordObservation(ctx, tx, ws, m, at, status, reason, &run, expiry); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE workflow_runs SET monitor_projection_id=NULL WHERE workspace_id=$1 AND id=$2`, ws, run)
		return err
	})
}

func recordObservation(ctx context.Context, q DBTX, ws string, m *api.Monitor, at time.Time, status, reason string, run *string, expiry *time.Time) error {
	id := ids.New()
	var maintenance bool
	err := q.QueryRow(ctx, `INSERT INTO monitor_observations(workspace_id,monitor_id,id,observed_at,status,reason,maintenance,workflow_run_id,certificate_expires_at)
		VALUES ($1,$2,$3,$4,$5,$6,EXISTS(SELECT FROM monitor_maintenance w WHERE (w.workspace_id,w.monitor_id)=($1,$2)
			AND $4>=w.starts_at AND $4<w.ends_at),$7,$8) ON CONFLICT (workspace_id,workflow_run_id) DO NOTHING RETURNING maintenance`,
		ws, m.ID, id, at, status, reason, run, expiry).Scan(&maintenance)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || status != "down" || maintenance || !m.Enabled {
		return err
	}
	var incident, kind string
	err = q.QueryRow(ctx, `UPDATE incidents SET failures=failures+1,last_seen_at=clock_timestamp()
		WHERE (workspace_id,id)=($1,(SELECT id FROM incidents WHERE workspace_id=$1 AND monitor_id=$2 AND group_until>clock_timestamp()
		ORDER BY opened_at DESC LIMIT 1)) RETURNING id`, ws, m.ID).Scan(&incident)
	kind = "failure"
	if errors.Is(err, pgx.ErrNoRows) {
		incident, kind = ids.New(), "opened"
		_, err = q.Exec(ctx, `INSERT INTO incidents(workspace_id,id,monitor_id,opened_at,group_until,last_seen_at,failures)
			SELECT $1,$2,$3,ts,ts+make_interval(secs=>$4),ts,1 FROM (SELECT clock_timestamp() AS ts) t`,
			ws, incident, m.ID, m.IncidentWindowSeconds)
	}
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `INSERT INTO incident_timeline(workspace_id,incident_id,id,kind,observation_id) VALUES ($1,$2,$3,$4,$5)`,
		ws, incident, ids.New(), kind, id)
	return err
}

func (s *Store) Incidents(ctx context.Context, ws, monitor string, p PageParams) (api.Page[api.Incident], error) {
	rows, err := queryAll[api.Incident](ctx, s.DB(ctx), `SELECT `+incidentCols+` FROM incidents WHERE workspace_id=$1
		AND ($2::uuid IS NULL OR monitor_id=$2) AND ($3::uuid IS NULL OR id<$3) ORDER BY id DESC LIMIT $4`,
		ws, nullable(monitor), nullable(p.Cursor), p.limit()+1)
	return page(rows, p.limit(), func(i api.Incident) string { return i.ID }), err
}

func (s *Store) IncidentTimeline(ctx context.Context, ws, id string, p PageParams) (api.Page[api.IncidentEntry], error) {
	if _, err := queryOne[api.Incident](ctx, s.DB(ctx), `SELECT `+incidentCols+` FROM incidents WHERE workspace_id=$1 AND id=$2`, ws, id); err != nil {
		return api.Page[api.IncidentEntry]{}, err
	}
	rows, err := queryAll[api.IncidentEntry](ctx, s.DB(ctx), `SELECT id,at,kind,observation_id,actor_id FROM incident_timeline
		WHERE workspace_id=$1 AND incident_id=$2 AND ($3::uuid IS NULL OR id<$3) ORDER BY id DESC LIMIT $4`, ws, id, nullable(p.Cursor), p.limit()+1)
	return page(rows, p.limit(), func(i api.IncidentEntry) string { return i.ID }), err
}

func (s *Store) SetIncidentResolved(ctx context.Context, ws, id, actor string, resolved bool) (*api.Incident, error) {
	q := s.DB(ctx)
	incident, err := queryOne[api.Incident](ctx, q, `SELECT `+incidentCols+` FROM incidents WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, ws, id)
	if err != nil || (incident.ResolvedAt != nil) == resolved {
		return incident, err
	}
	incident, err = queryOne[api.Incident](ctx, q, `UPDATE incidents SET resolved_at=CASE WHEN $3 THEN clock_timestamp() END
		WHERE workspace_id=$1 AND id=$2 RETURNING `+incidentCols, ws, id, resolved)
	if err != nil {
		return nil, err
	}
	kind := "reopened"
	if resolved {
		kind = "resolved"
	}
	_, err = q.Exec(ctx, `INSERT INTO incident_timeline(workspace_id,incident_id,id,kind,actor_id) VALUES ($1,$2,$3,$4,$5)`, ws, id, ids.New(), kind, actor)
	return incident, err
}

func (s *Store) cleanMonitoring(ctx context.Context) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM monitor_observations WHERE observed_at<now()-interval '30 days';
		DELETE FROM monitor_maintenance WHERE ends_at<now()-interval '7 days';
		DELETE FROM incidents WHERE last_seen_at<now()-interval '90 days'`)
	return err
}
