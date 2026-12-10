package store

import (
	"context"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

var ErrPerformanceLimits = errors.New("performance settings exceed the grant or shared execution limits")
var ErrPerformanceStopped = errors.New("the performance sample cannot dispatch")

// PerformancePaced indicates the remaining cooldown measured by PostgreSQL.
type PerformancePaced struct {
	Wait time.Duration
}

func (*PerformancePaced) Error() string { return "the performance grant is pacing transmissions" }

const PerformanceDispatchWindow = 500 * time.Millisecond
const performanceStageTolerance = 50 * time.Millisecond

// Give the shared durable claim and reservation time to run before the due
// date. Dispatch still uses the same due date, deadline and rate gate.
const performancePrepareLead = 200 * time.Millisecond
const PerformanceRetryBackoff = 150 * time.Millisecond

type PerformanceOpportunity struct {
	Stage       int
	Concurrency int
	Offset      time.Duration
	StageEnd    time.Duration
}

// PerformancePlan inverts the cumulative arrival curve on a 10ms grid.
// A steady stage offers rate × seconds requests. A ramp linearly changes
// from the previous stage's rate (zero initially) to its configured rate.
func PerformancePlan(stages []api.PerformanceStage) ([]PerformanceOpportunity, time.Duration, error) {
	if len(stages) == 0 || len(stages) > 8 {
		return nil, 0, ErrPerformanceLimits
	}
	plan := make([]PerformanceOpportunity, 0)
	var offset time.Duration
	previous := 0
	for index, stage := range stages {
		if stage.Seconds < 1 || stage.Seconds > 60 || stage.Rate < 1 || stage.Rate > 40 || stage.Concurrency < 1 || stage.Concurrency > 16 ||
			(stage.Kind != "steady" && stage.Kind != "ramp") {
			return nil, 0, ErrPerformanceLimits
		}
		end := offset + time.Duration(stage.Seconds)*time.Second
		if end > 120*time.Second {
			return nil, 0, ErrPerformanceLimits
		}
		if stage.Kind == "steady" {
			for n := range stage.Rate * stage.Seconds {
				at := time.Duration(n*100/stage.Rate) * 10 * time.Millisecond
				plan = append(plan, PerformanceOpportunity{index, stage.Concurrency, offset + at, end})
			}
		} else {
			offered := 0
			for tick := 0; tick < stage.Seconds*100; tick++ {
				// Integrate the linear ramp and place an arrival at the
				// center of each unit of cumulative demand.
				at := float64(tick+1) / 100
				expected := float64(previous)*at + float64(stage.Rate-previous)*at*at/(2*float64(stage.Seconds))
				if int(math.Floor(expected+0.5)) > offered {
					plan = append(plan, PerformanceOpportunity{index, stage.Concurrency, offset + time.Duration(tick)*10*time.Millisecond, end})
					offered++
				}
			}
		}
		if len(plan) > 1000 {
			return nil, 0, ErrPerformanceLimits
		}
		offset, previous = end, stage.Rate
	}
	if len(plan) == 0 {
		return nil, 0, ErrPerformanceLimits
	}
	return plan, offset, nil
}

const performanceGrantCols = "destination_id,destination_revision,revision,enabled,method,max_rate,max_concurrency,max_transmissions"

func (s *Store) PerformanceGrant(ctx context.Context, ws, dest string, lock bool) (*api.PerformanceGrant, error) {
	suffix := ""
	if lock {
		suffix = " FOR SHARE"
	}
	return queryOne[api.PerformanceGrant](ctx, s.DB(ctx), "SELECT "+performanceGrantCols+` FROM performance_grants WHERE workspace_id=$1 AND destination_id=$2`+suffix, ws, dest)
}

func (s *Store) SetPerformanceGrant(ctx context.Context, ws string, d *api.Destination, b api.PerformanceGrantInput) (*api.PerformanceGrant, error) {
	// Use the same lock order as reservation and dispatch.
	if _, err := s.lockPerformanceGrant(ctx, ws, d.ID); err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if b.Enabled {
		if err := s.CheckProxyDestination(ctx, ws, d, b.Method); err != nil {
			return nil, err
		}
		if err := s.DB(ctx).QueryRow(ctx, `SELECT timeout_ms FROM destinations WHERE workspace_id=$1 AND id=$2`, ws, d.ID).Scan(&d.TimeoutMs); err != nil {
			return nil, err
		}
		if err := s.checkPerformanceCapacity(ctx, ws, d, b.MaxRate, b.MaxConcurrency, b.MaxTransmissions); err != nil {
			return nil, err
		}
	}
	return queryOne[api.PerformanceGrant](ctx, s.DB(ctx), `INSERT INTO performance_grants (workspace_id,destination_id,destination_revision,enabled,method,max_rate,max_concurrency,max_transmissions)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT (workspace_id,destination_id) DO UPDATE
		SET destination_revision=EXCLUDED.destination_revision,revision=performance_grants.revision+1,
		    enabled=EXCLUDED.enabled,method=EXCLUDED.method,max_rate=EXCLUDED.max_rate,
		    max_concurrency=EXCLUDED.max_concurrency,max_transmissions=EXCLUDED.max_transmissions
		RETURNING `+performanceGrantCols, ws, d.ID, d.DispatchVersion, b.Enabled, b.Method, b.MaxRate, b.MaxConcurrency, b.MaxTransmissions)
}

func (s *Store) checkPerformanceCapacity(ctx context.Context, ws string, d *api.Destination, rate, concurrency, transmissions int) error {
	var slots, minute int
	err := s.DB(ctx).QueryRow(ctx, `SELECT outbound_slots,outbound_per_minute FROM workspaces
		WHERE id=$1 AND (expires_at IS NULL OR expires_at>clock_timestamp()) FOR SHARE`, ws).Scan(&slots, &minute)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrPerformanceLimits
	}
	if err != nil {
		return err
	}
	if rate*60 > minute || transmissions > minute || concurrency > min(slots, d.MaxConcurrency) || d.TimeoutMs > 5000 ||
		(d.RateLimitPerSec > 0 && float64(rate) > d.RateLimitPerSec) {
		return ErrPerformanceLimits
	}
	return nil
}

