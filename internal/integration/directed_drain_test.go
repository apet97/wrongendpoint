//go:build unix

package integration

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/bench/recovery"
	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/testutil"
	pgfixture "github.com/apet97/wrongendpoint/internal/testutil/fixture"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Honor reserved ports when supplied. Ordinary integration runs get a
// kernel-assigned loopback listener held across child startup.
func directedListener(t *testing.T, key string) *net.TCPListener {
	t.Helper()
	addr := "127.0.0.1:0"
	if port, ok := os.LookupEnv(key); ok {
		var err error
		addr, err = pgfixture.Port(port)
		if err != nil {
			t.Fatal(err)
		}
	}
	ln, err := net.Listen("tcp4", addr)
	if err != nil {
		t.Fatal("cannot bind directed fixture port")
	}
	t.Cleanup(func() { ln.Close() })
	return ln.(*net.TCPListener)
}

const directedDrainDeadline = 4 * time.Minute
const directedShutdownGrace = 3 * time.Second

type directedCounts struct{ Due, Delayed, Running, Succeeded, Dead, Cancelled int }

type directedSample struct {
	at     time.Time
	counts directedCounts
}

func pollDirectedDrain(ctx context.Context, delay time.Duration, read func(context.Context) (directedCounts, error),
	check func(context.Context, directedSample) (bool, error)) (*directedSample, error) {
	var last *directedSample
	for ctx.Err() == nil {
		counts, err := read(ctx)
		at := time.Now()
		if err != nil {
			return last, err
		}
		deadline, bounded := ctx.Deadline()
		if bounded && !at.Before(deadline) {
			return last, context.DeadlineExceeded
		}
		last = &directedSample{at: at, counts: counts}
		done, err := check(ctx, *last)
		if done || err != nil {
			return last, err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	return last, ctx.Err()
}

// Start grace for the group at once so one unresponsive child cannot
// postpone signal delivery or add another grace period for each worker.
func stopDirectedProcesses(children []*exec.Cmd, reaped <-chan struct{}, grace time.Duration) (forced bool, err error) {
	for _, cmd := range children {
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-reaped:
		return false, nil
	case <-timer.C:
	}
	for _, cmd := range children {
		_ = cmd.Process.Kill()
	}
	reapTimer := time.NewTimer(2 * time.Second)
	defer reapTimer.Stop()
	select {
	case <-reaped:
		return true, nil
	case <-reapTimer.C:
		return true, errors.New("selected processes did not reap after kill")
	}
}

func TestDirectedDrain(t *testing.T) { runDirectedDrain(t, false) }

func runDirectedDrain(t *testing.T, observePools bool) {
	t.Helper()
	if os.Getenv("WE_TEST_DATABASE_URL") == "" {
		t.Fatal("directed drain requires the allocated database")
	}
	backlog := 4202
	if raw, ok := os.LookupEnv("WE_DIRECTED_BACKLOG"); ok {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 96 || n > 400000 {
			t.Fatal("WE_DIRECTED_BACKLOG must be between 97 and 400000")
		}
		backlog = n
	}
	seed := uint64(1796514538448922000)
	if raw, ok := os.LookupEnv("WE_SOAK_SEED"); ok {
		var err error
		seed, err = strconv.ParseUint(raw, 10, 64)
		if err != nil || seed == 0 {
			t.Fatal("WE_SOAK_SEED requires a positive integer")
		}
	}
	bin := os.Getenv("WE_CONTROL_SERVER")
	if bin == "" {
		bin = filepath.Join(t.TempDir(), "wrongendpoint-server")
		build := exec.Command("go", "build", "-o", bin, "../../cmd/wrongendpoint-server")
		if err := build.Run(); err != nil {
			t.Fatalf("build directed worker: %v", err)
		}
	}
	bin, err := filepath.Abs(bin)
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.Open(bin)
	if err != nil {
		t.Fatal("cannot open selected worker binary")
	}
	hash := sha256.New()
	_, err = io.Copy(hash, binary)
	binary.Close()
	if err != nil {
		t.Fatal("cannot hash selected worker binary")
	}

	var mu sync.Mutex
	proofs := make(map[string]string)
	seen := make(map[string]bool, backlog)
	var active, peak, badPath, missingID, duplicateID, lateAttempt, sends int
	var service time.Duration
	sink := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Wrongendpoint-Verification-Request") == "1" {
			mu.Lock()
			code := proofs[r.URL.Path]
			mu.Unlock()
			if code == "" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("X-Wrongendpoint-Verification", code)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		started := time.Now()
		id := r.Header.Get("X-Wrongendpoint-Delivery-Id")
		mu.Lock()
		active++
		peak = max(peak, active)
		sends++
		if r.URL.Path != "/hook" {
			badPath++
		}
		if id == "" {
			missingID++
		}
		if seen[id] {
			duplicateID++
		}
		if r.Header.Get("X-Wrongendpoint-Attempt") != "1" {
			lateAttempt++
		}
		seen[id] = true
		mu.Unlock()
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
		mu.Lock()
		active--
		service += time.Since(started)
		mu.Unlock()
	})}
	receiver := directedListener(t, "WE_FIXTURE_SINK_PORT")
	go sink.Serve(receiver) //nolint:errcheck
	t.Cleanup(func() { sink.Close() })

	ln := directedListener(t, "WE_FIXTURE_API_PORT")
	file, err := ln.File()
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	base := "http://" + ln.Addr().String()
	verifiedURL, err := pgfixture.ApplicationURL(t.Context(), testutil.NewDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	token := ids.Token(24)
	common := recovery.ServerEnv(verifiedURL, base, strconv.Itoa(receiver.Addr().(*net.TCPAddr).Port), token)
	apiSocket, err := recovery.NewAPIListener(bin, file, ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer apiSocket.Close()
	api := exec.CommandContext(t.Context(), bin, "serve")
	api.Env = append(common, "WE_ROLE=api", "WE_LISTEN_ADDR="+ln.Addr().String())
	apiSocket.Configure(api)
	if err := api.Start(); err != nil {
		t.Fatal("could not start selected API binary")
	}
	apiSocket.Started(api.Process)
	apiDone := make(chan struct{})
	var apiExit error
	go func() {
		apiExit = api.Wait()
		close(apiDone)
	}()
	defer func() {
		forced, err := stopDirectedProcesses([]*exec.Cmd{api}, apiDone, directedShutdownGrace)
		if err != nil {
			t.Error(err)
			return
		}
		if forced || apiExit != nil {
			t.Errorf("selected API exit (forced=%v): %v", forced, apiExit)
		}
	}()
	probe := http.Client{Timeout: 250 * time.Millisecond}
	testutil.Eventually(t, 20*time.Second, "selected API to be ready", func() bool {
		resp, err := probe.Get(base + "/readyz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == 200
	})
	pool, err := db.Connect(t.Context(), verifiedURL, 2)
	if err != nil {
		t.Fatal("cannot observe directed database")
	}
	defer pool.Close()
	env := &testutil.Env{T: t, BaseURL: base, Cfg: &config.Config{SetupToken: token}}
	f := fixture{t: t, c: env.Setup()}
	ep, url := f.endpoint(nil)
	// Match the chaos destination inventory. Only /hook receives admitted
	// work; the other two destinations are idle throughout this drain.
	destination := func(name, path string, timeoutMS, slots int) string {
		id := f.destination(name, "http://"+receiver.Addr().String()+path, map[string]any{
			"timeout_ms": timeoutMS, "max_concurrency": slots,
			"retry_policy": map[string]any{"max_attempts": 6, "initial_backoff_ms": 100, "max_backoff_ms": 1000, "multiplier": 2,
				"jitter": 0.2, "max_age_seconds": 86400, "retry_on_status": []string{"5xx", "429"}, "retry_on_network_error": true},
		})
		ps := "/destinations/" + id
		d := f.c.Get(ps).Want(200)
		if d.Map()["verified"] != true {
			mu.Lock()
			proofs[path] = d.Str("verification_code")
			mu.Unlock()
			if v := f.c.Post(ps+"/verify", nil).Want(200).Map(); v["verified"] != true || v["method"] != "challenge" {
				t.Fatal("directed sink ownership challenge failed")
			}
		}
		return id
	}
	dest := destination("directed receiver", "/hook", 1000, 32)
	destination("late success", "/late", 30000, 4)
	destination("cancel in flight", "/c1", 1000, 1)
	f.route(ep, []string{dest}, nil)

	// Use ordinary durable admission and routing with workers stopped.
	ackIDs := make([]string, backlog)
	var next, acked atomic.Int64
	var wg sync.WaitGroup
	if !strings.HasPrefix(url, base+"/in/") {
		t.Fatal("unexpected admission destination")
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: 5 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 16}}
	defer client.CloseIdleConnections()
	for range 16 {
		wg.Go(func() {
			for {
				n := next.Add(1) - 1
				if n >= int64(backlog) {
					return
				}
				resp, err := client.Post(url, "application/json", strings.NewReader(fmt.Sprintf(`{"n":%d,"seed":%d}`, n, seed)))
				if err != nil {
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode == 200 && resp.Header.Get("X-Wrongendpoint-Event-Id") != "" {
					ackIDs[n] = resp.Header.Get("X-Wrongendpoint-Event-Id")
					acked.Add(1)
				}
			}
		})
	}
	wg.Wait()
	sample := func(ctx context.Context) (directedCounts, error) {
		var c directedCounts
		err := pool.QueryRow(ctx, `SELECT
			count(*) FILTER (WHERE status='pending' AND next_attempt_at<=now()),
			count(*) FILTER (WHERE status='pending' AND next_attempt_at>now()),
			count(*) FILTER (WHERE status='running'), count(*) FILTER (WHERE status='succeeded'),
			count(*) FILTER (WHERE status='dead'), count(*) FILTER (WHERE status='cancelled') FROM deliveries`).
			Scan(&c.Due, &c.Delayed, &c.Running, &c.Succeeded, &c.Dead, &c.Cancelled)
		return c, err
	}
	sampleOutsideLive := func() (directedCounts, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		return sample(ctx)
	}
	logSample := func(label string) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		s, err := recovery.Observe(ctx, pool)
		if err != nil {
			t.Errorf("database_sample %s unavailable: %v", label, err)
			return
		}
		data, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("database_sample %s %s", label, data)
	}
	logSample("drain_start")
	startCounts, err := sampleOutsideLive()
	if err != nil {
		t.Fatal("initial directed queue observation unavailable")
	}
	if acked.Load() != int64(backlog) || startCounts != (directedCounts{Due: backlog}) {
		t.Fatalf("offered=%d acknowledged=%d start=%+v", backlog, acked.Load(), startCounts)
	}

	// Count startup and claim discovery against the four-minute deadline.
	started := time.Now()
	live, cancelLive := context.WithDeadline(t.Context(), started.Add(directedDrainDeadline))
	defer cancelLive()
	var workers []*exec.Cmd
	var waits sync.WaitGroup
	var earlyExit atomic.Bool
	costs := make([]recovery.ProcessCost, 3)
	exits := make([]error, len(costs))
	var poolReports []*os.File
	stopWorkers := sync.OnceFunc(func() {
		reaped := make(chan struct{})
		go func() {
			waits.Wait()
			close(reaped)
		}()
		forced, err := stopDirectedProcesses(workers, reaped, directedShutdownGrace)
		if err != nil {
			t.Error(err)
			return
		}
		if forced {
			t.Error("selected workers did not exit within graceful shutdown")
		}
		for worker, err := range exits {
			if err != nil {
				t.Errorf("worker-%d exit: %v", worker+1, err)
			}
		}
		for worker, f := range poolReports {
			c, err := readPoolCost(f)
			if err != nil {
				t.Error(err)
				continue
			}
			data, err := json.Marshal(c)
			if err != nil {
				t.Error(err)
				continue
			}
			t.Logf("pool_cost worker-%d %s", worker+1, data)
		}
		data, err := json.Marshal(costs)
		if err != nil {
			t.Error(err)
		} else {
			t.Logf("worker_process_costs %s", data)
		}
	})
	defer stopWorkers()
	for worker := range 3 {
		cmd := exec.CommandContext(t.Context(), bin, "serve")
		cmd.Env = append(common, "WE_ROLE=worker", "WE_LISTEN_ADDR=127.0.0.1:0")
		if observePools {
			var report *os.File
			cmd, report = poolProbeWorker(t, cmd.Env)
			poolReports = append(poolReports, report)
		}
		if err := cmd.Start(); err != nil {
			t.Fatalf("start selected worker: %v", err)
		}
		workers = append(workers, cmd)
		waits.Go(func() {
			exits[worker] = cmd.Wait()
			costs[worker].Add(cmd.ProcessState)
			earlyExit.Store(true)
		})
	}
	// Sample server-visible lock waiters once while the backlog is still live.
	// Return only counts; statement text can contain captured input.
	var observedLockWaits bool
	last, liveErr := pollDirectedDrain(live, 200*time.Millisecond, sample, func(ctx context.Context, s directedSample) (bool, error) {
		end := s.counts
		if earlyExit.Load() || end.Succeeded+end.Dead+end.Cancelled >= backlog {
			return true, nil
		}
		if !observedLockWaits && s.at.Sub(started) >= time.Second && end.Due > 0 {
			var waiters, stateWaiters int
			err := pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE query ILIKE 'UPDATE destination_state SET consecutive_failures%')
				FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&waiters, &stateWaiters)
			if err != nil {
				return false, err
			}
			t.Logf("directed_lock_sample elapsed_seconds=%.3f due=%d lock_waiters=%d destination_state_update_waiters=%d", s.at.Sub(started).Seconds(), end.Due, waiters, stateWaiters)
			observedLockWaits = true
		}
		return false, nil
	})
	elapsed := time.Since(started)
	exitedDuringDrain := earlyExit.Load()
	var end *directedCounts
	var lastLive any
	if last != nil {
		lastLive = map[string]any{"counts": last.counts, "elapsed_seconds": last.at.Sub(started).Seconds()}
		if liveErr == nil && !exitedDuringDrain {
			end = &last.counts
			elapsed = last.at.Sub(started)
		}
	}
	cancelLive()
	mu.Lock()
	receiverOK := sends == backlog && len(seen) == backlog && badPath+missingID+duplicateID+lateAttempt == 0 && peak <= 32
	raw, err := json.Marshal(map[string]any{"binary_sha256": fmt.Sprintf("%x", hash.Sum(nil)),
		"api_transport": apiSocket.Mode(), "seed": seed, "offered": backlog, "acknowledged": acked.Load(), "start": startCounts, "end": end,
		"elapsed_seconds": elapsed.Seconds(), "last_live_sample": lastLive, "final_observation_missing": end == nil, "sink_requests": sends, "sink_peak": peak, "sink_service_seconds": service.Seconds(), "sink_wrong_path": badPath, "sink_missing_identity": missingID, "sink_duplicate_identity": duplicateID, "sink_non_first_attempt": lateAttempt})
	mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if observePools {
		t.Logf("directed_pool_probe (binary_sha256 identifies the API) %s", raw)
	} else {
		t.Logf("directed_drain %s", raw)
	}
	logSample("drain_end")
	stopWorkers()
	// Keep graceful settlement after the deadline separate from the live result.
	cutoff, err := sampleOutsideLive()
	if err != nil {
		t.Fatal("directed history after workers stopped unavailable")
	}
	data, err := json.Marshal(cutoff)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("directed_history_after_workers_stopped %s", data)
	if end == nil || !receiverOK || *end != (directedCounts{Succeeded: backlog}) || cutoff != *end || elapsed > directedDrainDeadline {
		diagnoseDirectedAttempts(t, pool)
		t.Fatal("directed drain missed its deadline or receiver invariants")
	}

	// Reconcile the identities, including the committed attempt result.
	history, cancelHistory := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancelHistory()
	rows, err := pool.Query(history, `SELECT d.id::text,e.id::text,(convert_from(e.body,'UTF8')::jsonb->>'n')::int
		FROM deliveries d JOIN delivery_attempts a ON a.delivery_id=d.id JOIN events e ON e.id=d.event_id
		WHERE d.status='succeeded' AND d.attempt_count=1 AND a.attempt=1 AND a.status='succeeded' AND a.response_status=200 AND e.accepted
		 AND convert_from(e.body,'UTF8')::jsonb->>'seed'=$1`, strconv.FormatUint(seed, 10))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	mu.Lock()
	defer mu.Unlock()
	for rows.Next() {
		var id, eventID string
		var n int
		if err := rows.Scan(&id, &eventID, &n); err != nil {
			t.Fatal(err)
		}
		if !seen[id] {
			t.Fatal("attempt missing from receiver ledger")
		}
		if n < 0 || n >= backlog || ackIDs[n] != eventID {
			t.Fatal("stored event mismatches its acknowledgement")
		}
		ackIDs[n] = ""
		delete(seen, id)
	}
	if rows.Err() != nil || len(seen) != 0 {
		t.Fatal("unreconciled directed drain history")
	}
}

// Report aggregate attempt evidence after workers stop. A retry can reach
// the receiver for the first time after an earlier claim expired or its
// transmission failed. Keep these cases separate without exposing payloads.
func diagnoseDirectedAttempts(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var counts [5]int64
	err := pool.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE status='lost' AND transmission_reserved_at IS NULL),
		count(*) FILTER (WHERE status='lost' AND transmission_reserved_at IS NOT NULL),
		count(*) FILTER (WHERE status='failed' AND transmission_reserved_at IS NULL),
		count(*) FILTER (WHERE status='failed' AND transmission_reserved_at IS NOT NULL),
		count(*) FILTER (WHERE status='succeeded' AND attempt>1)
		FROM delivery_attempts`).Scan(&counts[0], &counts[1], &counts[2], &counts[3], &counts[4])
	if err != nil {
		t.Log("directed attempt counts unavailable")
		return
	}
	t.Logf("directed_attempt_counts lost_unreserved=%d lost_reserved=%d failed_unreserved=%d failed_reserved=%d later_success=%d",
		counts[0], counts[1], counts[2], counts[3], counts[4])
}
