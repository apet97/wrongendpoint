//go:build unix

// Command chaos checks the delivery guarantees of WrongEndpoint under injected failures.
//
// It runs the real server binary as separate processes (one API process, several worker
// processes) against a real PostgreSQL server, sends events, and injects faults while
// they flow:
//
//   - SIGKILL of a worker process
//   - SIGSTOP of a worker process for longer than the delivery lease, then SIGCONT
//     (the worker continues with stale leases, like after a long pause or a partition)
//   - SIGKILL of the API process
//   - SIGKILL of PostgreSQL (crash recovery from the write-ahead log)
//   - a destination that answers 500, answers too late, closes the connection before it
//     processes the request, or processes the request and then closes the connection
//
// When the load ends, the faults stop, the system settles, and the tool compares three
// independent records: what the senders saw (acknowledgements), what the database holds,
// and what the destination received. It then checks the invariants listed in
// docs/failure-testing.md and exits with status 1 if one does not hold.
//
//	go run ./bench/cmd/chaos -duration 90s -out bench/results
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
)

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "chaos:", err)
		os.Exit(2)
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func freeAddr() string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(err)
	defer ln.Close()
	return ln.Addr().String()
}

// ------------------------------------------------------------------ processes

// proc supervises one server process: it restarts the process whenever it exits, the way
// a container restart policy or systemd would.
type proc struct {
	name string
	bin  string
	env  []string
	logf *os.File

	mu       sync.Mutex
	cmd      *exec.Cmd
	stopping bool
	starts   atomic.Int64
}

func (p *proc) run() {
	for {
		p.mu.Lock()
		if p.stopping {
			p.mu.Unlock()
			return
		}
		cmd := exec.Command(p.bin, "serve")
		cmd.Env = p.env
		cmd.Stdout, cmd.Stderr = p.logf, p.logf
		if err := cmd.Start(); err != nil {
			p.mu.Unlock()
			time.Sleep(300 * time.Millisecond)
			continue
		}
		p.cmd = cmd
		p.starts.Add(1)
		p.mu.Unlock()
		cmd.Wait() //nolint:errcheck
		time.Sleep(200 * time.Millisecond)
	}
}

func (p *proc) signal(sig syscall.Signal) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd != nil && p.cmd.Process != nil {
		p.cmd.Process.Signal(sig) //nolint:errcheck
	}
}

func (p *proc) stop() {
	p.mu.Lock()
	p.stopping = true
	cmd := p.cmd
	p.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		cmd.Process.Signal(syscall.SIGCONT) //nolint:errcheck
		cmd.Process.Signal(syscall.SIGTERM) //nolint:errcheck
	}
}

// ------------------------------------------------------------------ destination

type seen struct {
	Attempt  int
	Accepted bool // the destination processed the request (it would have applied its side effect)
	Fault    string
	Arrived  time.Time
	Done     time.Time // when the destination finished handling the request
}

// sink is the destination. It keeps its own record of every request, independent of the
// database, and misbehaves on purpose until heal() is called.
type sink struct {
	mu       sync.Mutex
	byID     map[string][]seen
	healthy  atomic.Bool
	timeout  time.Duration
	rnd      *rand.Rand
	rndMu    sync.Mutex
	faults   map[string]int
	requests atomic.Int64
	stage    chan int // attempt numbers of the scripted scenario
}

func (s *sink) pick() string {
	if s.healthy.Load() {
		return "ok"
	}
	s.rndMu.Lock()
	x := s.rnd.Float64()
	s.rndMu.Unlock()
	switch {
	case x < 0.48:
		return "ok"
	case x < 0.58:
		return "ok_slow"
	case x < 0.70:
		return "http_500"
	case x < 0.80:
		return "answer_after_timeout"
	case x < 0.90:
		return "process_then_drop_connection"
	default:
		return "drop_connection_before_processing"
	}
}

func (s *sink) record(id string, r seen) {
	r.Done = time.Now()
	s.mu.Lock()
	s.byID[id] = append(s.byID[id], r)
	s.faults[r.Fault]++
	s.mu.Unlock()
}

func (s *sink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	arrived := time.Now()
	body, _ := io.ReadAll(r.Body)
	s.requests.Add(1)
	id := r.Header.Get("X-Wrongendpoint-Delivery-Id")
	attempt, _ := strconv.Atoi(r.Header.Get("X-Wrongendpoint-Attempt"))
	if bytes.Contains(body, []byte(`"staleok"`)) {
		// Scripted behaviour for the late-success scenario: attempt 1 is accepted, but its
		// worker is frozen before it reads the answer; attempt 2 fails.
		// The destination of this scenario has a timeout of 30 s.
		select {
		case s.stage <- attempt:
		default:
		}
		switch attempt {
		case 1:
			time.Sleep(300 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
			s.record(id, seen{attempt, true, "scripted_ok", arrived, time.Time{}})
		case 2:
			time.Sleep(1500 * time.Millisecond)
			w.WriteHeader(http.StatusInternalServerError)
			s.record(id, seen{attempt, false, "scripted_500_slow", arrived, time.Time{}})
		default:
			w.WriteHeader(http.StatusOK)
			s.record(id, seen{attempt, true, "scripted_extra_attempt", arrived, time.Time{}})
		}
		return
	}
	if bytes.Contains(body, []byte(`"stale"`)) {
		// Scripted behaviour for the stale-worker scenario (see staleWorkerScenario).
		select {
		case s.stage <- attempt:
		default:
		}
		switch attempt {
		case 1:
			time.Sleep(300 * time.Millisecond)
			w.WriteHeader(http.StatusInternalServerError)
			s.record(id, seen{attempt, false, "scripted_500", arrived, time.Time{}})
		case 2:
			time.Sleep(s.timeout * 9 / 10)
			w.WriteHeader(http.StatusOK)
			s.record(id, seen{attempt, true, "scripted_ok_slow", arrived, time.Time{}})
		default:
			w.WriteHeader(http.StatusOK)
			s.record(id, seen{attempt, true, "scripted_extra_attempt", arrived, time.Time{}})
		}
		return
	}
	drop := func() {
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				conn.Close()
			}
		}
	}
	switch fault := s.pick(); fault {
	case "ok":
		w.WriteHeader(http.StatusOK)
		s.record(id, seen{attempt, true, fault, arrived, time.Time{}})
	case "ok_slow":
		// A healthy but slow destination: it answers 200 inside the timeout.
		time.Sleep(s.timeout * 7 / 10)
		w.WriteHeader(http.StatusOK)
		s.record(id, seen{attempt, true, fault, arrived, time.Time{}})
	case "http_500":
		w.WriteHeader(http.StatusInternalServerError)
		s.record(id, seen{attempt, false, fault, arrived, time.Time{}})
	case "answer_after_timeout":
		// The destination does its work and answers 200, but too late for the sender.
		time.Sleep(s.timeout + 500*time.Millisecond)
		w.WriteHeader(http.StatusOK)
		s.record(id, seen{attempt, true, fault, arrived, time.Time{}})
	case "process_then_drop_connection":
		drop()
		s.record(id, seen{attempt, true, fault, arrived, time.Time{}})
	default:
		drop()
		s.record(id, seen{attempt, false, fault, arrived, time.Time{}})
	}
}