// Bind verifies both current proof and the load-specific grant and resolves
// the exact destination and grant revisions stored with each profile.
func (s *Store) BindPerformanceProfile(ctx context.Context, ws string, d *api.Destination, p *api.PerformanceProfile, transmissions int) error {
	g, err := s.PerformanceGrant(ctx, ws, d.ID, true)
	if errors.Is(err, ErrNotFound) {
		return ErrDestinationBinding
	}
	if err != nil {
		return err
	}
	if !g.Enabled || g.DestinationRevision != d.DispatchVersion {
		return ErrDestinationBinding
	}
	if err := s.CheckProxyDestination(ctx, ws, d, g.Method); err != nil {
		return err
	}
	if err := s.DB(ctx).QueryRow(ctx, `SELECT timeout_ms FROM destinations WHERE workspace_id=$1 AND id=$2`, ws, d.ID).Scan(&d.TimeoutMs); err != nil {
		return err
	}
	p.DestinationTimeoutMs = d.TimeoutMs
	if p.EnvironmentID != "" {
		var id string
		err := s.DB(ctx).QueryRow(ctx, `SELECT id FROM environments WHERE workspace_id=$1 AND id=$2 FOR SHARE`, ws, p.EnvironmentID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrDestinationBinding
		}
		if err != nil {
			return err
		}
	}
	if p.DestinationRevision != 0 && (p.DestinationRevision != d.DispatchVersion || p.GrantRevision != g.Revision) {
		return ErrDestinationBinding
	}
	if p.Retry503 && g.Method != "GET" {
		return ErrPerformanceLimits
	}
	rate, concurrency := 0, 0
	for _, stage := range p.Stages {
		rate = max(rate, stage.Rate)
		concurrency = max(concurrency, stage.Concurrency)
	}
	if p.Retry503 {
		transmissions *= 2
		rate *= 2
	}
	if rate > g.MaxRate || concurrency > g.MaxConcurrency || transmissions > g.MaxTransmissions {
		return ErrPerformanceLimits
	}
	if err := s.checkPerformanceCapacity(ctx, ws, d, rate, concurrency, transmissions); err != nil {
		return err
	}
	p.Method, p.DestinationRevision, p.GrantRevision = g.Method, d.DispatchVersion, g.Revision
	return nil
}

type performanceVersion struct {
	Definition api.PerformanceProfile
}

func (s *Store) PerformanceProfiles(ctx context.Context, ws string) ([]api.PerformanceProfile, error) {
	rows, err := queryAll[performanceVersion](ctx, s.DB(ctx), `SELECT v.definition FROM performance_profiles p
		JOIN performance_profile_revisions v ON (v.workspace_id,v.profile_id,v.revision)=(p.workspace_id,p.id,p.revision)
		WHERE p.workspace_id=$1 ORDER BY p.id DESC`, ws)
	result := make([]api.PerformanceProfile, 0, len(rows))
	for _, r := range rows {
		result = append(result, r.Definition)
	}
	return result, err
}

func (s *Store) PerformanceProfile(ctx context.Context, ws, id string, rev int64) (*api.PerformanceProfile, error) {
	r, err := queryOne[performanceVersion](ctx, s.DB(ctx), `SELECT v.definition FROM performance_profiles p
		JOIN performance_profile_revisions v ON (v.workspace_id,v.profile_id)=(p.workspace_id,p.id)
		WHERE p.workspace_id=$1 AND p.id=$2 AND v.revision=CASE WHEN $3::bigint=0 THEN p.revision ELSE $3 END`, ws, id, rev)
	if err != nil {
		return nil, err
	}
	return &r.Definition, nil
}

