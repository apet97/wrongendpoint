package store

import (
	"context"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
	"time"
)

const alertCols = `id,name,kind,threshold,subject_destination_id,destination_id,format,cooldown_seconds,enabled,created_at,updated_at,monitor_id`
const firingCols = `id,rule_id,subject_destination_id,kind,destination_id,observed,threshold,fired_at,outcome,response_status,incident_id`

func (s *Store) AlertRule(ctx context.Context, ws, id string) (*api.AlertRule, error) {
	return queryOne[api.AlertRule](ctx, s.DB(ctx), `select `+alertCols+` from alert_rules where workspace_id=$1 and id=$2`, ws, id)
}
func (s *Store) AlertRules(ctx context.Context, ws string, p PageParams) (api.Page[api.AlertRule], error) {
	n := p.limit()
	v, err := queryAll[api.AlertRule](ctx, s.DB(ctx), `select `+alertCols+` from alert_rules where workspace_id=$1 and ($2::uuid is null or id<$2) order by id desc limit $3`, ws, nullable(p.Cursor), n+1)
	return page(v, n, func(v api.AlertRule) string { return v.ID }), err
}
func (s *Store) AlertHistory(ctx context.Context, ws string, p PageParams) (api.Page[api.AlertFiring], error) {
	n := p.limit()
	v, err := queryAll[api.AlertFiring](ctx, s.DB(ctx), `SELECT `+firingCols+`,
        (SELECT row_to_json(op) FROM (SELECT `+synchronousOperationCols+synchronousOperationFrom+`
            WHERE d.workspace_id=f.workspace_id AND d.id=f.id AND d.trigger='synchronous') op) AS receiver_operation
        FROM alert_firings f WHERE workspace_id=$1 AND ($2::uuid IS NULL OR id<$2) ORDER BY id DESC LIMIT $3`, ws, nullable(p.Cursor), n+1)
	return page(v, n, func(v api.AlertFiring) string { return v.ID }), err
}

// Lock monitor and rule mutations before taking any of their row locks.
// Retirement also uses this lock to fence new monitor bindings.
func lockMonitorAlertEdits(ctx context.Context, q DBTX, ws string) error {
	_, err := q.Exec(ctx, `SELECT pg_advisory_xact_lock(762454,hashtext($1))`, ws)
	return err
}

func (s *Store) SaveAlert(ctx context.Context, ws, id string, b api.AlertInput) (*api.AlertRule, error) {
	q := s.DB(ctx)
	var revision *int64
	if b.MonitorID != nil {
		if id == "" {
			if err := lockMonitorAlertEdits(ctx, q, ws); err != nil {
				return nil, err
			}
		}
		pinned, err := workflowDestinationRevision(ctx, q, ws, b.DestinationID)
		if err != nil {
			return nil, err
		}
		monitor, err := s.monitor(ctx, q, ws, *b.MonitorID, false)
		if err != nil {
			return nil, err
		}
		if monitor.RetiredAt != nil {
			return nil, ErrNotFound
		}
		revision = &pinned
	}
	sql := `update alert_rules set name=$3,kind=$4,threshold=$5,subject_destination_id=$6,destination_id=$7,format=$8,cooldown_seconds=$9,enabled=$10,monitor_id=$11,monitor_destination_revision=$12,next_check=now(),updated_at=clock_timestamp() where workspace_id=$1 and id=$2`
	if id == "" {
		id = ids.New()
		sql = `insert into alert_rules(workspace_id,id,name,kind,threshold,subject_destination_id,destination_id,format,cooldown_seconds,enabled,monitor_id,monitor_destination_revision) values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`
	}
	return queryOne[api.AlertRule](ctx, q, sql+` returning `+alertCols, ws, id, b.Name, b.Kind, b.Threshold, b.SubjectDestinationID, b.DestinationID, b.Format, b.CooldownSeconds, b.Enabled, b.MonitorID, revision)
}
func (s *Store) DeleteAlert(ctx context.Context, ws, id string) error {
	_, err := s.DB(ctx).Exec(ctx, `delete from alert_rules where workspace_id=$1 and id=$2`, ws, id)
	return err
}

type AlertNotice struct {
	api.AlertFiring
	WorkspaceID, Format, URL string
	Auth                     *api.DestinationAuth
	Timeout                  time.Duration
	DispatchVersion          int64
	Blocked                  bool
}
type dueAlert struct {
	api.AlertRule
	WorkspaceID string
}

const alertLock int64 = 0x5745414c455254
const alertLockClass int32 = 0x5745414c

