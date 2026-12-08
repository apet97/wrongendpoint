package store

import (
	"context"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
	"time"
)

const alertCols = `id,name,kind,threshold,subject_destination_id,destination_id,format,cooldown_seconds,enabled,created_at,updated_at`
const firingCols = `id,rule_id,subject_destination_id,kind,destination_id,observed,threshold,fired_at,outcome,response_status`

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
func (s *Store) SaveAlert(ctx context.Context, ws, id string, b api.AlertInput) (*api.AlertRule, error) {
	q := `update alert_rules set name=$3,kind=$4,threshold=$5,subject_destination_id=$6,destination_id=$7,format=$8,cooldown_seconds=$9,enabled=$10,next_check=now(),updated_at=clock_timestamp() where workspace_id=$1 and id=$2`
	if id == "" {
		id = ids.New()
		q = `insert into alert_rules(workspace_id,id,name,kind,threshold,subject_destination_id,destination_id,format,cooldown_seconds,enabled) values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`
	}
	return queryOne[api.AlertRule](ctx, s.DB(ctx), q+` returning `+alertCols, ws, id, b.Name, b.Kind, b.Threshold, b.SubjectDestinationID, b.DestinationID, b.Format, b.CooldownSeconds, b.Enabled)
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
		return nil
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
