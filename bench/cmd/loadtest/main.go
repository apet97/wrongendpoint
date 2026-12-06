//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/apet97/wrongendpoint/internal/testutil/fixture"
	"github.com/jackc/pgx/v5"
)

type scenario struct {
	Name        string  `json:"name"`
	Requests    int     `json:"requests"`
	Concurrency int     `json:"concurrency"`
	BodyBytes   int     `json:"body_bytes"`
	Seconds     float64 `json:"seconds"`
	PerSecond   float64 `json:"requests_per_second"`
	Errors      int64   `json:"errors"`
	P50Ms       float64 `json:"p50_ms"`
	P95Ms       float64 `json:"p95_ms"`
	P99Ms       float64 `json:"p99_ms"`
	MaxMs       float64 `json:"max_ms"`
	PeakRSSMiB  float64 `json:"server_peak_rss_mib"`
	CPUSeconds  float64 `json:"server_cpu_seconds"`
	Note        string  `json:"note,omitempty"`
}

type report struct {
	Date        string     `json:"date"`
	Machine     string     `json:"machine"`
	GoVersion   string     `json:"go_version"`
	Postgres    string     `json:"postgres"`
	DBMaxConns  int        `json:"db_max_conns"`
	IdleRSSMiB  float64    `json:"idle_rss_mib"`
	Scenarios   []scenario `json:"scenarios"`
	DBSizeMiB   float64    `json:"database_size_mib_after"`
	EventsTotal int64      `json:"events_stored"`
}

type fixtureFailure struct{ err error }

func must(err error) {
	if err != nil {
		panic(fixtureFailure{err})
	}
}

func procStats(pid int) (rssMiB, cpuSec float64) {
	out, err := exec.Command("ps", "-o", "rss=,time=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, 0
	}
	fields := strings.Fields(string(out))
	if len(fields) < 2 {
		return 0, 0
	}
	kb, _ := strconv.ParseFloat(fields[0], 64)
	parts := strings.Split(strings.ReplaceAll(fields[1], "-", ":"), ":")
	var secs float64
	for _, p := range parts {
		v, _ := strconv.ParseFloat(p, 64)
		secs = secs*60 + v
	}
	return kb / 1024, secs
}

type sampler struct {
	pid  int
	peak atomic.Uint64
	stop chan struct{}
}

func startSampler(pid int) *sampler {
	s := &sampler{pid: pid, stop: make(chan struct{})}
	s.sample()
	go func() {
		t := time.NewTicker(200 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-t.C:
				s.sample()
			}
		}
	}()
	return s
}

func (s *sampler) sample() {
	rss, _ := procStats(s.pid)
	kb := uint64(rss * 1024)
	for {
		cur := s.peak.Load()
		if kb <= cur || s.peak.CompareAndSwap(cur, kb) {
			break
		}
	}
}

func (s *sampler) done() float64 { s.sample(); close(s.stop); return float64(s.peak.Load()) / 1024 }

func percentile(sorted []time.Duration, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	i := int(float64(len(sorted)-1) * p)
	return float64(sorted[i].Microseconds()) / 1000
}

func drive(name string, n, concurrency int, pid int, do func(i int) error) scenario {
	lat := make([]time.Duration, n)
	var errs atomic.Int64
	var next atomic.Int64
	_, cpu0 := procStats(pid)
	smp := startSampler(pid)
	start := time.Now()
	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				t := time.Now()
				if err := do(i); err != nil {
					errs.Add(1)
				}
				lat[i] = time.Since(t)
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)
	peak := smp.done()
	_, cpu1 := procStats(pid)
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	return scenario{Name: name, Requests: n, Concurrency: concurrency, Seconds: elapsed.Seconds(), PerSecond: float64(n) / elapsed.Seconds(),
		Errors: errs.Load(), P50Ms: percentile(lat, 0.50), P95Ms: percentile(lat, 0.95), P99Ms: percentile(lat, 0.99), MaxMs: percentile(lat, 1), PeakRSSMiB: peak, CPUSeconds: cpu1 - cpu0}
}

