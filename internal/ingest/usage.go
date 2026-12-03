package ingest

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/wrongendpoint/wrongendpoint/internal/store"
)

// UsageTracker enforces workspace storage quotas without a per-request counter update.
//
// Each process accumulates deltas in memory and flushes them to workspace_usage every few
// seconds. Quota checks use the last value read from the database plus the local delta.
// The quota is therefore soft: with several API processes a workspace can overshoot by the
// traffic of one refresh interval. The janitor reconciles the counters with the real totals.
type UsageTracker struct {
	store *store.Store
	log   *slog.Logger

	mu sync.Mutex
	ws map[string]*usage
}

type usage struct {
	baseCount, baseBytes   int64 // last values read from the database
	deltaCount, deltaBytes int64 // not yet flushed
	loaded                 time.Time
}

const (
	usageRefresh = 5 * time.Second
	usageFlush   = 2 * time.Second
)

// NewUsageTracker returns a tracker; call Run to start flushing.
func NewUsageTracker(st *store.Store, log *slog.Logger) *UsageTracker {
	return &UsageTracker{store: st, log: log, ws: map[string]*usage{}}
}

// Allow reports whether the workspace can store another event of the given size.
// Limits of 0 mean unlimited.
func (t *UsageTracker) Allow(ctx context.Context, workspaceID string, maxEvents, maxBytes int64, size int) bool {
	t.mu.Lock()
	u := t.ws[workspaceID]
	stale := u == nil || time.Since(u.loaded) > usageRefresh
	t.mu.Unlock()
	if stale {
		count, bytes, err := t.store.ReadUsage(ctx, workspaceID)
		if err != nil {
			t.log.Warn("read workspace usage", "error", err, "workspace_id", workspaceID)
			return true // fail open: a counter problem must not drop webhooks
		}
		t.mu.Lock()
		if u = t.ws[workspaceID]; u == nil {
			u = &usage{}
			t.ws[workspaceID] = u
		}
		u.baseCount, u.baseBytes, u.loaded = count, bytes, time.Now()
		t.mu.Unlock()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	u = t.ws[workspaceID]
	if maxEvents > 0 && u.baseCount+u.deltaCount+1 > maxEvents {
		return false
	}
	if maxBytes > 0 && u.baseBytes+u.deltaBytes+int64(size) > maxBytes {
		return false
	}
	return true
}

// Add records stored (positive) or deleted (negative) events.
func (t *UsageTracker) Add(workspaceID string, count, bytes int64) {
	t.mu.Lock()
	u := t.ws[workspaceID]
	if u == nil {
		u = &usage{}
		t.ws[workspaceID] = u
	}
	u.deltaCount += count
	u.deltaBytes += bytes
	t.mu.Unlock()
}

// Resync flushes pending deltas, recomputes the counters of a workspace from the events
// table and drops the cached value. Call it after bulk deletions (cascades) whose size is
// not known to the caller.
func (t *UsageTracker) Resync(ctx context.Context, workspaceID string) {
	t.Flush(ctx)
	if err := t.store.ReconcileUsage(ctx, workspaceID); err != nil {
		t.log.Warn("reconcile workspace usage", "error", err, "workspace_id", workspaceID)
	}
	t.mu.Lock()
	delete(t.ws, workspaceID)
	t.mu.Unlock()
}

// Flush writes pending deltas.
func (t *UsageTracker) Flush(ctx context.Context) {
	type delta struct {
		ws           string
		count, bytes int64
	}
	var pending []delta
	t.mu.Lock()
	for ws, u := range t.ws {
		if u.deltaCount != 0 || u.deltaBytes != 0 {
			pending = append(pending, delta{ws, u.deltaCount, u.deltaBytes})
			u.baseCount += u.deltaCount
			u.baseBytes += u.deltaBytes
			u.deltaCount, u.deltaBytes = 0, 0
		} else if time.Since(u.loaded) > 10*time.Minute {
			delete(t.ws, ws)
		}
	}
	t.mu.Unlock()
	for _, d := range pending {
		if err := t.store.AddUsage(ctx, d.ws, d.count, d.bytes); err != nil {
			t.log.Warn("flush workspace usage", "error", err, "workspace_id", d.ws)
		}
	}
}

// Run flushes periodically until ctx is done, then flushes once more.
func (t *UsageTracker) Run(ctx context.Context) {
	tick := time.NewTicker(usageFlush)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			t.Flush(fctx)
			cancel()
			return
		case <-tick.C:
			t.Flush(ctx)
		}
	}
}
