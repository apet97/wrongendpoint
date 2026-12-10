package store

import (
	"context"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func (s *Store) Overview(ctx context.Context, ws string, window, bucket time.Duration) (*api.Overview, error) {
	now := time.Now().UTC()
	since := now.Add(-window).Truncate(bucket)
	sinceID := ids.FromTime(since)
	out := &api.Overview{WindowSeconds: int(window.Seconds()), BucketSeconds: int(bucket.Seconds()),
		Buckets: []api.TimeBucket{}, Endpoints: []api.ActivityRow{}, Destinations: []api.ActivityRow{}}

	index := map[int64]int{}
	for t := since; !t.After(now); t = t.Add(bucket) {
		index[t.Unix()] = len(out.Buckets)
		out.Buckets = append(out.Buckets, api.TimeBucket{Start: t})
	}
	bucketSecs := int64(bucket.Seconds())
	slot := func(t time.Time) *api.TimeBucket {
		key := t.Unix() - (t.Unix()-since.Unix())%bucketSecs
		if i, ok := index[key]; ok {
			return &out.Buckets[i]
		}
		return nil
	}

	rows, err := s.Pool.Query(ctx, `SELECT date_bin($3::interval, received_at, $4::timestamptz) AS start, count(*),
			count(*) FILTER (WHERE verification_status IN ('invalid', 'missing', 'expired'))
		FROM events WHERE workspace_id = $1 AND id >= $2 GROUP BY 1`, ws, sinceID, bucket.String(), since)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var start time.Time
		var n, invalid int64
		if err := rows.Scan(&start, &n, &invalid); err != nil {
			rows.Close()
			return nil, err
		}
		out.Events += n
		out.InvalidSignatures += invalid
		if b := slot(start); b != nil {
			b.Events = n
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = s.Pool.Query(ctx, `SELECT date_bin($3::interval, started_at, $4::timestamptz) AS start,
			count(*) FILTER (WHERE status = 'succeeded'), count(*) FILTER (WHERE status = 'failed'),
			count(*) FILTER (WHERE attempt > 1), count(*) FILTER (WHERE status = 'lost')
		FROM delivery_attempts a WHERE workspace_id = $1 AND started_at >= $2
		AND EXISTS (SELECT FROM deliveries d WHERE d.id=a.delivery_id AND d.connector_id IS NULL) GROUP BY 1`, ws, since, bucket.String(), since)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var start time.Time
		var ok, failed, retries, lost int64
		if err := rows.Scan(&start, &ok, &failed, &retries, &lost); err != nil {
			rows.Close()
			return nil, err
		}
		out.Succeeded += ok
		out.Failed += failed
		out.Retries += retries
		out.Lost += lost
		out.Attempts += ok + failed + lost
		if b := slot(start); b != nil {
			b.Succeeded, b.Failed, b.Retries = ok, failed+lost, retries
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if err := s.Pool.QueryRow(ctx, `SELECT count(*), coalesce(percentile_cont(0.5) WITHIN GROUP (ORDER BY duration_ms), 0),
			coalesce(percentile_cont(0.9) WITHIN GROUP (ORDER BY duration_ms), 0),
			coalesce(percentile_cont(0.99) WITHIN GROUP (ORDER BY duration_ms), 0), coalesce(max(duration_ms), 0)
		FROM delivery_attempts a WHERE workspace_id = $1 AND started_at >= $2 AND duration_ms IS NOT NULL AND status <> 'lost'
		AND EXISTS (SELECT FROM deliveries d WHERE d.id=a.delivery_id AND d.connector_id IS NULL)`, ws, since).
		Scan(&out.Latency.Count, &out.Latency.P50, &out.Latency.P90, &out.Latency.P99, &out.Latency.Max); err != nil {
		return nil, err
	}

	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM deliveries WHERE workspace_id = $1 AND connector_id IS NULL AND status = 'dead' AND completed_at >= $2`, ws, since).
		Scan(&out.DeadLettered); err != nil {
		return nil, err
	}

	q, err := s.WorkspaceQueue(ctx, ws)
	if err != nil {
		return nil, err
	}
	out.Queue = *q

	if out.Endpoints, err = queryAll[api.ActivityRow](ctx, s.Pool, `SELECT e.id::text AS id, e.name, t.total, t.succeeded, t.failed
		FROM (SELECT endpoint_id, count(*) AS total, count(*) FILTER (WHERE accepted) AS succeeded, count(*) FILTER (WHERE NOT accepted) AS failed
			FROM events WHERE workspace_id = $1 AND id >= $2 AND endpoint_id IS NOT NULL GROUP BY endpoint_id ORDER BY count(*) DESC LIMIT 10) t
		JOIN endpoints e ON e.id = t.endpoint_id ORDER BY t.total DESC`, ws, sinceID); err != nil {
		return nil, err
	}
	if out.Destinations, err = queryAll[api.ActivityRow](ctx, s.Pool, `SELECT d.id::text AS id, d.name, t.total, t.succeeded, t.failed
		FROM (SELECT dl.destination_id, count(*) AS total, count(*) FILTER (WHERE a.status = 'succeeded') AS succeeded,
				count(*) FILTER (WHERE a.status IN ('failed', 'lost')) AS failed
			FROM delivery_attempts a JOIN deliveries dl ON dl.id = a.delivery_id
			WHERE a.workspace_id = $1 AND a.started_at >= $2 AND dl.destination_id IS NOT NULL GROUP BY dl.destination_id ORDER BY count(*) DESC LIMIT 10) t
		JOIN destinations d ON d.id = t.destination_id ORDER BY t.total DESC`, ws, since); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) WorkspaceQueue(ctx context.Context, ws string) (*api.QueueStats, error) {
	q := &api.QueueStats{}
	var oldest *float64
	err := s.Pool.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE status = 'pending'),
		count(*) FILTER (WHERE status = 'pending' AND next_attempt_at <= now()),
		count(*) FILTER (WHERE status = 'running'),
		(SELECT count(*) FROM deliveries WHERE workspace_id = $1 AND connector_id IS NULL AND status = 'dead'),
		extract(epoch FROM now() - min(next_attempt_at) FILTER (WHERE status = 'pending' AND next_attempt_at <= now()))::float8
		FROM deliveries WHERE workspace_id = $1 AND connector_id IS NULL AND status IN ('pending', 'running')`, ws).Scan(&q.Pending, &q.Due, &q.Running, &q.Dead, &oldest)
	q.OldestDueSeconds = oldest
	return q, err
}

// DeliveryMetrics snapshots counters and gauges against one PostgreSQL snapshot.
type DeliveryMetrics struct {
	Epoch                                                                                         string
	Succeeded, Failed, Lost, Reaped, Retries, Completed, Dead, Cancelled, LatencyCount, LatencyMS int64
	Buckets                                                                                       []int64
	QueueDepth
	Held int64
}

func (s *Store) DeliveryMetrics(ctx context.Context) (DeliveryMetrics, error) {
	var m DeliveryMetrics
	err := s.Pool.QueryRow(ctx, `WITH epoch AS (
		SELECT coalesce(generation,bootstrap_generation) AS id FROM execution_cutover
	), held AS MATERIALIZED (
		SELECT id FROM deliveries WHERE status='held'
		UNION SELECT delivery_id FROM delivery_upgrade_holds WHERE settled_at IS NULL
	), deltas AS MATERIALIZED (
		SELECT d.* FROM delivery_metric_deltas d JOIN epoch e ON d.epoch=e.id
	), totals AS (
		SELECT coalesce(sum(succeeded),0)::bigint AS succeeded, coalesce(sum(failed),0)::bigint AS failed,
			coalesce(sum(lost),0)::bigint AS lost, coalesce(sum(reaped),0)::bigint AS reaped, coalesce(sum(retries),0)::bigint AS retries,
			coalesce(sum(completed),0)::bigint AS completed, coalesce(sum(dead),0)::bigint AS dead,
			coalesce(sum(cancelled),0)::bigint AS cancelled, coalesce(sum(latency_count),0)::bigint AS latency_count,
			coalesce(sum(latency_ms),0)::bigint AS latency_ms FROM deltas
	)
	SELECT epoch.id::text,t.*, ARRAY(SELECT coalesce(sum(d.latency_buckets[i]),0)::bigint
			FROM generate_series(1,15) i LEFT JOIN deltas d ON true GROUP BY i ORDER BY i),
		(SELECT count(*) FROM deliveries d WHERE status='pending' AND NOT EXISTS(SELECT FROM held h WHERE h.id=d.id)),
		(SELECT count(*) FROM deliveries d WHERE status='pending' AND next_attempt_at<=now() AND NOT EXISTS(SELECT FROM held h WHERE h.id=d.id)),
		(SELECT count(*) FROM deliveries d WHERE status='running' AND NOT EXISTS(SELECT FROM held h WHERE h.id=d.id)),
		(SELECT count(*) FROM deliveries WHERE status='dead'),
		coalesce((SELECT extract(epoch FROM now()-min(next_attempt_at)) FROM deliveries
			WHERE status='pending' AND next_attempt_at<=now() AND NOT EXISTS(SELECT FROM held h WHERE h.id=deliveries.id)),0)::float8,
		(SELECT count(*) FROM held)
	FROM epoch CROSS JOIN totals t`).Scan(&m.Epoch, &m.Succeeded, &m.Failed, &m.Lost, &m.Reaped, &m.Retries,
		&m.Completed, &m.Dead, &m.Cancelled, &m.LatencyCount, &m.LatencyMS, &m.Buckets,
		&m.Pending, &m.Due, &m.Running, &m.QueueDepth.Dead, &m.OldestDueSeconds, &m.Held)
	return m, err
}