func (s *Store) ReserveAlerts(ctx context.Context, requireVerified bool) ([]AlertNotice, error) {
	var notices []AlertNotice
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		var locked bool
		// Coordinate with older workers, then fence just this schema's rules.
		const acquire = `SELECT CASE WHEN pg_try_advisory_xact_lock_shared($1)
			THEN pg_try_advisory_xact_lock($2, ` + maintenanceNamespace + `)
			ELSE false END`
		if err := tx.QueryRow(ctx, acquire, alertLock, alertLockClass).Scan(&locked); err != nil || !locked {
			return err
		}
		rules, err := queryAll[dueAlert](ctx, tx, `select `+alertCols+`,workspace_id from alert_rules where enabled and next_check<=now() and (last_fired_at is null or last_fired_at+cooldown_seconds*interval '1 second'<=now()) order by next_check,id limit 32 for update skip locked`)
		if err != nil {
			return err
		}
		for _, r := range rules {
			var observed int64
			switch r.Kind {
			case "monitor_incident":
				if err := reserveIncidentAlert(ctx, tx, r); err != nil {
					return err
				}
				continue
			case "destination_failing":
				err = tx.QueryRow(ctx, `select consecutive_failures from destination_state where workspace_id=$1 and destination_id=$2`, r.WorkspaceID, r.SubjectDestinationID).Scan(&observed)
			case "dead_letters_over":
				err = tx.QueryRow(ctx, `select count(*) from deliveries where workspace_id=$1 and connector_id IS NULL and status='dead'`, r.WorkspaceID).Scan(&observed)
			case "queue_oldest_due_over":
				err = tx.QueryRow(ctx, `select coalesce(floor(extract(epoch from (now()-min(next_attempt_at)))),0)::bigint from deliveries where workspace_id=$1 and status='pending' and next_attempt_at<=now()`, r.WorkspaceID).Scan(&observed)
			}
			if err != nil {
				return err
			}
			fired := observed > int64(r.Threshold) || (r.Kind == "destination_failing" && observed == int64(r.Threshold))
			if _, err = tx.Exec(ctx, `update alert_rules set next_check=now()+case when $2 then cooldown_seconds else 15 end*interval '1 second',last_fired_at=case when $2 then now() else last_fired_at end where id=$1`, r.ID, fired); err != nil {
				return err
			}
			if !fired {
				continue
			}
			entry := AlertNotice{WorkspaceID: r.WorkspaceID, Format: r.Format, AlertFiring: api.AlertFiring{ID: ids.New(), RuleID: r.ID, SubjectDestinationID: r.SubjectDestinationID, Kind: r.Kind, DestinationID: r.DestinationID, Observed: observed, Threshold: r.Threshold, Outcome: "reserved"}}
			if err = tx.QueryRow(ctx, `insert into alert_firings(id,workspace_id,rule_id,kind,destination_id,observed,threshold,subject_destination_id) values($1,$2,$3,$4,$5,$6,$7,$8) returning fired_at`, entry.ID, r.WorkspaceID, r.ID, r.Kind, r.DestinationID, observed, r.Threshold, r.SubjectDestinationID).Scan(&entry.FiredAt); err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, `DELETE FROM alert_firings f WHERE f.workspace_id=$1
				AND f.id < (SELECT id FROM alert_firings WHERE workspace_id=$1 ORDER BY id DESC OFFSET 999 LIMIT 1)
				AND NOT (f.incident_id IS NOT NULL AND f.outcome='reserved' AND f.fired_at>now()-interval '1 day')
				AND NOT EXISTS(SELECT FROM deliveries d WHERE (d.workspace_id,d.id)=(f.workspace_id,f.id)
					AND d.synchronous_action='alert.send' AND d.status IN ('running','held'))`, r.WorkspaceID); err != nil {
				return err
			}
			var authType string
			var cipher []byte
			var ms int
			if err = tx.QueryRow(ctx, `select url,auth_type,auth_ciphertext,timeout_ms,dispatch_version,
				paused or archived_at is not null or ($3 and not destination_proven(verified_at,verification_method,proof_revision,dispatch_version))
				from destinations where workspace_id=$1 and id=$2`, r.WorkspaceID, r.DestinationID, requireVerified).
				Scan(&entry.URL, &authType, &cipher, &ms, &entry.DispatchVersion, &entry.Blocked); err != nil {
				return err
			}
			entry.Timeout = time.Duration(ms) * time.Millisecond
			if !entry.Blocked {
				entry.Auth, err = s.openAuth(r.WorkspaceID, r.DestinationID, authType, cipher)
				if err != nil {
					entry.Blocked = true
				}
			}
			notices = append(notices, entry)
		}
		incidentNotices, err := pendingIncidentAlerts(ctx, tx)
		notices = append(notices, incidentNotices...)
		return err
	})
	if err != nil {
		return nil, err
	}
	return notices, nil
}
func (s *Store) FinishAlert(ctx context.Context, n AlertNotice, outcome string) error {
	_, err := s.Pool.Exec(ctx, `UPDATE alert_firings f SET outcome=$3 WHERE f.workspace_id=$1 AND f.id=$2 AND f.outcome='reserved'
		AND NOT EXISTS(SELECT FROM deliveries d WHERE (d.workspace_id,d.id)=(f.workspace_id,f.id) AND d.trigger='synchronous')`, n.WorkspaceID, n.ID, outcome)
	return err
}

