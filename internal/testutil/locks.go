package testutil

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BlockedQueries counts the lock holder's wait queue, including a writer
// queued behind another writer waiting on the same row.
func BlockedQueries(ctx context.Context, pool *pgxpool.Pool, holder pgx.Tx, pattern string) (int, error) {
	var n int
	err := pool.QueryRow(ctx, `WITH RECURSIVE waits AS MATERIALIZED (
        SELECT pid, query, pg_blocking_pids(pid) AS blockers FROM pg_stat_activity
        WHERE datname=current_database() AND wait_event_type='Lock'
    ), queue(pid) AS (
        SELECT $1::int UNION SELECT w.pid FROM waits w JOIN queue q ON q.pid=ANY(w.blockers)
    )
    SELECT count(*) FROM waits JOIN queue USING (pid) WHERE query ILIKE $2`, holder.Conn().PgConn().PID(), pattern).Scan(&n)
	return n, err
}
