// Package recovery observes the allocated fixture without changing its statistics.
package recovery

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

type querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// Counters are cumulative and scoped to the connected database, except the
// explicitly named cluster WAL position. A changed reset time invalidates deltas.
type DatabaseSample struct {
	PostmasterStart time.Time           `json:"postmaster_start"`
	DeviceIO        map[string]deviceIO `json:"container_device_io,omitempty"`
	At              time.Time           `json:"at"`
	ResetAt         *time.Time          `json:"stats_reset_at"`
	Bytes           int64               `json:"database_bytes"`
	ClusterWAL      string              `json:"cluster_wal_lsn"`
	Reads           int64               `json:"blocks_read"`
	Hits            int64               `json:"blocks_hit"`
	TempBytes       int64               `json:"temp_bytes"`
	LockWaiters     int                 `json:"lock_waiters"`
	IOTimed         bool                `json:"io_timing_enabled"`
	ReadMS          *float64            `json:"block_read_ms"`
	WriteMS         *float64            `json:"block_write_ms"`
	StatementCosts  map[string]Cost     `json:"statement_costs,omitempty"`
	Missing         []string            `json:"missing,omitempty"`
}

type Cost struct {
	Calls       int64   `json:"calls"`
	ExecutionMS float64 `json:"execution_ms"`
	Hits        int64   `json:"shared_blocks_hit"`
	Reads       int64   `json:"shared_blocks_read"`
	WALBytes    int64   `json:"wal_bytes"`
}

// Observe retrieves aggregate costs for the principal mutating statement of
// each operation. Query text and bind parameters never enter the report.
func Observe(ctx context.Context, db querier) (DatabaseSample, error) {
	var s DatabaseSample
	s.Missing = []string{"worker_pool_waits", "pre_arrival_transmissions"}
	var readMS, writeMS float64
	err := db.QueryRow(ctx, `SELECT pg_postmaster_start_time(),clock_timestamp(),stats_reset,pg_database_size(datid),pg_current_wal_insert_lsn()::text,
		blks_read,blks_hit,temp_bytes,(SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'),
		current_setting('track_io_timing')::boolean,blk_read_time,blk_write_time FROM pg_stat_database WHERE datname=current_database()`).
		Scan(&s.PostmasterStart, &s.At, &s.ResetAt, &s.Bytes, &s.ClusterWAL, &s.Reads, &s.Hits, &s.TempBytes, &s.LockWaiters, &s.IOTimed, &readMS, &writeMS)
	if err != nil {
		return s, err
	}
	if s.DeviceIO = readDeviceIO(ctx); len(s.DeviceIO) == 0 {
		s.Missing = append(s.Missing, "device_disk_io")
	}
	if s.IOTimed {
		s.ReadMS, s.WriteMS = &readMS, &writeMS
	} else {
		s.Missing = append(s.Missing, "block_io_time")
	}
	var ns string
	if err := db.QueryRow(ctx, `SELECT n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid=e.extnamespace WHERE e.extname='pg_stat_statements'`).Scan(&ns); err != nil {
		s.Missing = append(s.Missing, "claim_complete_reap_statement_costs")
		return s, nil
	}
	rows, err := db.Query(ctx, `WITH costs AS (SELECT CASE
		WHEN query ILIKE 'SELECT d.id::text FROM destinations d%NOT d.paused%NOT EXISTS%' THEN 'discover'
		WHEN query ILIKE 'UPDATE destination_state SET consecutive_failures = %last_success_at%' THEN 'state_success'
		WHEN query ILIKE 'UPDATE destination_state SET consecutive_failures = %last_failure_at%' THEN 'state_failure'
		WHEN query ILIKE 'UPDATE deliveries d SET status = %attempt_count = d.attempt_count + %' THEN 'claim'
		WHEN query ILIKE 'UPDATE delivery_attempts SET status = %finished_at = now()%duration_ms = %' THEN 'complete'
		WHEN query ILIKE 'WITH expired AS (%UPDATE deliveries dl SET%SELECT id, workspace_id, status FROM upd%' THEN 'reap'
		END AS operation,calls,total_exec_time,shared_blks_hit,shared_blks_read,wal_bytes
		FROM `+pgx.Identifier{ns, "pg_stat_statements"}.Sanitize()+` WHERE dbid=(SELECT oid FROM pg_database WHERE datname=current_database()))
		SELECT operation,sum(calls)::bigint,sum(total_exec_time),sum(shared_blks_hit)::bigint,sum(shared_blks_read)::bigint,sum(wal_bytes)::bigint
		FROM costs WHERE operation IS NOT NULL GROUP BY operation`)
	if err != nil {
		s.Missing = append(s.Missing, "claim_complete_reap_statement_costs")
		return s, nil
	}
	defer rows.Close()
	s.StatementCosts = map[string]Cost{}
	for rows.Next() {
		var name string
		var c Cost
		if err := rows.Scan(&name, &c.Calls, &c.ExecutionMS, &c.Hits, &c.Reads, &c.WALBytes); err != nil {
			return s, err
		}
		s.StatementCosts[name] = c
	}
	for _, op := range []string{"claim", "complete", "reap"} {
		if _, ok := s.StatementCosts[op]; !ok {
			s.Missing = append(s.Missing, op+"_statement_cost")
		}
	}
	return s, rows.Err()
}