type api struct {
	base string
	ws   string
	http *http.Client
}

func (a *api) call(method, path string, body any, out any) error {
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
		return fmt.Errorf("%s %s: HTTP %d", method, path, resp.StatusCode)
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func main() {
	defer func() {
		if v := recover(); v != nil {
			if failure, ok := v.(fixtureFailure); ok {
				fmt.Fprintln(os.Stderr, "loadtest:", failure.err)
				os.Exit(1)
			}
			panic(v)
		}
	}()
	run()
}

func run() {
	out := flag.String("out", os.Getenv("WE_FIXTURE_OUTPUT_DIR"), "directory for the report")
	bin := flag.String("bin", "bin/wrongendpoint-server", "server binary")
	database := flag.String("db", "", "allocated fixture database URL")
	events := flag.Int("events", 6000, "requests per ingestion scenario")
	conc := flag.Int("concurrency", 32, "concurrent senders")
	dbConns := flag.Int("db-conns", 20, "server database pool size")
	sealedBenchmark := flag.Bool("sealed", false, "compare clear and sealed 1 KiB event capture after the read scenarios")
	preload := flag.Int("preload", 0, "extra 1 KiB events to store before the read scenarios, to measure reads on a large table")
	regularSearch := flag.Bool("regular-search-fixture", false, "check the exact 21,520-event default benchmark fixture instead of requiring a million events")
	searchOnly := flag.String("search-only", "", "reuse the allocated database; measure all, rare, mid, or common search")
	flag.Parse()
	if *database == "" {
		*database = os.Getenv("WE_TEST_DATABASE_URL")
	}

	ctx := context.Background()

	must(fixture.Output(*out))
	uri, err := fixture.URL(*database)
	must(err)
	*database = uri.String()
	listener, addr, err := fixture.ListenerFile(os.Getenv("WE_FIXTURE_API_PORT"))
	must(err)
	defer listener.Close()
	sinkAddr, err := fixture.Port(os.Getenv("WE_FIXTURE_SINK_PORT"))
	must(err)
	sinkListener, err := net.Listen("tcp", sinkAddr)
	must(err)
	defer sinkListener.Close()
	if addr == sinkAddr {
		must(fmt.Errorf("API and receiver require separate ports"))
	}
	dbURL := *database
	conn, err := fixture.Open(ctx, dbURL, *searchOnly == "")
	must(err)
	var pgVersion string
	must(conn.QueryRow(ctx, "SHOW server_version").Scan(&pgVersion))
	conn.Close(ctx)
	base := "http://" + addr

	server := exec.Command(*bin, "serve", "-listen-fd=3")
	server.ExtraFiles = []*os.File{listener}
	server.Env = append(os.Environ(), "WE_DATABASE_URL="+dbURL, "WE_LISTEN_ADDR="+addr, "WE_BASE_URL="+base, "WE_INGEST_BASE_URL="+base,
		"WE_SECRET_KEY=YmVuY2gtb25seS1rZXktbm90LWZvci1wcm9kLTAwMDE=", "WE_SETUP_TOKEN=bench", "WE_OUTBOUND_MODE=trusted", "WE_LOG_LEVEL=error",
		"WE_DEFAULT_INGEST_RATE_PER_SEC=100000", "WE_DB_MAX_CONNS="+strconv.Itoa(*dbConns), "WE_WORKER_CONCURRENCY=64", "WE_WORKER_POLL_INTERVAL_MS=100",
		"WE_DEFAULT_MAX_EVENTS=100000000", "WE_API_RATE_PER_SEC=100000", "GOMAXPROCS="+envOr("BENCH_GOMAXPROCS", "0"))

	must(server.Start())
	stopServer := sync.OnceFunc(func() {
		server.Process.Signal(syscall.SIGTERM) //nolint:errcheck
		server.Wait()                          //nolint:errcheck
	})
	defer stopServer()
	readyClient := &http.Client{Timeout: 250 * time.Millisecond}
	for i := 0; ; i++ {
		resp, err := readyClient.Get(base + "/readyz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		if i > 100 {
			must(fmt.Errorf("server did not start"))
		}
		time.Sleep(100 * time.Millisecond)
	}
	pid := server.Process.Pid

	jar, _ := cookiejar.New(nil)
	a := &api{base: base, http: &http.Client{Jar: jar, Timeout: 30 * time.Second}}
	var me struct {
		Workspaces []struct{ ID string } `json:"workspaces"`
	}
	if *searchOnly != "" {
		err := a.call("POST", "/auth/login", map[string]string{"email": "bench@example.com", "password": "benchmark password"}, &me)
		if err == nil {
			if len(me.Workspaces) != 1 {
				err = fmt.Errorf("expected one benchmark workspace, found %d", len(me.Workspaces))
			} else {
				a.ws = me.Workspaces[0].ID
				err = searchBench(ctx, a, dbURL, pid, *out, *searchOnly, *regularSearch)
			}
		}
		stopServer()
		must(err)
		return
	}
	must(a.call("POST", "/auth/setup", map[string]any{"setup_token": "bench", "email": "bench@example.com", "name": "Bench", "password": "benchmark password"}, &me))
	a.ws = me.Workspaces[0].ID
	must(a.call("PATCH", "/workspace", map[string]any{"ingest_rate_per_sec": 100000, "max_storage_bytes": 50 << 30, "max_body_bytes": 4 << 20}, nil))

	time.Sleep(3 * time.Second)
	idle, _ := procStats(pid)

	transport := &http.Transport{MaxIdleConns: 512, MaxIdleConnsPerHost: 512, MaxConnsPerHost: 0}
	sender := &http.Client{Transport: transport, Timeout: 60 * time.Second}
	post := func(url string, body []byte, headers map[string]string) error {
		req, _ := http.NewRequest("POST", url, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := sender.Do(req)
		if err != nil {
			return err
		}
		io.Copy(io.Discard, resp.Body) //nolint:errcheck
		resp.Body.Close()
		if resp.StatusCode != 200 {
			return fmt.Errorf("status %d", resp.StatusCode)
		}
		return nil
	}
	payload := func(size int) []byte {
		filler := strings.Repeat("x", max(0, size-120))
		return []byte(fmt.Sprintf(`{"id":"evt_bench","type":"payment_intent.succeeded","amount":4250,"currency":"eur","customer":{"email":"buyer@example.com"},"pad":"%s"}`, filler))
	}
	newEndpoint := func(body map[string]any) (id, url string) {
		var ep struct{ ID, URL string }
		must(a.call("POST", "/endpoints", body, &ep))
		return ep.ID, ep.URL
	}
	rep := report{Date: time.Now().UTC().Format(time.RFC3339), GoVersion: runtime.Version(), Postgres: pgVersion, DBMaxConns: *dbConns, IdleRSSMiB: idle,
		Machine: fmt.Sprintf("%s/%s, %d logical CPUs (load generator, server and PostgreSQL share this machine)", runtime.GOOS, runtime.GOARCH, runtime.NumCPU())}
	run := func(sc scenario, body int, note string) {
		sc.BodyBytes, sc.Note = body, note
		rep.Scenarios = append(rep.Scenarios, sc)
		fmt.Printf("%-44s %8.0f req/s  p50 %6.2f ms  p99 %7.2f ms  errors %d  peak RSS %.0f MiB\n", sc.Name, sc.PerSecond, sc.P50Ms, sc.P99Ms, sc.Errors, sc.PeakRSSMiB)
	}

	_, plain := newEndpoint(map[string]any{"name": "plain"})
	small := payload(1024)
	run(drive("ingest 1 KiB, no verification, no routes", *events, *conc, pid, func(int) error { return post(plain, small, nil) }), len(small), "each request is acknowledged after the event row is committed")

	_, signed := newEndpoint(map[string]any{"name": "signed", "verification": map[string]any{"provider": "github"}, "secret": "bench-secret"})
	sigOut, err := exec.Command("sh", "-c", fmt.Sprintf("printf '%%s' '%s' | openssl dgst -sha256 -hmac bench-secret | awk '{print $NF}'", string(small))).Output()
	must(err)
	sig := map[string]string{"X-Hub-Signature-256": "sha256=" + strings.TrimSpace(string(sigOut))}
	run(drive("ingest 1 KiB, GitHub signature verified", *events, *conc, pid, func(int) error { return post(signed, small, sig) }), len(small), "HMAC-SHA256 verification on every request")

	big := payload(64 << 10)
	run(drive("ingest 64 KiB", *events/4, *conc, pid, func(int) error { return post(plain, big, nil) }), len(big), "")

	var delivered atomic.Int64
	sink := &httptest.Server{Listener: sinkListener, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) //nolint:errcheck
		delivered.Add(1)
		w.WriteHeader(200)
	})}}
	sink.Start()
	defer sink.Close()
	routedID, routed := newEndpoint(map[string]any{"name": "routed"})
	var dest struct{ ID string }
	must(a.call("POST", "/destinations", map[string]any{"name": "sink", "url": sink.URL, "max_concurrency": 64}, &dest))
	must(a.call("POST", "/routes", map[string]any{"endpoint_id": routedID, "name": "all", "destination_ids": []string{dest.ID},
		"filter": map[string]any{"expression": `body.type == "payment_intent.succeeded" && body.amount > 1000`}}, nil))
	n := *events / 2
	start := time.Now()
	sc := drive("ingest 1 KiB with CEL filter and 1 delivery", n, *conc, pid, func(int) error { return post(routed, small, nil) })
	run(sc, len(small), "event and delivery rows are committed in one transaction")
	smp := startSampler(pid)
	_, cpu0 := procStats(pid)
	for delivered.Load() < int64(n) && time.Since(start) < 10*time.Minute {
		time.Sleep(50 * time.Millisecond)
	}
	total := time.Since(start)
	_, cpu1 := procStats(pid)
	run(scenario{Name: "end-to-end delivery (ingest to destination)", Requests: n, Concurrency: 64, Seconds: total.Seconds(), PerSecond: float64(delivered.Load()) / total.Seconds(),
		Errors: int64(n) - delivered.Load(), PeakRSSMiB: smp.done(), CPUSeconds: cpu1 - cpu0}, len(small), "time from the first request until the last delivery reached the destination; destination concurrency 64, one worker process")

	mid := []byte(`{"id":"evt_mid","type":"invoice.created","note":"midterm-4b1e"}`)
	midOrSmall := func(i int) []byte {
		if i%50 == 0 {
			return mid
		}
		return small
	}
	if *preload > 0 {
		run(drive(fmt.Sprintf("ingest 1 KiB, sustained for %d events", *preload), *preload, *conc, pid, func(i int) error { return post(plain, midOrSmall(i), nil) }), len(small),
			"the same request as the first scenario, sent until the table has the stated size; every 50th event carries the search term of the 2 % scenario")
	}

	run(drive("API list events (100 per page)", 2000, 16, pid, func(int) error { return a.call("GET", "/events?limit=100", nil, nil) }), 0, "authenticated session, workspace-scoped query")
	rare := []byte(`{"id":"evt_rare","type":"invoice.paid","note":"needle-7f3a9c"}`)
	for i := 0; i < 20; i++ {
		must(post(plain, rare, nil))
	}
	for i := 0; i < 5000; i++ {
		must(post(plain, midOrSmall(i), nil))
	}
	conn, err = pgx.Connect(ctx, dbURL)
	must(err)
	_, err = conn.Exec(ctx, "ANALYZE events")
	must(err)
	conn.Close(ctx)
	run(drive("API search, term in 20 events", 400, 8, pid, func(int) error { return a.call("GET", "/events?limit=20&q=needle-7f3a9c", nil, nil) }), 0, "substring search answered from the trigram index; the benchmark runs `ANALYZE events` first, as autovacuum does shortly after a bulk load")
	run(drive("API search, term in 2 % of events", 200, 4, pid, func(int) error { return a.call("GET", "/events?limit=20&q=midterm-4b1e", nil, nil) }), 0, "every 50th of the newest 5000 events (and of the preloaded events) contains the term; measures the full-search branch when the probe cannot fill a page")
	run(drive("API search, common term", 100, 4, pid, func(int) error { return a.call("GET", "/events?limit=20&q=payment_intent", nil, nil) }), 0, "most events contain the term; a full probe page lets PostgreSQL skip the fallback")

	if *sealedBenchmark {
		for _, seal := range []bool{false, true} {
			must(a.call("PATCH", "/workspace", map[string]bool{"encrypt_events": seal}, nil))
			name := "paired 1 KiB clear capture"
			if seal {
				name = "paired 1 KiB sealed capture"
			}
			run(drive(name, *events, *conc, pid, func(int) error { return post(plain, small, nil) }), len(small), "same endpoint and payload, after read scenarios; clear first, then sealed")
		}
	}
	conn, err = pgx.Connect(ctx, dbURL)
	must(err)
	var size int64
	_ = conn.QueryRow(ctx, "SELECT pg_database_size(current_database())").Scan(&size)
	_ = conn.QueryRow(ctx, "SELECT count(*) FROM events").Scan(&rep.EventsTotal)
	conn.Close(ctx)
	rep.DBSizeMiB = float64(size) / (1 << 20)

	raw, _ := json.MarshalIndent(rep, "", "  ")
	must(fixture.WriteReport(*out, "latest.json", append(raw, '\n')))
	var md strings.Builder
	fmt.Fprintf(&md, "# Benchmark results\n\nGenerated by `make bench` (`bench/cmd/loadtest`) on %s. Every number below was measured in that run.\n\n", rep.Date)
	fmt.Fprintf(&md, "- Machine: %s\n- Go: %s, PostgreSQL: %s, server database pool: %d connections\n", rep.Machine, rep.GoVersion, rep.Postgres, rep.DBMaxConns)
	fmt.Fprintf(&md, "- Server resident memory when idle (after start and setup): **%.0f MiB**\n- Events stored at the end: %d; database size: %.0f MiB\n\n", rep.IdleRSSMiB, rep.EventsTotal, rep.DBSizeMiB)
	md.WriteString("| Scenario | Requests | Concurrency | Throughput | p50 | p95 | p99 | Errors | Server peak RSS | Server CPU |\n|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, s := range rep.Scenarios {
		lat := fmt.Sprintf("%.1f ms | %.1f ms | %.1f ms", s.P50Ms, s.P95Ms, s.P99Ms)
		if s.P50Ms == 0 && s.P99Ms == 0 {
			lat = "- | - | -"
		}
		fmt.Fprintf(&md, "| %s | %d | %d | %.0f/s | %s | %d | %.0f MiB | %.1f s |\n", s.Name, s.Requests, s.Concurrency, s.PerSecond, lat, s.Errors, s.PeakRSSMiB, s.CPUSeconds)
	}
	md.WriteString("\nNotes:\n\n")
	for _, s := range rep.Scenarios {
		if s.Note != "" {
			fmt.Fprintf(&md, "- **%s**: %s.\n", s.Name, s.Note)
		}
	}
	md.WriteString("- The load generator, the server and PostgreSQL run on the same machine and compete for CPU, so the figures describe this machine only. On macOS, PostgreSQL runs inside the Docker Desktop virtual machine, which adds I/O overhead. Run `make bench` on your own hardware.\n")
	md.WriteString("- Ingestion is synchronous and durable: PostgreSQL runs with `synchronous_commit=on` and a request is acknowledged only after its transaction commits.\n")
	must(fixture.WriteReport(*out, "RESULTS.md", []byte(md.String())))
	fmt.Println("wrote", filepath.Join(*out, "RESULTS.md"))
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