func (s *Store) requirePerformanceProfile(ctx context.Context, ws, id string) error {
	var revision int64
	err := s.DB(ctx).QueryRow(ctx, `SELECT revision FROM performance_profiles WHERE workspace_id=$1 AND id=$2`, ws, id).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func (s *Store) SavePerformanceProfile(ctx context.Context, ws string, p api.PerformanceProfile) (*api.PerformanceProfile, error) {
	db := s.DB(ctx)
	if p.ID == "" {
		if err := lockWorkspaceResource(ctx, db.(pgx.Tx), ws, "performance_profiles"); err != nil {
			return nil, err
		}
		p.ID, p.Revision = ids.New(), 1
		tag, err := db.Exec(ctx, `INSERT INTO performance_profiles (workspace_id,id,revision)
			SELECT $1,$2,1 WHERE (SELECT count(*) FROM performance_profiles WHERE workspace_id=$1)<32`, ws, p.ID)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() != 1 {
			return nil, ErrPerformanceLimits
		}
	} else {
		if p.Revision >= 100 {
			return nil, ErrPerformanceLimits
		}
		err := db.QueryRow(ctx, `UPDATE performance_profiles SET revision=revision+1 WHERE workspace_id=$1 AND id=$2 AND revision=$3
			RETURNING revision`, ws, p.ID, p.Revision).Scan(&p.Revision)
		if errors.Is(err, pgx.ErrNoRows) {
			if err = s.requirePerformanceProfile(ctx, ws, p.ID); err != nil {
				return nil, err
			}
			return nil, ErrConflict
		}
		if err != nil {
			return nil, err
		}
	}
	_, err := db.Exec(ctx, `INSERT INTO performance_profile_revisions(workspace_id,profile_id,revision,definition) VALUES($1,$2,$3,$4)`, ws, p.ID, p.Revision, p)
	return &p, err
}

const performanceRunCols = "id,profile,starts_at,stage_end_at,completed_at,cancelled,timing_rule"

func (s *Store) ExistingPerformanceRun(ctx context.Context, ws string, actor ExecutionActor, key string) (*api.PerformanceRun, error) {
	return queryOne[api.PerformanceRun](ctx, s.DB(ctx), "SELECT "+performanceRunCols+` FROM performance_runs WHERE workspace_id=$1
		AND actor_kind=$2 AND actor_id=$3 AND start_key=$4`, ws, actor.Kind, actor.ID, key)
}

func (s *Store) BeginPerformanceRun(ctx context.Context, ws string, actor ExecutionActor, key string, p api.PerformanceProfile, d *api.Destination, plan []PerformanceOpportunity, length time.Duration) (*api.PerformanceRun, bool, error) {
	db := s.DB(ctx)
	if err := lockWorkspaceResource(ctx, db.(pgx.Tx), ws, "performance_runs"); err != nil {
		return nil, false, err
	}
	prior, err := s.ExistingPerformanceRun(ctx, ws, actor, key)
	if err == nil {
		if prior.Profile.ID != p.ID || prior.Profile.Revision != p.Revision {
			return nil, false, ErrEffectKeyConflict
		}
		return prior, false, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, false, err
	}
	if err := liveExecutionActor(ctx, db, ws, actor, "performance:read", "performance:load", "destinations:read"); err != nil {
		return nil, false, err
	}
	if err := s.checkExecution(ctx, db); err != nil {
		return nil, false, err
	}
	if err := s.BindPerformanceProfile(ctx, ws, d, &p, len(plan)); err != nil {
		return nil, false, err
	}
	var retained int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM performance_runs WHERE workspace_id=$1`, ws).Scan(&retained); err != nil {
		return nil, false, err
	}
	if retained >= 200 {
		return nil, false, ErrPerformanceLimits
	}
	id := ids.New()
	run, err := queryOne[api.PerformanceRun](ctx, db, `INSERT INTO performance_runs (workspace_id,id,profile_id,profile_revision,profile,actor_kind,actor_id,session_id,
		start_key,generation,starts_at,stage_end_at)
		SELECT $1,$2,$3,$4,$5,$6,$7,$8,$9,coalesce(c.generation,c.bootstrap_generation),t.starts,t.starts+$10::interval
		FROM execution_cutover c CROSS JOIN (SELECT clock_timestamp()+interval '400 milliseconds' AS starts) t
		WHERE c.phase IN ('legacy','active') RETURNING `+performanceRunCols, ws, id, p.ID, p.Revision, p, actor.Kind, actor.ID, nullable(actor.Session), key, length.String())
	if err != nil {
		return nil, false, err
	}
	_, err = db.(pgx.Tx).CopyFrom(ctx, pgx.Identifier{"performance_samples"}, []string{"workspace_id", "run_id", "ordinal", "stage", "concurrency", "due_at", "dispatch_by"},
		pgx.CopyFromSlice(len(plan), func(i int) ([]any, error) {
			item := plan[i]
			return []any{ws, id, i + 1, item.Stage, item.Concurrency, run.StartsAt.Add(item.Offset), run.StartsAt.Add(min(item.StageEnd+performanceStageTolerance, item.Offset+PerformanceDispatchWindow))}, nil
		}))
	return run, true, err
}

type PerformanceWork struct {
	WorkspaceID string
	RunID       string
	Ordinal     int
	DueAt       time.Time
	DispatchBy  time.Time
	Profile     api.PerformanceProfile
	ActorKind   string
	ActorID     string
	SessionID   *string
}

func (s *Store) ClaimPerformanceSample(ctx context.Context) (*PerformanceWork, error) {
	var work *PerformanceWork
	err := s.Atomic(ctx, func(ctx context.Context) error {
		db := s.DB(ctx)
		var err error
		work, err = queryOne[PerformanceWork](ctx, db, `SELECT r.workspace_id,r.id AS run_id,r.profile,r.actor_kind,r.actor_id,r.session_id
			FROM performance_runs r JOIN performance_samples p ON (p.workspace_id,p.run_id)=(r.workspace_id,r.id)
			WHERE r.completed_at IS NULL AND NOT r.cancelled AND p.outcome='queued'
			  AND p.due_at<=clock_timestamp()+$1::interval AND p.dispatch_by>clock_timestamp()
			  AND (SELECT count(*) FROM performance_samples active WHERE (active.workspace_id,active.run_id)=(r.workspace_id,r.id)
				AND active.outcome='claimed')<p.concurrency
			ORDER BY p.due_at,r.id,p.ordinal LIMIT 1 FOR NO KEY UPDATE OF r SKIP LOCKED`, performancePrepareLead.String())
		if err != nil {
			return err
		}
		err = db.QueryRow(ctx, `WITH pick AS (
			SELECT p.ordinal FROM performance_samples p WHERE p.workspace_id=$1 AND p.run_id=$2 AND p.outcome='queued'
			AND p.due_at<=clock_timestamp()+$3::interval AND p.dispatch_by>clock_timestamp() AND
			(SELECT count(*) FROM performance_samples a WHERE a.workspace_id=$1 AND a.run_id=$2 AND a.outcome='claimed')<p.concurrency
			ORDER BY p.due_at,p.ordinal LIMIT 1 FOR UPDATE
		)
		UPDATE performance_samples p SET outcome='claimed',admitted_at=clock_timestamp(),claim_until=clock_timestamp()+interval '16 seconds'
		FROM pick WHERE (p.workspace_id,p.run_id,p.ordinal)=($1,$2,pick.ordinal) RETURNING p.ordinal,p.due_at,p.dispatch_by`, work.WorkspaceID, work.RunID, performancePrepareLead.String()).Scan(&work.Ordinal, &work.DueAt, &work.DispatchBy)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	})
	return work, err
}

func (w PerformanceWork) Actor() ExecutionActor {
	a := ExecutionActor{Kind: w.ActorKind, ID: w.ActorID}
	if w.SessionID != nil {
		a.Session = *w.SessionID
	}
	return a
}

func (s *Store) performanceRunCurrent(ctx context.Context, w PerformanceWork) error {
	db := s.DB(ctx)
	var current bool
	err := db.QueryRow(ctx, `SELECT NOT r.cancelled AND r.completed_at IS NULL AND r.generation=coalesce(c.generation,c.bootstrap_generation)
	    AND c.phase IN ('legacy','active') FROM performance_runs r CROSS JOIN execution_cutover c
		WHERE r.workspace_id=$1 AND r.id=$2 FOR SHARE OF r`, w.WorkspaceID, w.RunID).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !current) {
		return ErrPerformanceStopped
	}
	if err != nil {
		return err
	}
	return s.checkExecution(ctx, db)
}

const lockPerformanceGrantSQL = "SELECT " + performanceGrantCols + ` FROM performance_grants
	WHERE workspace_id=$1 AND destination_id=$2 FOR NO KEY UPDATE`

func (s *Store) lockPerformanceGrant(ctx context.Context, ws, destination string) (*api.PerformanceGrant, error) {
	return queryOne[api.PerformanceGrant](ctx, s.DB(ctx), lockPerformanceGrantSQL, ws, destination)
}

func (s *Store) currentPerformanceGrant(ctx context.Context, w PerformanceWork) (*api.PerformanceGrant, error) {
	p := w.Profile
	var g *api.PerformanceGrant
	// Pipeline the two reads in lock order. Separate statements keep the
	// destination read fresh after any wait for the grant.
	batch := &pgx.Batch{}
	batch.Queue(lockPerformanceGrantSQL, w.WorkspaceID, p.DestinationID).Query(func(rows pgx.Rows) error {
		var err error
		g, err = pgx.CollectExactlyOneRow(rows, pgx.RowToAddrOfStructByNameLax[api.PerformanceGrant])
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err == nil && (!g.Enabled || g.Revision != p.GrantRevision || g.DestinationRevision != p.DestinationRevision ||
			g.Method != p.Method || p.DestinationTimeoutMs <= 0) {
			return ErrDestinationBinding
		}
		return err
	})
	batch.Queue(`SELECT dispatch_version=$3 AND timeout_ms=$4 AND NOT paused AND archived_at IS NULL
		AND destination_proven(verified_at,verification_method,proof_revision,dispatch_version,operator_proof_expires_at)
		FROM destinations WHERE workspace_id=$1 AND id=$2 FOR SHARE`,
		w.WorkspaceID, p.DestinationID, p.DestinationRevision, p.DestinationTimeoutMs).QueryRow(func(row pgx.Row) error {
		var current bool
		err := row.Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !current) {
			return ErrDestinationBinding
		}
		return err
	})
	if err := s.DB(ctx).SendBatch(ctx, batch).Close(); err != nil {
		return nil, err
	}
	return g, nil
}

func (s *Store) ReservePerformanceSample(ctx context.Context, w PerformanceWork, attempt int, operation string) error {
	if err := s.performanceRunCurrent(ctx, w); err != nil {
		return err
	}
	g, err := s.currentPerformanceGrant(ctx, w)
	if err != nil {
		return err
	}
	db := s.DB(ctx)
	// The locked grant coordinates consecutive runs and replicas. Count
	// timed-out sends until their leases expire. The permit update rolls
	// back on either capacity or pacing refusal.
	var atCapacity bool
	var waitMicros int64
	err = db.QueryRow(ctx, `WITH reserved AS (
		UPDATE performance_samples SET permits=permits+1,last_effect_id=$5
		WHERE workspace_id=$1 AND run_id=$2 AND ordinal=$3 AND permits=$4-1 AND outcome='claimed'
			AND claim_until>clock_timestamp()+interval '5 seconds'
			AND dispatch_by+CASE WHEN $4=2 THEN $6::interval ELSE interval '0' END>clock_timestamp()
		RETURNING concurrency
	)
	SELECT (SELECT count(*) FROM deliveries d JOIN delivery_attempts a
		ON (a.workspace_id,a.delivery_id)=(d.workspace_id,d.id)
		WHERE d.workspace_id=$1 AND d.destination_id=$7 AND d.synchronous_action='performance.run'
			AND a.status IN ('running','lost') AND a.lease_expires_at>clock_timestamp())
		>= least(reserved.concurrency,g.max_concurrency),
		greatest(0,ceil(extract(epoch FROM (g.next_reservation_at-clock_timestamp()-`+performanceRateInterval+`))*1000000))::bigint
	FROM reserved, performance_grants g WHERE g.workspace_id=$1 AND g.destination_id=$7`,
		w.WorkspaceID, w.RunID, w.Ordinal, attempt, operation, PerformanceDispatchWindow.String(), g.DestinationID).
		Scan(&atCapacity, &waitMicros)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrPerformanceStopped
	}
	if err != nil {
		return err
	}
	if atCapacity {
		return ErrDestinationCapacity
	}
	if waitMicros > 0 {
		return &PerformancePaced{Wait: time.Duration(waitMicros) * time.Microsecond}
	}
	return nil
}

// The grant clock represents the next regular slot. One extra slot can
// absorb scheduler jitter without carrying an unbounded backlog.
const performanceRateInterval = `((1000000+g.max_rate-1)/g.max_rate)*interval '1 microsecond'`

func (s *Store) ChargePerformanceReservation(ctx context.Context, w PerformanceWork) error {
	return s.chargePerformanceRate(ctx, w, "")
}

// Count only leases whose gate committed. Queued reservations already
// consume shared admission slots, but cannot block each other at this gate.
// The current mark is tentative and excluded until it commits.
const performanceStageAtCapacitySQL = `(
	SELECT count(*) FROM deliveries d
	JOIN delivery_attempts a ON (a.workspace_id,a.delivery_id)=(d.workspace_id,d.id)
	JOIN performance_samples active ON (active.workspace_id,active.last_effect_id)=(d.workspace_id,d.id)
	WHERE d.workspace_id=g.workspace_id AND d.destination_id=g.destination_id
	  AND d.synchronous_action='performance.run' AND d.id<>p.last_effect_id
	  AND active.permits=active.dispatches
	  AND a.status IN ('running','lost') AND a.lease_expires_at>instant.at
) >= least(g.max_concurrency, coalesce((
	SELECT concurrency FROM (
		SELECT (stage->>'concurrency')::int AS concurrency,
			sum((stage->>'seconds')::int) OVER (ORDER BY ordinal) AS ends_after
		FROM jsonb_array_elements(r.profile->'stages') WITH ORDINALITY AS stages(stage,ordinal)
	) stage_windows
	WHERE instant.at < r.starts_at + ends_after * interval '1 second'
	ORDER BY ends_after LIMIT 1
), (r.profile->'stages'->-1->>'concurrency')::int))`

// The locked binding permits a burst of two and replenishes one slot every
// 1/max_rate seconds. Checking the same bound at dispatch also limits attempts
// delayed after reservation.
func (s *Store) chargePerformanceRate(ctx context.Context, w PerformanceWork, operation string) error {
	column, atCapacity := "next_reservation_at", "false"
	prepare, afterMark, waitUntilDue := "", "", "NULL"
	args := []any{w.WorkspaceID, w.Profile.DestinationID, w.RunID, w.Ordinal, PerformanceDispatchWindow.String()}
	if operation != "" {
		column, atCapacity = "next_dispatch_at", performanceStageAtCapacitySQL
		args = append(args, operation)
		prepare = `eligible AS MATERIALIZED (
			SELECT ordinal,due_at,clock_timestamp() AS at FROM performance_samples
			WHERE (workspace_id,run_id,ordinal)=($1,$3,$4) AND last_effect_id=$6 AND permits=dispatches+1 AND outcome='claimed'
			  AND claim_until>clock_timestamp()+interval '5 seconds'
			  AND dispatch_by+CASE WHEN permits=2 THEN $5::interval ELSE interval '0' END>clock_timestamp()
		), marked AS (
			UPDATE performance_samples p SET dispatches=dispatches+1 FROM eligible e
			WHERE (p.workspace_id,p.run_id,p.ordinal)=($1,$3,e.ordinal) AND p.outcome='claimed'
			  AND p.permits=p.dispatches+1 AND e.due_at<=e.at RETURNING 1
		), `
		// Sample the pacing clock only after the mark has taken any row
		// locks and run its triggers. A late or uncharged mark rolls back.
		afterMark = " FROM marked"
		waitUntilDue = "(SELECT ceil(extract(epoch FROM (due_at-at))*1000000)::bigint FROM eligible WHERE due_at>at)"
	}
	q := `WITH ` + prepare + `instant AS MATERIALIZED (SELECT clock_timestamp() AS at` + afterMark + `),
		due AS MATERIALIZED (
			SELECT instant.at, g.` + column + ` AS next, ` + performanceRateInterval + ` AS period,
				` + atCapacity + ` AS at_capacity
			FROM instant, performance_grants g, performance_samples p
			JOIN performance_runs r ON (r.workspace_id,r.id)=(p.workspace_id,p.run_id)
			WHERE g.workspace_id=$1 AND g.destination_id=$2
			  AND (p.workspace_id,p.run_id,p.ordinal)=($1,$3,$4)
			  AND p.dispatch_by+CASE WHEN p.permits=2 THEN $5::interval ELSE interval '0' END>instant.at
		),
		charged AS (
			UPDATE performance_grants g SET ` + column + `=greatest(due.next,due.at)+due.period
			FROM due WHERE g.workspace_id=$1 AND g.destination_id=$2
			AND NOT due.at_capacity AND (due.next IS NULL OR due.next<=due.at+due.period) RETURNING 1
		)
		SELECT EXISTS(SELECT FROM charged),coalesce(` + waitUntilDue + `,
			(SELECT greatest(CASE WHEN at_capacity THEN 10000 ELSE 0 END,
				ceil(extract(epoch FROM (next-at-period))*1000000))::bigint FROM due))`
	var charged bool
	var wait *int64
	err := s.DB(ctx).QueryRow(ctx, q, args...).Scan(&charged, &wait)
	if err != nil || charged {
		return err
	}
	if wait != nil && *wait > 0 {
		return &PerformancePaced{Wait: time.Duration(*wait) * time.Microsecond}
	}
	return ErrPerformanceStopped
}

func (s *Store) MarkPerformanceDispatch(ctx context.Context, w PerformanceWork, operation string) error {
	if operation == "" {
		return ErrPerformanceStopped
	}
	return s.Atomic(ctx, func(ctx context.Context) error {
		if err := s.performanceRunCurrent(ctx, w); err != nil {
			return err
		}
		if err := liveExecutionActor(ctx, s.DB(ctx), w.WorkspaceID, w.Actor(), "performance:read", "performance:load", "destinations:read"); err != nil {
			return err
		}
		if _, err := s.currentPerformanceGrant(ctx, w); err != nil {
			return err
		}
		return s.chargePerformanceRate(ctx, w, operation)
	})
}

func (s *Store) RecordPerformanceInvocation(ctx context.Context, w PerformanceWork, operation string, at time.Time, wrote bool) error {
	return affected(s.DB(ctx).Exec(ctx, `UPDATE performance_samples SET physical_sends=physical_sends+CASE WHEN $6 THEN 1 ELSE 0 END,
		started_at=coalesce(started_at,$5),queue_us=coalesce(queue_us,greatest(0,(extract(epoch FROM ($5::timestamptz-due_at))*1000000)::bigint))
		WHERE workspace_id=$1 AND run_id=$2 AND ordinal=$3 AND last_effect_id=$4 AND outcome='claimed'`,
		w.WorkspaceID, w.RunID, w.Ordinal, operation, at, wrote))
}

// Return false when the hot scheduler can go idle until the next poll.
func (s *Store) PerformanceDueSoon(ctx context.Context) bool {
	var due bool
	err := s.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM performance_samples p JOIN performance_runs r ON (r.workspace_id,r.id)=(p.workspace_id,p.run_id)
		WHERE p.outcome='queued' AND p.due_at<=clock_timestamp()+interval '220 milliseconds'+$1::interval AND p.dispatch_by>clock_timestamp()
		AND NOT r.cancelled AND r.completed_at IS NULL)`, performancePrepareLead.String()).Scan(&due)
	return err == nil && due
}

