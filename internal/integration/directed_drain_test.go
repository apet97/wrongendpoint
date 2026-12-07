//go:build unix

package integration

import (
	"crypto/sha256"
	"encoding/json"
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
	seen := make(map[string]bool, backlog)
	var active, peak, bad, sends int
	var service time.Duration
	sink := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		id := r.Header.Get("X-Wrongendpoint-Delivery-Id")
		mu.Lock()
		active++
		peak = max(peak, active)
		sends++
		if r.URL.Path != "/hook" || id == "" || seen[id] || r.Header.Get("X-Wrongendpoint-Attempt") != "1" {
			bad++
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
	defer func() {
		_ = api.Process.Signal(syscall.SIGTERM)
		if err := api.Wait(); err != nil {
			t.Errorf("selected API exit: %v", err)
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
		return f.destination(name, "http://"+receiver.Addr().String()+path, map[string]any{
			"timeout_ms": timeoutMS, "max_concurrency": slots,
			"retry_policy": map[string]any{"max_attempts": 6, "initial_backoff_ms": 100, "max_backoff_ms": 1000, "multiplier": 2,
				"jitter": 0.2, "max_age_seconds": 86400, "retry_on_status": []string{"5xx", "429"}, "retry_on_network_error": true},
		})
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
	type counts struct{ Due, Delayed, Running, Succeeded, Dead, Cancelled int }
	sample := func() counts {
		var c counts
		err := pool.QueryRow(t.Context(), `SELECT
			count(*) FILTER (WHERE status='pending' AND next_attempt_at<=now()),
			count(*) FILTER (WHERE status='pending' AND next_attempt_at>now()),
			count(*) FILTER (WHERE status='running'), count(*) FILTER (WHERE status='succeeded'),
			count(*) FILTER (WHERE status='dead'), count(*) FILTER (WHERE status='cancelled') FROM deliveries`).
			Scan(&c.Due, &c.Delayed, &c.Running, &c.Succeeded, &c.Dead, &c.Cancelled)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	logSample := func(label string) {
		s, err := recovery.Observe(t.Context(), pool)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("database_sample %s %s", label, data)
	}
	logSample("drain_start")
	startCounts := sample()
	if acked.Load() != int64(backlog) || startCounts != (counts{Due: backlog}) {
		t.Fatalf("offered=%d acknowledged=%d start=%+v", backlog, acked.Load(), startCounts)
	}

	// Count startup and claim discovery against the four-minute deadline.
	started := time.Now()
	var workers []*exec.Cmd
	var waits sync.WaitGroup
	var earlyExit atomic.Bool
	costs := make([]recovery.ProcessCost, 3)
	exits := make([]error, len(costs))
	var poolReports []*os.File
	stopWorkers := sync.OnceFunc(func() {
		for _, cmd := range workers {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
		waits.Wait()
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
	deadline := started.Add(4 * time.Minute)
	// Sample server-visible lock waiters once while the backlog is still live.
	// Return only counts; statement text can contain captured input.
	var observedLockWaits bool
	end := sample()
	for end.Succeeded+end.Dead+end.Cancelled < backlog && time.Now().Before(deadline) && !earlyExit.Load() {
		time.Sleep(200 * time.Millisecond)
		end = sample()
		if !observedLockWaits && time.Since(started) >= time.Second && end.Due > 0 {
			var waiters, stateWaiters int
			err := pool.QueryRow(t.Context(), `SELECT count(*), count(*) FILTER (WHERE query ILIKE 'UPDATE destination_state SET consecutive_failures%')
				FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&waiters, &stateWaiters)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("directed_lock_sample elapsed_seconds=%.3f due=%d lock_waiters=%d destination_state_update_waiters=%d", time.Since(started).Seconds(), end.Due, waiters, stateWaiters)
			observedLockWaits = true
		}
	}
	elapsed := time.Since(started)
	exitedDuringDrain := earlyExit.Load()
	mu.Lock()
	receiverOK := sends == backlog && len(seen) == backlog && bad == 0 && peak <= 32
	raw, err := json.Marshal(map[string]any{"binary_sha256": fmt.Sprintf("%x", hash.Sum(nil)),
		"api_transport": apiSocket.Mode(), "seed": seed, "offered": backlog, "acknowledged": acked.Load(), "start": startCounts, "end": end,
		"elapsed_seconds": elapsed.Seconds(), "sink_requests": sends, "sink_peak": peak, "sink_service_seconds": service.Seconds()})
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
	cutoff := sample()
	data, err := json.Marshal(cutoff)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("directed_history_after_workers_stopped %s", data)
	if exitedDuringDrain || !receiverOK || end != (counts{Succeeded: backlog}) || cutoff != end || elapsed > 4*time.Minute {
		t.Fatal("directed drain missed its deadline or receiver invariants")
	}

	// Reconcile the identities, including the committed attempt result.
	rows, err := pool.Query(t.Context(), `SELECT d.id::text,e.id::text,(convert_from(e.body,'UTF8')::jsonb->>'n')::int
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