// ------------------------------------------------------------------ API helper

type api struct {
	base string
	ws   string
	http *http.Client
}

func (a *api) call(method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, a.base+"/api/v1"+path, rd)
	req.Header.Set("Content-Type", "application/json")
	if a.ws != "" {
		req.Header.Set("X-WrongEndpoint-Workspace", a.ws)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s: %d %s", method, path, resp.StatusCode, raw)
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// ------------------------------------------------------------------ report

type check struct {
	ID         string `json:"id"`
	Statement  string `json:"statement"`
	Checked    int    `json:"checked"`
	Violations int    `json:"violations"`
	Example    string `json:"example,omitempty"`
}

type report struct {
	Date        string         `json:"date"`
	Seed        uint64         `json:"seed"`
	Duration    string         `json:"load_duration"`
	Workers     int            `json:"worker_processes"`
	Postgres    string         `json:"postgres"`
	Faults      map[string]int `json:"faults_injected"`
	SinkFaults  map[string]int `json:"destination_behaviour"`
	Sent        int            `json:"requests_sent"`
	Acked       int            `json:"requests_acknowledged"`
	NotAcked    int            `json:"requests_not_acknowledged"`
	Stored      int            `json:"events_stored"`
	StoredNoAck int            `json:"events_stored_without_acknowledgement"`
	Deliveries  map[string]int `json:"deliveries_by_final_status"`
	Attempts    map[string]int `json:"attempts_by_final_status"`
	SinkReqs    int64          `json:"requests_received_by_destination"`
	Duplicates  int            `json:"deliveries_accepted_more_than_once"`
	MaxAccepted int            `json:"max_acceptances_of_one_delivery"`
	DeadButSeen int            `json:"dead_deliveries_the_destination_had_accepted"`
	SettleSecs  float64        `json:"seconds_to_settle_after_faults_stopped"`
	Recovery    string         `json:"recovery_probe"`
	Restarts    map[string]int `json:"process_starts"`
	Checks      []check        `json:"invariants"`
	Pass        bool           `json:"pass"`
}

func main() {
	out := flag.String("out", "bench/results", "directory for the report")
	bin := flag.String("bin", "bin/wrongendpoint-server", "server binary")
	admin := flag.String("db", envOr("WE_TEST_DATABASE_URL", "postgres://wrongendpoint:devpassword@127.0.0.1:55440/wrongendpoint?sslmode=disable"), "PostgreSQL URL used to create the test database")
	pgContainer := flag.String("pg-container", "wrongendpoint-dev-pg", "Docker container of PostgreSQL to kill; empty disables this fault")
	duration := flag.Duration("duration", 90*time.Second, "how long to send events and inject faults")
	rate := flag.Int("rate", 120, "events per second")
	workers := flag.Int("workers", 3, "worker processes")
	seedFlag := flag.Uint64("seed", 0, "seed of the fault schedule (0: from the clock)")
	staleRoundsFlag := flag.Int("stale-rounds", 3, "rounds of the directed stale-worker scenario")
	flag.Parse()
	seed := *seedFlag
	if seed == 0 {
		seed = uint64(time.Now().UnixNano())
	}
	rnd := rand.New(rand.NewPCG(seed, 42))
	ctx := context.Background()
	must(os.MkdirAll(*out, 0o755))

	// Fresh database.
	conn, err := pgx.Connect(ctx, *admin)
	must(err)
	_, _ = conn.Exec(ctx, "DROP DATABASE IF EXISTS we_chaos WITH (FORCE)")
	_, err = conn.Exec(ctx, "CREATE DATABASE we_chaos")
	must(err)
	var pgVersion string
	_ = conn.QueryRow(ctx, "SHOW server_version").Scan(&pgVersion)
	conn.Close(ctx)
	dbURL := (*admin)[:strings.LastIndex(*admin, "/")] + "/we_chaos?sslmode=disable"
	if *pgContainer != "" {
		must(checkContainerServes(*pgContainer, *admin))
	}

	logf, err := os.CreateTemp("", "we-chaos-*.log")
	must(err)
	defer os.Remove(logf.Name())

	const destTimeout = time.Second
	apiAddr := freeAddr()
	base := "http://" + apiAddr
	common := append(os.Environ(), "WE_DATABASE_URL="+dbURL, "WE_BASE_URL="+base,
		"WE_SECRET_KEY=Y2hhb3Mtb25seS1rZXktbm90LWZvci1wcm9kLTAwMDE=", "WE_SETUP_TOKEN=chaos", "WE_OUTBOUND_MODE=trusted", "WE_LOG_LEVEL=warn",
		"WE_DEFAULT_INGEST_RATE_PER_SEC=100000", "WE_API_RATE_PER_SEC=100000", "WE_DB_MAX_CONNS=10", "WE_WORKER_CONCURRENCY=32",
		"WE_WORKER_POLL_INTERVAL_MS=200", "WE_LEASE_MARGIN_SECONDS=1", "WE_SHUTDOWN_GRACE_SECONDS=2")
	procs := []*proc{{name: "api", bin: *bin, logf: logf, env: append(append([]string{}, common...), "WE_ROLE=api", "WE_LISTEN_ADDR="+apiAddr)}}
	for i := 0; i < *workers; i++ {
		procs = append(procs, &proc{name: fmt.Sprintf("worker-%d", i+1), bin: *bin, logf: logf,
			env: append(append([]string{}, common...), "WE_ROLE=worker", "WE_LISTEN_ADDR="+freeAddr())})
	}
	// Start the API process first so that it applies the migrations alone.
	go procs[0].run()
	defer func() {
		for _, p := range procs {
			p.stop()
		}
		time.Sleep(2500 * time.Millisecond)
	}()
	waitReady := func(d time.Duration) bool {
		deadline := time.Now().Add(d)
		for time.Now().Before(deadline) {
			resp, err := http.Get(base + "/readyz")
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode == 200 {
					return true
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		return false
	}
	if !waitReady(20 * time.Second) {
		must(fmt.Errorf("the API process did not become ready; log: %s", logf.Name()))
	}
	for _, p := range procs[1:] {
		go p.run()
	}

	// Destination.
	sk := &sink{byID: map[string][]seen{}, timeout: destTimeout, rnd: rand.New(rand.NewPCG(seed, 7)), faults: map[string]int{}, stage: make(chan int, 16)}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(err)
	go http.Serve(ln, sk) //nolint:errcheck

	// Workspace, endpoint, destination, route.
	jar, _ := cookiejar.New(nil)
	a := &api{base: base, http: &http.Client{Jar: jar, Timeout: 20 * time.Second}}
	var me struct {
		Workspaces []struct{ ID string } `json:"workspaces"`
	}
	must(a.call("POST", "/auth/setup", map[string]any{"setup_token": "chaos", "email": "chaos@example.com", "name": "Chaos", "password": "chaos test password"}, &me))
	a.ws = me.Workspaces[0].ID
	must(a.call("PATCH", "/workspace", map[string]any{"ingest_rate_per_sec": 100000}, nil))
	var ep struct{ ID, URL string }
	must(a.call("POST", "/endpoints", map[string]any{"name": "chaos"}, &ep))
	var dest struct{ ID string }
	const maxAttempts = 6
	must(a.call("POST", "/destinations", map[string]any{"name": "sink", "url": "http://" + ln.Addr().String() + "/hook", "timeout_ms": int(destTimeout.Milliseconds()),
		"max_concurrency": 32, "retry_policy": map[string]any{"max_attempts": maxAttempts, "initial_backoff_ms": 100, "max_backoff_ms": 1000, "multiplier": 2,
			"jitter": 0.2, "max_age_seconds": 86400, "retry_on_status": []string{"5xx", "429"}, "retry_on_network_error": true}}, &dest))
	must(a.call("POST", "/routes", map[string]any{"endpoint_id": ep.ID, "name": "all", "destination_ids": []string{dest.ID}}, nil))
	// The late-success scenario needs a timeout that outlasts a frozen worker, so that the
	// worker reads the answer of the destination when it resumes (see lateSuccess).
	var lateEp struct{ ID, URL string }
	must(a.call("POST", "/endpoints", map[string]any{"name": "late success"}, &lateEp))
	var lateDest struct{ ID string }
	must(a.call("POST", "/destinations", map[string]any{"name": "sink, long timeout", "url": "http://" + ln.Addr().String() + "/late", "timeout_ms": 30000,
		"max_concurrency": 4, "retry_policy": map[string]any{"max_attempts": maxAttempts, "initial_backoff_ms": 100, "max_backoff_ms": 1000, "multiplier": 2,
			"jitter": 0.2, "max_age_seconds": 86400, "retry_on_status": []string{"5xx", "429"}, "retry_on_network_error": true}}, &lateDest))
	must(a.call("POST", "/routes", map[string]any{"endpoint_id": lateEp.ID, "name": "all", "destination_ids": []string{lateDest.ID}}, nil))

	rep := report{Date: time.Now().UTC().Format(time.RFC3339), Seed: seed, Duration: duration.String(), Workers: *workers, Postgres: pgVersion,
		Faults: map[string]int{}, Deliveries: map[string]int{}, Attempts: map[string]int{}, Restarts: map[string]int{}}
	fmt.Printf("seed %d, %s of load at %d events/s, %d worker processes, lease %s\n", seed, *duration, *rate, *workers, destTimeout+time.Second)

	// ---------------------------------------------------------------- load
	var (
		ackMu sync.Mutex
		acked = map[int]string{} // n -> event id from the acknowledgement
		sent  atomic.Int64
	)
	sender := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 64}}
	loadCtx, stopLoad := context.WithTimeout(ctx, *duration)
	defer stopLoad()
	var wg sync.WaitGroup
	tick := time.NewTicker(time.Second / time.Duration(*rate))
	go func() {
		defer tick.Stop()
		for n := 0; ; n++ {
			select {
			case <-loadCtx.Done():
				return
			case <-tick.C:
			}
			sent.Add(1)
			wg.Add(1)
			go func(n int) {
				defer wg.Done()
				req, _ := http.NewRequest("POST", ep.URL, strings.NewReader(fmt.Sprintf(`{"n":%d,"seed":%d}`, n, seed)))
				req.Header.Set("Content-Type", "application/json")
				resp, err := sender.Do(req)
				if err != nil {
					return
				}
				io.Copy(io.Discard, resp.Body) //nolint:errcheck
				resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					ackMu.Lock()
					acked[n] = resp.Header.Get("X-Wrongendpoint-Event-Id")
					ackMu.Unlock()
				}
			}(n)
		}
	}()

	// ---------------------------------------------------------------- faults
	docker := func(args ...string) error { return exec.Command("docker", args...).Run() }
	var faultMu sync.Mutex
	inject := func(name string) {
		faultMu.Lock()
		rep.Faults[name]++
		faultMu.Unlock()
		fmt.Printf("  %6.1fs  %s\n", time.Since(start).Seconds(), name)
	}
	lastPG := time.Now()
	faultNo := 0
	var pauses sync.WaitGroup
faults:
	for {
		select {
		case <-loadCtx.Done():
			break faults
		case <-time.After(time.Duration(1500+rnd.IntN(2000)) * time.Millisecond):
		}
		w := procs[1+rnd.IntN(len(procs)-1)]
		x := rnd.Float64()
		// The first four faults are one of each kind, so that every run covers all of them.
		if firstRound := []float64{0.1, 0.5, 0.8, 0.95}; faultNo < len(firstRound) {
			x = firstRound[faultNo]
			if faultNo == 3 {
				lastPG = time.Time{}
			}
		}
		faultNo++
		switch {
		case x < 0.40:
			inject("SIGKILL " + w.name)
			w.signal(syscall.SIGKILL)
		case x < 0.70:
			inject("SIGSTOP " + w.name + " for 4s (longer than the lease)")
			w.signal(syscall.SIGSTOP)
			pauses.Add(1)
			go func() { defer pauses.Done(); time.Sleep(4 * time.Second); w.signal(syscall.SIGCONT) }()
		case x < 0.85:
			inject("SIGKILL api")
			procs[0].signal(syscall.SIGKILL)
		default:
			if *pgContainer == "" || time.Since(lastPG) < 20*time.Second {
				continue
			}
			inject("SIGKILL postgres")
			if err := docker("kill", "-s", "KILL", *pgContainer); err != nil {
				must(fmt.Errorf("docker kill %s: %w", *pgContainer, err))
			}
			time.Sleep(time.Duration(500+rnd.IntN(2000)) * time.Millisecond)
			must(docker("start", *pgContainer))
			lastPG = time.Now()
		}
	}
	wg.Wait()
	pauses.Wait()

	// ---------------------------------------------------------------- settle
	faultsStopped := time.Now()
	for _, p := range procs {
		p.signal(syscall.SIGCONT)
	}
	sk.healthy.Store(true)
	fmt.Println("faults stopped; waiting for the system to settle")
	var db *pgx.Conn
	for i := 0; ; i++ {
		if db, err = pgx.Connect(ctx, dbURL); err == nil {
			break
		}
		if i > 300 {
			must(fmt.Errorf("PostgreSQL did not come back: %w", err))
		}
		time.Sleep(200 * time.Millisecond)
	}
	defer db.Close(ctx)
	settled := false
	for time.Since(faultsStopped) < 4*time.Minute {
		var open int
		if err := db.QueryRow(ctx, `SELECT count(*) FROM deliveries WHERE status IN ('pending', 'running')`).Scan(&open); err == nil && open == 0 {
			// Stable twice in a row, so that a claim in progress is not missed.
			time.Sleep(1500 * time.Millisecond)
			if err := db.QueryRow(ctx, `SELECT count(*) FROM deliveries WHERE status IN ('pending', 'running')`).Scan(&open); err == nil && open == 0 {
				settled = true
				break
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	rep.SettleSecs = time.Since(faultsStopped).Seconds()
	// Late answers of the destination and late completions of resumed workers.
	time.Sleep(destTimeout + 2*time.Second)

	// Recovery probe: after all faults, the system must work without any manual step.
	probeOK := 0
	const probes = 25
	if waitReady(30 * time.Second) {
		probeIDs := []string{}
		for i := 0; i < probes; i++ {
			req, _ := http.NewRequest("POST", ep.URL, strings.NewReader(fmt.Sprintf(`{"probe":%d,"seed":%d}`, i, seed)))
			if resp, err := sender.Do(req); err == nil {
				resp.Body.Close()
				if resp.StatusCode == 200 {
					probeIDs = append(probeIDs, resp.Header.Get("X-Wrongendpoint-Event-Id"))
				}
			}
		}
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) && probeOK < probes {
			_ = db.QueryRow(ctx, `SELECT count(*) FROM deliveries WHERE event_id = ANY($1::uuid[]) AND status = 'succeeded'`, probeIDs).Scan(&probeOK)
			time.Sleep(300 * time.Millisecond)
		}
	}
	rep.Recovery = fmt.Sprintf("%d of %d events sent after the faults were accepted and delivered", probeOK, probes)
	time.Sleep(time.Second)

	// ---------------------------------------------------------------- stale worker
	// A directed scenario for the race that random faults rarely hit: a worker is frozen
	// with an attempt in flight, another worker takes the delivery over, and the first
	// worker wakes up and reports its old failure exactly while the new attempt is in
	// flight. The report must not change the delivery.
	type staleRound struct{ eventID, note string }
	var staleRounds []staleRound
	waitStage := func(want int, d time.Duration) bool {
		deadline := time.After(d)
		for {
			select {
			case got := <-sk.stage:
				if got == want {
					return true
				}
			case <-deadline:
				return false
			}
		}
	}
	// directed runs one round of a directed scenario. The marker selects the scripted
	// behaviour of the destination.
	directed := func(marker string, round int) staleRound {
		wa, wb := procs[1], procs[2]
		for _, p := range procs[1:] {
			p.signal(syscall.SIGSTOP)
		}
		wa.signal(syscall.SIGCONT)
		time.Sleep(300 * time.Millisecond)
		for len(sk.stage) > 0 {
			<-sk.stage
		}
		req, _ := http.NewRequest("POST", ep.URL, strings.NewReader(fmt.Sprintf(`{"%s":%d,"seed":%d}`, marker, round, seed)))
		resp, err := sender.Do(req)
		if err != nil || resp.StatusCode != 200 {
			return staleRound{"", fmt.Sprintf("round %d: the event was not accepted", round)}
		}
		resp.Body.Close()
		sr := staleRound{eventID: resp.Header.Get("X-Wrongendpoint-Event-Id")}
		switch {
		case !waitStage(1, 15*time.Second):
			sr.note = "attempt 1 did not reach the destination"
		default:
			wa.signal(syscall.SIGSTOP) // frozen with attempt 1 in flight
			wb.signal(syscall.SIGCONT)
			if !waitStage(2, 30*time.Second) {
				sr.note = "the second worker did not take the delivery over"
			} else {
				wa.signal(syscall.SIGCONT) // wakes up and reports attempt 1 while attempt 2 is in flight
				fmt.Printf("  %s round %d: worker-1 resumed while attempt 2 was in flight\n", marker, round+1)
			}
		}
		time.Sleep(destTimeout + 2500*time.Millisecond) // attempt 2 finishes; room for a wrong attempt 3
		for _, p := range procs[1:] {
			p.signal(syscall.SIGCONT)
		}
		return sr
	}
	for round := 0; round < *staleRoundsFlag; round++ {
		staleRounds = append(staleRounds, directed("stale", round))
	}
	// Late success. The destination accepted attempt 1, but its worker is frozen before it
	// reads the answer. An operator cancels and retries the delivery, a second worker sends
	// attempt 2, and the first worker resumes while attempt 2 is in flight and reports its
	// success. Attempt 2 then fails. A takeover through lease expiry cannot produce this
	// deterministically: the request timer of the frozen worker always expires before its
	// lease, and on resume the timeout usually wins over the buffered answer.
	lateSuccess := func(round int) staleRound {
		wa, wb := procs[1], procs[2]
		defer func() {
			for _, p := range procs[1:] {
				p.signal(syscall.SIGCONT)
			}
		}()
		for _, p := range procs[1:] {
			p.signal(syscall.SIGSTOP)
		}
		wa.signal(syscall.SIGCONT)
		time.Sleep(300 * time.Millisecond)
		for len(sk.stage) > 0 {
			<-sk.stage
		}
		req, _ := http.NewRequest("POST", lateEp.URL, strings.NewReader(fmt.Sprintf(`{"staleok":%d,"seed":%d}`, round, seed)))
		resp, err := sender.Do(req)
		if err != nil || resp.StatusCode != 200 {
			return staleRound{"", fmt.Sprintf("round %d: the event was not accepted", round)}
		}
		resp.Body.Close()
		sr := staleRound{eventID: resp.Header.Get("X-Wrongendpoint-Event-Id")}
		if !waitStage(1, 15*time.Second) {
			sr.note = "attempt 1 did not reach the destination"
			return sr
		}
		wa.signal(syscall.SIGSTOP)         // frozen with attempt 1 in flight
		time.Sleep(600 * time.Millisecond) // the destination answers 200 after 300 ms
		var deliveryID string
		if err := db.QueryRow(ctx, `SELECT id::text FROM deliveries WHERE event_id = $1`, sr.eventID).Scan(&deliveryID); err != nil {
			sr.note = "the delivery was not found: " + err.Error()
			return sr
		}
		if err := a.call("POST", "/deliveries/"+deliveryID+"/cancel", nil, nil); err != nil {
			sr.note = "cancel: " + err.Error()
			return sr
		}
		if err := a.call("POST", "/deliveries/"+deliveryID+"/retry", nil, nil); err != nil {
			sr.note = "retry: " + err.Error()
			return sr
		}
		wb.signal(syscall.SIGCONT)
		if !waitStage(2, 30*time.Second) {
			sr.note = "the second worker did not send attempt 2"
			return sr
		}
		wa.signal(syscall.SIGCONT) // reads the 200 of attempt 1 while attempt 2 is in flight
		fmt.Printf("  late-success round %d: worker-1 resumed while attempt 2 was in flight\n", round+1)
		time.Sleep(4 * time.Second) // attempt 2 fails after 1.5 s; room for a wrong attempt 3
		return sr
	}
	var lateRounds []staleRound
	for round := 0; round < *staleRoundsFlag; round++ {
		lateRounds = append(lateRounds, lateSuccess(round))
	}
	for _, p := range procs[1:] {
		p.signal(syscall.SIGCONT)
	}
	time.Sleep(time.Second)

	// ---------------------------------------------------------------- verify
	type delivery struct {
		id, eventID, status string
		attempts, max       int
	}
	stored := map[int][]string{} // n -> event ids
	eventN := map[string]int{}
	rows, err := db.Query(ctx, `SELECT id::text, (convert_from(body, 'UTF8')::jsonb->>'n')::int FROM events WHERE convert_from(body, 'UTF8')::jsonb ? 'n'`)
	must(err)
	for rows.Next() {
		var id string
		var n int
		must(rows.Scan(&id, &n))
		stored[n] = append(stored[n], id)
		eventN[id] = n
	}
	must(rows.Err())
	deliveries := map[string]*delivery{}
	perEvent := map[string]int{}
	rows, err = db.Query(ctx, `SELECT d.id::text, d.event_id::text, d.status, d.attempt_count, d.max_attempts FROM deliveries d
		JOIN events e ON e.id = d.event_id WHERE convert_from(e.body, 'UTF8')::jsonb ? 'n'`)
	must(err)
	for rows.Next() {
		d := &delivery{}
		must(rows.Scan(&d.id, &d.eventID, &d.status, &d.attempts, &d.max))
		deliveries[d.id] = d
		perEvent[d.eventID]++
		rep.Deliveries[d.status]++
	}
	must(rows.Err())
	attemptRows := map[string]map[int]string{} // delivery -> attempt -> status
	rows, err = db.Query(ctx, `SELECT delivery_id::text, attempt, status FROM delivery_attempts`)
	must(err)
	for rows.Next() {
		var id, status string
		var n int
		must(rows.Scan(&id, &n, &status))
		if _, ok := deliveries[id]; !ok {
			continue // probe events
		}
		if attemptRows[id] == nil {
			attemptRows[id] = map[int]string{}
		}
		attemptRows[id][n] = status
		rep.Attempts[status]++
	}
	must(rows.Err())

	total := int(sent.Load())
	rep.Sent, rep.Acked, rep.NotAcked, rep.Stored = total, len(acked), total-len(acked), len(eventN)
	rep.SinkReqs, rep.SinkFaults = sk.requests.Load(), sk.faults
	for _, p := range procs {
		rep.Restarts[p.name] = int(p.starts.Load())
	}

	var checks []check
	add := func(id, statement string, checked int, bad []string) {
		c := check{ID: id, Statement: statement, Checked: checked, Violations: len(bad)}
		if len(bad) > 0 {
			sort.Strings(bad)
			c.Example = bad[0]
		}
		checks = append(checks, c)
	}
	var bad []string

	// I1: durability of acknowledged events.
	bad = nil
	for n, id := range acked {
		ids := stored[n]
		if len(ids) != 1 || ids[0] != id {
			bad = append(bad, fmt.Sprintf("n=%d acknowledged as %s, stored as %v", n, id, ids))
		}
	}
	add("I1", "Every acknowledged request is stored exactly once, under the event identifier that the acknowledgement named. This includes requests acknowledged just before PostgreSQL or the API process was killed.", len(acked), bad)

	// I2: nothing is stored that was not sent, and nothing is stored twice.
	bad = nil
	for n, ids := range stored {
		if n < 0 || n >= total || len(ids) != 1 {
			bad = append(bad, fmt.Sprintf("n=%d stored as %v (sent %d requests)", n, ids, total))
		}
		if _, ok := acked[n]; !ok {
			rep.StoredNoAck++
		}
	}
	add("I2", "Every stored event belongs to exactly one request that was sent. No request is stored twice.", len(stored), bad)

	// I3: the event and its delivery are created atomically.
	bad = nil
	for id, n := range eventN {
		if perEvent[id] != 1 {
			bad = append(bad, fmt.Sprintf("event %s (n=%d) has %d deliveries", id, n, perEvent[id]))
		}
	}
	add("I3", "Every stored event has exactly one delivery for the one matching route. An event without its delivery does not exist, also when the process died right after the commit.", len(eventN), bad)

	// I4: every delivery reaches a final state.
	bad = nil
	for _, d := range deliveries {
		if d.status != "succeeded" && d.status != "dead" {
			bad = append(bad, fmt.Sprintf("delivery %s is %s after %d attempts", d.id, d.status, d.attempts))
		}
	}
	if !settled {
		bad = append(bad, "the queue did not drain within 4 minutes after the faults stopped")
	}
	add("I4", "After the faults stop, every delivery reaches a final state (succeeded or dead) without any manual step. No delivery is stuck in pending or running.", len(deliveries), bad)

	// I5: a delivery is reported as succeeded only if the destination really accepted it.
	bad = nil
	sk.mu.Lock()
	accepted := map[string]int{}
	for id, list := range sk.byID {
		for _, s := range list {
			if s.Accepted {
				accepted[id]++
			}
		}
	}
	n := 0
	for _, d := range deliveries {
		if d.status != "succeeded" {
			continue
		}
		n++
		if accepted[d.id] == 0 {
			bad = append(bad, fmt.Sprintf("delivery %s is succeeded but the destination never accepted it", d.id))
		}
	}
	add("I5", "At-least-once: every delivery with the status succeeded was accepted by the destination at least once, according to the destination's own record.", n, bad)

	// I6: nothing is given up early.
	bad, n = nil, 0
	for _, d := range deliveries {
		if d.status != "dead" {
			continue
		}
		n++
		if d.attempts < d.max {
			bad = append(bad, fmt.Sprintf("delivery %s is dead after %d of %d attempts", d.id, d.attempts, d.max))
		}
		if accepted[d.id] > 0 {
			rep.DeadButSeen++
		}
	}
	add("I6", fmt.Sprintf("A delivery is dead-lettered only after it used its complete budget of %d attempts. No delivery is dropped early.", maxAttempts), n, bad)

	// I12: the attempt budget is never exceeded.
	bad = nil
	for _, d := range deliveries {
		if d.attempts > d.max || d.attempts < 1 {
			bad = append(bad, fmt.Sprintf("delivery %s (%s) has %d attempts with a budget of %d", d.id, d.status, d.attempts, d.max))
		}
	}
	add("I12", "No delivery has more attempts than its budget allows, also when stale workers report late.", len(deliveries), bad)

	// I7: every request at the destination belongs to a recorded attempt.
	bad, n = nil, 0
	for id, list := range sk.byID {
		d := deliveries[id]
		if d == nil {
			continue // probe events
		}
		for _, s := range list {
			n++
			if s.Attempt < 1 || s.Attempt > d.attempts || attemptRows[id][s.Attempt] == "" {
				bad = append(bad, fmt.Sprintf("delivery %s: the destination saw attempt %d, the database has %d attempts", id, s.Attempt, d.attempts))
			}
		}
	}
	add("I7", "Every request that the destination received belongs to an attempt that the database recorded. There are no unaccounted requests.", n, bad)

	// I8: one attempt is one request.
	bad, n = nil, 0
	for id, list := range sk.byID {
		if deliveries[id] == nil {
			continue
		}
		count := map[int]int{}
		for _, s := range list {
			count[s.Attempt]++
		}
		for att, c := range count {
			n++
			if c > 1 {
				bad = append(bad, fmt.Sprintf("delivery %s attempt %d was sent %d times", id, att, c))
			}
		}
		if accepted[id] > 1 {
			rep.Duplicates++
		}
		rep.MaxAccepted = max(rep.MaxAccepted, accepted[id])
	}
	add("I8", "No attempt is sent twice. Two workers never send the same attempt of the same delivery, also not after a worker was frozen for longer than its lease.", n, bad)
	sk.mu.Unlock()

	// I13: attempts of one delivery do not overlap inside the timeout.
	bad, n = nil, 0
	sk.mu.Lock()
	for id, list := range sk.byID {
		if deliveries[id] == nil || len(list) < 2 {
			continue
		}
		sorted := append([]seen(nil), list...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].Arrived.Before(sorted[j].Arrived) })
		for i := 1; i < len(sorted); i++ {
			n++
			prev, cur := sorted[i-1], sorted[i]
			// The sender of the previous attempt knows an outcome when the destination has
			// finished, or when its own timeout has passed, whichever is first. Before that
			// moment only the lease holder may act, and the lease is longer than the timeout.
			release := prev.Done
			if limit := prev.Arrived.Add(destTimeout); limit.Before(release) {
				release = limit
			}
			if cur.Arrived.Before(release.Add(-20 * time.Millisecond)) {
				bad = append(bad, fmt.Sprintf("delivery %s: attempt %d arrived %d ms after attempt %d (%s), which was still in flight",
					id, cur.Attempt, cur.Arrived.Sub(prev.Arrived).Milliseconds(), prev.Attempt, prev.Fault))
			}
		}
	}
	sk.mu.Unlock()
	add("I13", "Mutual exclusion: a new attempt of a delivery never reaches the destination while the previous attempt is still in flight inside its timeout (the scenarios with an operator retry are excluded: a retry starts a new attempt on purpose).", n, bad)

	// I9: the attempt history is complete and closed.
	bad = nil
	for id, d := range deliveries {
		for i := 1; i <= d.attempts; i++ {
			switch attemptRows[id][i] {
			case "":
				bad = append(bad, fmt.Sprintf("delivery %s has no row for attempt %d of %d", id, i, d.attempts))
			case "running":
				bad = append(bad, fmt.Sprintf("delivery %s (%s) still has attempt %d marked running", id, d.status, i))
			}
		}
		if len(attemptRows[id]) != d.attempts {
			bad = append(bad, fmt.Sprintf("delivery %s has %d attempt rows for %d attempts", id, len(attemptRows[id]), d.attempts))
		}
	}
	add("I9", "The attempt history of every delivery is complete (attempts 1 to n, no gap) and closed (no attempt is left marked running).", len(deliveries), bad)

	// I10: every duplicate is explained by a lost outcome.
	bad, n = nil, 0
	sk.mu.Lock()
	for id, list := range sk.byID {
		d := deliveries[id]
		if d == nil || accepted[id] < 2 {
			continue
		}
		n++
		if accepted[id] > d.attempts || len(list) > d.attempts {
			bad = append(bad, fmt.Sprintf("delivery %s was received %d times and accepted %d times in %d attempts", id, len(list), accepted[id], d.attempts))
		}
	}
	sk.mu.Unlock()
	add("I10", "Duplicates stay inside the at-least-once bound: a delivery is never accepted more often than it has recorded attempts.", n, bad)

	// I14: the directed stale-worker scenario.
	bad = nil
	for i, sr := range staleRounds {
		if sr.note != "" {
			bad = append(bad, fmt.Sprintf("round %d could not be set up: %s", i+1, sr.note))
			continue
		}
		var id, status string
		var attempts int
		var rowsStatus []string
		if err := db.QueryRow(ctx, `SELECT d.id::text, d.status, d.attempt_count,
			ARRAY(SELECT a.status FROM delivery_attempts a WHERE a.delivery_id = d.id ORDER BY a.attempt)
			FROM deliveries d WHERE d.event_id = $1`, sr.eventID).Scan(&id, &status, &attempts, &rowsStatus); err != nil {
			bad = append(bad, fmt.Sprintf("round %d: %v", i+1, err))
			continue
		}
		sk.mu.Lock()
		var got []string
		for _, s := range sk.byID[id] {
			got = append(got, fmt.Sprintf("%d:%s", s.Attempt, s.Fault))
		}
		sk.mu.Unlock()
		sort.Strings(got)
		want := "1:scripted_500 2:scripted_ok_slow"
		if status != "succeeded" || attempts != 2 || strings.Join(got, " ") != want || len(rowsStatus) != 2 || rowsStatus[1] != "succeeded" || rowsStatus[0] == "running" {
			bad = append(bad, fmt.Sprintf("round %d: delivery %s is %s after %d attempts, attempt rows %v, the destination saw [%s], expected [%s]",
				i+1, id, status, attempts, rowsStatus, strings.Join(got, " "), want))
		}
	}
	add("I14", "Fencing: a worker that was frozen with an attempt in flight wakes up and reports its old failure while another worker has a newer attempt in flight. The report does not requeue the delivery: the destination sees exactly attempts 1 and 2, and the delivery succeeds with 2 attempts.", len(staleRounds), bad)

	// I15: the directed late-success scenario.
	bad = nil
	for i, sr := range lateRounds {
		if sr.note != "" {
			bad = append(bad, fmt.Sprintf("late-success round %d could not be set up: %s", i+1, sr.note))
			continue
		}
		var id, status string
		var attempts int
		var rowsStatus []string
		if err := db.QueryRow(ctx, `SELECT d.id::text, d.status, d.attempt_count,
			ARRAY(SELECT a.status FROM delivery_attempts a WHERE a.delivery_id = d.id ORDER BY a.attempt)
			FROM deliveries d WHERE d.event_id = $1`, sr.eventID).Scan(&id, &status, &attempts, &rowsStatus); err != nil {
			bad = append(bad, fmt.Sprintf("late-success round %d: %v", i+1, err))
			continue
		}
		sk.mu.Lock()
		var got []string
		for _, s := range sk.byID[id] {
			got = append(got, fmt.Sprintf("%d:%s", s.Attempt, s.Fault))
		}
		sk.mu.Unlock()
		sort.Strings(got)
		want := "1:scripted_ok 2:scripted_500_slow"
		if status != "succeeded" || attempts != 2 || strings.Join(got, " ") != want || strings.Join(rowsStatus, " ") != "succeeded failed" {
			bad = append(bad, fmt.Sprintf("late-success round %d: delivery %s is %s after %d attempts, attempt rows %v, the destination saw [%s], expected [%s]",
				i+1, id, status, attempts, rowsStatus, strings.Join(got, " "), want))
		}
	}
	add("I15", "Late success: the destination accepted attempt 1, its worker was frozen, an operator cancelled and retried the delivery, and the worker reported the success while attempt 2 was in flight. Attempt 2 then failed. The delivery is succeeded after 2 attempts and no third attempt is sent.", len(lateRounds), bad)

	// I11: the system recovers by itself.
	bad = nil
	if probeOK != probes {
		bad = append(bad, rep.Recovery)
	}
	add("I11", "After all faults, new events are accepted and delivered without a restart or any other manual step.", probes, bad)

	rep.Checks = checks
	rep.Pass = true
	for _, c := range checks {
		if c.Violations > 0 {
			rep.Pass = false
		}
	}

	// ---------------------------------------------------------------- output
	raw, _ := json.MarshalIndent(rep, "", "  ")
	must(os.WriteFile(filepath.Join(*out, "chaos-latest.json"), append(raw, '\n'), 0o644))
	var md strings.Builder
	verdict := "PASS"
	if !rep.Pass {
		verdict = "FAIL"
	}
	fmt.Fprintf(&md, "# Failure test results\n\nGenerated by `make chaos` (`bench/cmd/chaos`) on %s. Result: **%s**.\n\n", rep.Date, verdict)
	fmt.Fprintf(&md, "Method and invariants: [docs/failure-testing.md](../../docs/failure-testing.md).\n\n")
	fmt.Fprintf(&md, "- Seed of the fault schedule: `%d`\n- Load: %s at %d events per second\n- Processes: 1 API process, %d worker processes, PostgreSQL %s\n- Delivery lease: %s. A frozen worker is frozen for 4 s.\n\n",
		rep.Seed, rep.Duration, *rate, rep.Workers, rep.Postgres, destTimeout+time.Second)
	md.WriteString("## Faults injected\n\n| Fault | Count |\n|---|---:|\n")
	kinds := map[string]int{}
	for name, c := range rep.Faults {
		switch {
		case strings.HasPrefix(name, "SIGKILL worker"):
			kinds["SIGKILL of a worker process"] += c
		case strings.HasPrefix(name, "SIGSTOP"):
			kinds["SIGSTOP of a worker process for 4 s, then SIGCONT"] += c
		case name == "SIGKILL api":
			kinds["SIGKILL of the API process"] += c
		default:
			kinds["SIGKILL of PostgreSQL"] += c
		}
	}
	for _, k := range sortedKeys(kinds) {
		fmt.Fprintf(&md, "| %s | %d |\n", k, kinds[k])
	}
	md.WriteString("\nDestination behaviour (chosen at random for each request while faults were active):\n\n| Behaviour | Requests |\n|---|---:|\n")
	for _, k := range sortedKeys(rep.SinkFaults) {
		fmt.Fprintf(&md, "| `%s` | %d |\n", k, rep.SinkFaults[k])
	}
	md.WriteString("\n## What happened\n\n| Measure | Value |\n|---|---:|\n")
	fmt.Fprintf(&md, "| Requests sent | %d |\n| Acknowledged with 2xx | %d |\n| Not acknowledged (error, timeout or 503 during an outage) | %d |\n", rep.Sent, rep.Acked, rep.NotAcked)
	fmt.Fprintf(&md, "| Events stored | %d |\n| Stored although the sender got no acknowledgement | %d |\n", rep.Stored, rep.StoredNoAck)
	for _, k := range sortedKeys(rep.Deliveries) {
		fmt.Fprintf(&md, "| Deliveries with final status `%s` | %d |\n", k, rep.Deliveries[k])
	}
	for _, k := range sortedKeys(rep.Attempts) {
		fmt.Fprintf(&md, "| Attempts with final status `%s` | %d |\n", k, rep.Attempts[k])
	}
	fmt.Fprintf(&md, "| Requests received by the destination | %d |\n| Deliveries that the destination accepted more than once | %d |\n| Most acceptances of one delivery | %d |\n", rep.SinkReqs, rep.Duplicates, rep.MaxAccepted)
	fmt.Fprintf(&md, "| Dead deliveries that the destination had accepted without the sender learning it | %d |\n| Time to drain the queue after the faults stopped | %.1f s |\n", rep.DeadButSeen, rep.SettleSecs)
	for _, k := range sortedKeys(rep.Restarts) {
		fmt.Fprintf(&md, "| Starts of process `%s` | %d |\n", k, rep.Restarts[k])
	}
	fmt.Fprintf(&md, "| Recovery probe | %s |\n", rep.Recovery)
	md.WriteString("\n## Invariants\n\n| | Invariant | Checked | Violations |\n|---|---|---:|---:|\n")
	for _, c := range rep.Checks {
		fmt.Fprintf(&md, "| %s | %s | %d | %d |\n", c.ID, c.Statement, c.Checked, c.Violations)
	}
	for _, c := range rep.Checks {
		if c.Violations > 0 {
			fmt.Fprintf(&md, "\nFirst violation of %s: `%s`\n", c.ID, c.Example)
		}
	}
	md.WriteString("\nDuplicates and events stored without an acknowledgement are expected. They are the visible cost of at-least-once delivery: when an answer is lost, the only safe action is to try again.\n")
	must(os.WriteFile(filepath.Join(*out, "CHAOS.md"), []byte(md.String()), 0o644))

	fmt.Printf("\nsent %d, acknowledged %d, stored %d, deliveries %v, destination requests %d, duplicates %d\n", rep.Sent, rep.Acked, rep.Stored, rep.Deliveries, rep.SinkReqs, rep.Duplicates)
	for _, c := range rep.Checks {
		mark := "ok  "
		if c.Violations > 0 {
			mark = "FAIL"
		}
		fmt.Printf("%s %-3s checked %6d  violations %d  %s\n", mark, c.ID, c.Checked, c.Violations, c.Example)
	}
	fmt.Println("wrote", filepath.Join(*out, "CHAOS.md"), "-", verdict)
	if rep.Pass {
		// Free the disk space. After a failure the database is kept for diagnosis.
		for _, p := range procs {
			p.stop()
		}
		time.Sleep(2500 * time.Millisecond)
		db.Close(ctx)
		if c, err := pgx.Connect(ctx, *admin); err == nil {
			c.Exec(ctx, "DROP DATABASE IF EXISTS we_chaos WITH (FORCE)") //nolint:errcheck
			c.Close(ctx)
		}
	}
	if !rep.Pass {
		// Keep the server log for diagnosis.
		keep := filepath.Join(os.TempDir(), "we-chaos-failed.log")
		if data, err := os.ReadFile(logf.Name()); err == nil {
			os.WriteFile(keep, data, 0o644) //nolint:errcheck
			fmt.Println("server log:", keep)
		}
		for _, p := range procs {
			p.stop()
		}
		os.Exit(1)
	}
}

var start = time.Now()

// checkContainerServes makes sure that the container to kill is the PostgreSQL server of
// the test. Without this check, a database URL that points elsewhere would make the tool
// kill an unrelated container and report PostgreSQL faults that the system under test
// never saw.
func checkContainerServes(container, dbURL string) error {
	u, err := url.Parse(dbURL)
	if err != nil {
		return fmt.Errorf("parse database URL: %w", err)
	}
	out, err := exec.Command("docker", "port", container, "5432/tcp").Output()
	if err != nil {
		return fmt.Errorf("docker port %s: %w (is the container running? use -pg-container= to disable the PostgreSQL fault)", container, err)
	}
	port := u.Port()
	if port == "" {
		port = "5432"
	}
	host := u.Hostname()
	for _, line := range strings.Fields(string(out)) {
		h, p, err := net.SplitHostPort(line)
		if err != nil || p != port {
			continue
		}
		if h == host || h == "0.0.0.0" || h == "::" || (host == "localhost" && (h == "127.0.0.1" || h == "::1")) {
			return nil
		}
	}
	return fmt.Errorf("container %s publishes %q, but the database URL uses %s:%s; refusing to kill a container that does not serve the test database",
		container, strings.TrimSpace(string(out)), host, port)
}

func sortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