func (s *Store) PerformanceCancelled(ctx context.Context, w PerformanceWork) (bool, error) {
	var canceled bool
	err := s.DB(ctx).QueryRow(ctx, `SELECT r.cancelled OR NOT EXISTS(SELECT FROM performance_grants g
		WHERE (g.workspace_id,g.destination_id,g.revision)=(r.workspace_id,$3,$4) AND g.enabled)
		FROM performance_runs r WHERE r.workspace_id=$1 AND r.id=$2`, w.WorkspaceID, w.RunID, w.Profile.DestinationID, w.Profile.GrantRevision).Scan(&canceled)
	return canceled, err
}

func (s *Store) FinishPerformanceSample(ctx context.Context, w PerformanceWork, outcome string, at time.Time, elapsed *int64) error {
	_, err := s.DB(ctx).Exec(ctx, `UPDATE performance_samples p SET finished_at=$4,duration_us=$5,
		outcome=CASE WHEN $6='unknown' AND p.dispatches>0 THEN 'unknown'
			WHEN p.started_at IS NULL AND r.cancelled THEN 'cancelled'
			WHEN $6='unknown' AND p.dispatches=0 THEN 'refused'
			ELSE $6 END,claim_until=NULL
		FROM performance_runs r WHERE (p.workspace_id,p.run_id,p.ordinal)=($1,$2,$3)
			AND (r.workspace_id,r.id)=(p.workspace_id,p.run_id) AND p.outcome='claimed'`, w.WorkspaceID, w.RunID, w.Ordinal, at, elapsed, outcome)
	return err
}