// The caller received a definite pre-reservation admission failure. Keep
// the same firing eligible, with bounded spacing and its original expiry.
func (s *Store) DeferIncidentAlert(ctx context.Context, n AlertNotice) error {
	_, err := s.DB(ctx).Exec(ctx, `UPDATE alert_firings f SET
		next_attempt_at=least(f.fired_at+interval '1 day',clock_timestamp()+interval '2 seconds')
		WHERE (f.workspace_id,f.id)=($1,$2) AND f.incident_id IS NOT NULL AND f.outcome='reserved'
		AND NOT EXISTS(SELECT FROM deliveries d WHERE (d.workspace_id,d.id)=(f.workspace_id,f.id) AND d.trigger='synchronous')`, n.WorkspaceID, n.ID)
	return err
}

func reserveIncidentAlert(ctx context.Context, tx pgx.Tx, r dueAlert) error {
	tag, err := tx.Exec(ctx, `WITH eligible AS (
		SELECT i.id,i.failures FROM incidents i JOIN monitors m ON (m.workspace_id,m.id)=(i.workspace_id,i.monitor_id)
		WHERE i.workspace_id=$1 AND i.monitor_id=$2 AND i.opened_at>=$3 AND i.resolved_at IS NULL AND m.enabled
		  AND i.opened_at>now()-interval '1 day'
		  AND NOT EXISTS (SELECT FROM incident_alerts a WHERE (a.workspace_id,a.incident_id,a.rule_id)=(i.workspace_id,i.id,$4))
		  AND NOT EXISTS (SELECT FROM monitor_maintenance w WHERE (w.workspace_id,w.monitor_id)=(i.workspace_id,i.monitor_id)
			AND w.starts_at<=now() AND w.ends_at>now())
		ORDER BY i.opened_at,i.id LIMIT 1
	), reserved AS (
		INSERT INTO incident_alerts(workspace_id,incident_id,rule_id) SELECT $1,id,$4 FROM eligible
		ON CONFLICT DO NOTHING RETURNING incident_id
	)
	INSERT INTO alert_firings (id,workspace_id,rule_id,kind,destination_id,observed,threshold,incident_id)
	SELECT $5,$1,$4,'monitor_incident',$6,e.failures,0,e.id FROM eligible e JOIN reserved a ON a.incident_id=e.id`,
		r.WorkspaceID, r.MonitorID, r.UpdatedAt, r.ID, ids.New(), r.DestinationID)
	if err != nil {
		return err
	}
	fired := tag.RowsAffected() != 0
	_, err = tx.Exec(ctx, `UPDATE alert_rules SET next_check=now()+CASE WHEN $2 THEN cooldown_seconds ELSE 5 END*interval '1 second',
		last_fired_at=CASE WHEN $2 THEN now() ELSE last_fired_at END WHERE id=$1`, r.ID, fired)
	return err
}

func pendingIncidentAlerts(ctx context.Context, tx pgx.Tx) ([]AlertNotice, error) {
	return queryAll[AlertNotice](ctx, tx, `SELECT f.id,f.workspace_id,f.rule_id,f.incident_id,f.kind,f.destination_id,
		f.observed,f.threshold,f.fired_at,f.outcome,NULL::int AS response_status,NULL::uuid AS subject_destination_id,NULL::jsonb AS receiver_operation,
		coalesce(r.format,'generic') AS format,coalesce(d.url,'') AS url,coalesce(r.monitor_destination_revision,0) AS dispatch_version,
		( r.id IS NULL OR NOT r.enabled OR r.kind<>'monitor_incident' OR r.destination_id<>f.destination_id
			OR r.monitor_id IS DISTINCT FROM i.monitor_id OR i.id IS NULL OR i.resolved_at IS NOT NULL OR NOT m.enabled
			OR d.id IS NULL OR d.paused OR d.archived_at IS NOT NULL OR d.auth_type<>'none'
			OR d.dispatch_version IS DISTINCT FROM r.monitor_destination_revision
			OR NOT destination_proven(d.verified_at,d.verification_method,d.proof_revision,d.dispatch_version,d.operator_proof_expires_at)
			OR f.fired_at<=now()-interval '1 day') AS blocked
		FROM alert_firings f LEFT JOIN alert_rules r ON (r.workspace_id,r.id)=(f.workspace_id,f.rule_id)
		LEFT JOIN incidents i ON (i.workspace_id,i.id)=(f.workspace_id,f.incident_id)
		LEFT JOIN monitors m ON (m.workspace_id,m.id)=(i.workspace_id,i.monitor_id)
		LEFT JOIN destinations d ON (d.workspace_id,d.id)=(f.workspace_id,f.destination_id)
		WHERE f.incident_id IS NOT NULL AND f.outcome='reserved' AND f.next_attempt_at<=now()
		AND NOT EXISTS(SELECT FROM deliveries d WHERE (d.workspace_id,d.id)=(f.workspace_id,f.id) AND d.trigger='synchronous')
		ORDER BY f.next_attempt_at,f.fired_at,f.id LIMIT 32`)
}
