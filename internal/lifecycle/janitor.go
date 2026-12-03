// Package lifecycle runs data retention and housekeeping.
package lifecycle

import (
	"context"
	"log/slog"
	"time"

	"github.com/wrongendpoint/wrongendpoint/internal/metrics"
	"github.com/wrongendpoint/wrongendpoint/internal/store"
)

// Janitor periodically deletes expired data and samples queue metrics.
type Janitor struct {
	Store            *store.Store
	Log              *slog.Logger
	Interval         time.Duration
	AuditRetention   time.Duration
	TestRunRetention time.Duration
	// OnDeleted is called with the usage delta after events were removed.
	OnDeleted func(workspaceID string, events, bytes int64)
}

const deleteBatch = 1000

// Run executes cleanup passes until ctx is cancelled.
func (j *Janitor) Run(ctx context.Context) {
	if j.Interval <= 0 {
		j.Interval = time.Minute
	}
	if j.AuditRetention <= 0 {
		j.AuditRetention = 365 * 24 * time.Hour
	}
	if j.TestRunRetention <= 0 {
		j.TestRunRetention = 90 * 24 * time.Hour
	}
	log := j.Log.With("component", "janitor")
	sample := time.NewTicker(15 * time.Second)
	defer sample.Stop()
	tick := time.NewTicker(j.Interval)
	defer tick.Stop()
	j.sampleQueue(ctx)
	j.pass(ctx, log)
	for {
		select {
		case <-ctx.Done():
			return
		case <-sample.C:
			j.sampleQueue(ctx)
		case <-tick.C:
			j.pass(ctx, log)
		}
	}
}

func (j *Janitor) sampleQueue(ctx context.Context) {
	qctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	q, err := j.Store.QueueDepth(qctx)
	if err != nil {
		return
	}
	metrics.QueueDepth.WithLabelValues("pending").Set(float64(q.Pending))
	metrics.QueueDepth.WithLabelValues("due").Set(float64(q.Due))
	metrics.QueueDepth.WithLabelValues("running").Set(float64(q.Running))
	metrics.QueueDepth.WithLabelValues("dead").Set(float64(q.Dead))
	metrics.QueueOldestDue.Set(q.OldestDueSeconds)
}

func (j *Janitor) pass(ctx context.Context, log *slog.Logger) {
	ran, err := j.Store.WithJanitorLock(ctx, func(ctx context.Context) error { return j.Once(ctx) })
	if err != nil && ctx.Err() == nil {
		log.Error("cleanup pass failed", "error", err)
	}
	if !ran && err == nil {
		log.Debug("cleanup pass skipped: another process holds the lock")
	}
}

// Once runs a single cleanup pass. It is exported for tests and for `wrongendpoint-server cleanup`.
func (j *Janitor) Once(ctx context.Context) error {
	log := j.Log.With("component", "janitor")
	targets, err := j.Store.RetentionTargets(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	var totalEvents int64
	for _, t := range targets {
		cutoff := now.Add(-time.Duration(t.RetentionDays) * 24 * time.Hour)
		for ctx.Err() == nil {
			n, bytes, err := j.Store.DeleteExpiredEvents(ctx, t, cutoff, deleteBatch)
			if err != nil {
				return err
			}
			if n > 0 {
				totalEvents += int64(n)
				metrics.JanitorDeleted.WithLabelValues("events").Add(float64(n))
				if err := j.Store.AddUsage(ctx, t.WorkspaceID, -int64(n), -bytes); err != nil {
					return err
				}
				if j.OnDeleted != nil {
					j.OnDeleted(t.WorkspaceID, int64(n), bytes)
				}
			}
			if n < deleteBatch {
				break
			}
		}
	}
	c, err := j.Store.Housekeeping(ctx, j.AuditRetention, j.TestRunRetention)
	if err != nil {
		return err
	}
	metrics.JanitorDeleted.WithLabelValues("sessions").Add(float64(c.Sessions))
	metrics.JanitorDeleted.WithLabelValues("demo_workspaces").Add(float64(c.DemoWorkspaces))
	stale, err := j.Store.StaleUsageWorkspaces(ctx, time.Hour, 20)
	if err != nil {
		return err
	}
	for _, ws := range stale {
		if err := j.Store.ReconcileUsage(ctx, ws); err != nil {
			return err
		}
	}
	if totalEvents > 0 || c.DemoWorkspaces > 0 || c.Sessions > 0 {
		log.Info("cleanup pass finished", "events_deleted", totalEvents, "sessions_deleted", c.Sessions,
			"demo_workspaces_deleted", c.DemoWorkspaces, "usage_reconciled", len(stale))
	}
	return nil
}