func (s *Store) RecoverPerformance(ctx context.Context) error {
	_, err := s.Pool.Exec(ctx, `WITH expired AS (
		SELECT p.workspace_id,p.run_id,p.ordinal,r.cancelled FROM performance_samples p
		JOIN performance_runs r ON (r.workspace_id,r.id)=(p.workspace_id,p.run_id)
		WHERE (p.outcome='queued' AND (p.dispatch_by<=clock_timestamp() OR r.cancelled))
			OR (p.outcome='claimed' AND p.claim_until<=clock_timestamp())
		ORDER BY p.due_at LIMIT 500 FOR UPDATE OF p SKIP LOCKED
	)
	UPDATE performance_samples p SET outcome=CASE WHEN dispatches>0 THEN 'unknown'
		WHEN expired.cancelled THEN 'cancelled' ELSE 'refused' END,finished_at=clock_timestamp()
	FROM expired WHERE (p.workspace_id,p.run_id,p.ordinal)=(expired.workspace_id,expired.run_id,expired.ordinal)`)
	if err != nil {
		return err
	}
	_, err = s.Pool.Exec(ctx, `UPDATE performance_runs r SET completed_at=clock_timestamp() WHERE r.completed_at IS NULL
		AND (r.cancelled OR r.stage_end_at<=clock_timestamp())
		AND NOT EXISTS (SELECT FROM performance_samples p WHERE (p.workspace_id,p.run_id)=(r.workspace_id,r.id) AND p.outcome IN ('queued','claimed'))`)
	return err
}

func (s *Store) CancelPerformanceRun(ctx context.Context, ws, id string) error {
	return affected(s.DB(ctx).Exec(ctx, `UPDATE performance_runs SET cancelled=true WHERE workspace_id=$1 AND id=$2 AND completed_at IS NULL`, ws, id))
}

func (s *Store) PerformanceRun(ctx context.Context, ws, id string) (*api.PerformanceRun, error) {
	run, err := queryOne[api.PerformanceRun](ctx, s.DB(ctx), "SELECT "+performanceRunCols+" FROM performance_runs WHERE workspace_id=$1 AND id=$2", ws, id)
	if err != nil {
		return nil, err
	}
	run.Samples, err = queryAll[api.PerformanceSample](ctx, s.DB(ctx), `SELECT ordinal,stage,due_at,admitted_at,started_at,finished_at,duration_us,queue_us,permits,dispatches,physical_sends,outcome
		FROM performance_samples WHERE workspace_id=$1 AND run_id=$2 ORDER BY ordinal`, ws, id)
	if err != nil {
		return nil, err
	}
	SummarizePerformance(run)
	return run, nil
}

func (s *Store) PerformanceRunHistory(ctx context.Context, ws, id string, p PageParams) (api.Page[api.PerformanceRun], error) {
	if err := s.requirePerformanceProfile(ctx, ws, id); err != nil {
		return api.Page[api.PerformanceRun]{}, err
	}
	rows, err := queryAll[api.PerformanceRun](ctx, s.DB(ctx), "SELECT "+performanceRunCols+` FROM performance_runs
		WHERE workspace_id=$1 AND profile_id=$2 AND ($3::uuid IS NULL OR id<$3) ORDER BY id DESC LIMIT $4`, ws, id, nullable(p.Cursor), p.limit()+1)
	return page(rows, p.limit(), func(r api.PerformanceRun) string { return r.ID }), err
}

func summarizePopulation(pop []int64) api.PerformancePopulation {
	result := api.PerformancePopulation{Count: len(pop)}
	if len(pop) == 0 {
		return result
	}
	slices.Sort(pop)
	rank := func(p int) *float64 {
		index := (p*len(pop)+99)/100 - 1
		value := float64(pop[index]) / 1000
		return &value
	}
	result.P50Ms, result.P95Ms, result.P99Ms = rank(50), rank(95), rank(99)
	return result
}

func SummarizePerformance(r *api.PerformanceRun) {
	var all, success []int64
	interrupted := r.Cancelled
	r.Counts = api.PerformanceCounts{Offered: len(r.Samples)}
	end := r.StageEndAt
	for i := range r.Samples {
		sample := &r.Samples[i]
		// Retained reports from earlier versions can classify a pre-gate
		// process loss as unknown based solely on its permit.
		if sample.Outcome == "unknown" && sample.Dispatches == 0 && sample.StartedAt == nil {
			sample.Outcome = "refused"
		}
		r.Counts.Permits += sample.Permits
		r.Counts.Dispatches += sample.Dispatches
		r.Counts.PhysicalSends += sample.PhysicalSends
		if sample.AdmittedAt != nil {
			r.Counts.Admitted++
		}
		if sample.StartedAt != nil {
			r.Counts.Started++
		}
		switch sample.Outcome {
		case "queued", "claimed":
		case "unknown":
			r.Counts.Unknown++
			if sample.Dispatches > 0 && sample.StartedAt == nil {
				r.Counts.UnknownStarts++
			}
			r.Counts.UnknownPhysicalSends += sample.Dispatches - sample.PhysicalSends
		case "refused":
			r.Counts.Terminal++
			r.Counts.Refused++
		case "cancelled":
			interrupted = true
			r.Counts.Terminal++
			if sample.StartedAt == nil {
				r.Counts.PreStartCancelled++
			}
		default:
			r.Counts.Terminal++
		}
		if sample.DurationUs != nil && sample.StartedAt != nil {
			all = append(all, *sample.DurationUs)
			if sample.Outcome == "succeeded" {
				success = append(success, *sample.DurationUs)
			}
			if sample.FinishedAt != nil && sample.FinishedAt.After(end) {
				end = *sample.FinishedAt
			}
		}
	}
	r.All, r.Success = summarizePopulation(all), summarizePopulation(success)
	if elapsed := end.Sub(r.StartsAt).Seconds(); elapsed > 0 {
		r.Throughput = float64(r.All.Count) / elapsed
	}
	r.Verdict = "pending"
	if r.CompletedAt != nil {
		r.Verdict = "incomplete"
		if !interrupted && r.All.Count == r.Counts.Offered && r.All.P99Ms != nil {
			r.Verdict = "pass"
			if *r.All.P99Ms > float64(r.Profile.P99LimitMs) {
				r.Verdict = "fail"
			}
		}
	}
}

func ComparePerformance(a, b *api.PerformanceRun) api.PerformanceComparison {
	if a.Profile.ID != b.Profile.ID || a.Profile.Revision != b.Profile.Revision ||
		a.Profile.DestinationID != b.Profile.DestinationID || a.Profile.DestinationRevision != b.Profile.DestinationRevision ||
		a.Profile.DestinationTimeoutMs != b.Profile.DestinationTimeoutMs || a.Profile.GrantRevision != b.Profile.GrantRevision || a.Profile.EnvironmentID != b.Profile.EnvironmentID || a.TimingRule != b.TimingRule {
		return api.PerformanceComparison{Verdict: "different_workloads"}
	}
	if a.All.P99Ms == nil || b.All.P99Ms == nil || a.Verdict == "incomplete" || b.Verdict == "incomplete" || a.Verdict == "pending" || b.Verdict == "pending" || a.All.Count != b.All.Count {
		return api.PerformanceComparison{Verdict: "incomplete"}
	}
	change := *b.All.P99Ms - *a.All.P99Ms
	verdict := "matched"
	if a.Verdict == "pass" && b.Verdict == "fail" {
		verdict = "threshold_regression"
	}
	return api.PerformanceComparison{Verdict: verdict, P99ChangeMs: &change}
}
