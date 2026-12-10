package integration

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestM10MetricsWorkerProcess(t *testing.T) {
	url := os.Getenv("WE_M10_METRICS_PROCESS_URL")
	if url == "" {
		t.Skip("metrics worker subprocess only")
	}
	ctx, stop := signal.NotifyContext(t.Context(), syscall.SIGTERM)
	defer stop()
	testutil.Start(t, testutil.Options{DBURL: url, Quiet: true, Config: func(c *testutilConfig) { c.Role = "worker" },
		Engine: delivery.Config{WorkerID: os.Getenv("WE_M10_METRICS_PROCESS_ID"), Concurrency: 1}})
	fmt.Println("metrics worker started")
	<-ctx.Done()
}

func startM10MetricsWorker(t *testing.T, dbURL, id string) func() {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	cmd := exec.CommandContext(ctx, bin, "-test.run=^TestM10MetricsWorkerProcess$")
	cmd.Env = append(os.Environ(), "WE_M10_METRICS_PROCESS_URL="+dbURL, "WE_M10_METRICS_PROCESS_ID="+id)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	stop := sync.OnceFunc(func() {
		defer cancel()
		_ = cmd.Process.Signal(syscall.SIGTERM)
		if err := cmd.Wait(); err != nil {
			t.Errorf("metrics worker exit: %v", err)
		}
	})
	t.Cleanup(stop)
	in := bufio.NewScanner(pipe)
	if !in.Scan() || in.Text() != "metrics worker started" {
		t.Fatal("metrics worker did not start")
	}
	go func() { _, _ = io.Copy(io.Discard, pipe) }()
	return stop
}

func TestSplitRoleMetrics(t *testing.T) {
	const scrapeToken = "metrics-fixture-token"
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api"; c.MetricsToken = scrapeToken }})
	scrape := func(token string, want int) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.env.BaseURL+"/metrics", nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := f.c.HTTP.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want {
			t.Fatalf("scrape status %d: %v", resp.StatusCode, err)
		}
		return string(raw)
	}
	assert := func(s, name string, count int) {
		t.Helper()
		if !strings.Contains(s, fmt.Sprintf("\n%s %d\n", name, count)) {
			t.Fatalf("missing %s with count %d", name, count)
		}
	}
	scrape("", 401)
	start := scrape(scrapeToken, 200)
	assert(start, "wrongendpoint_cluster_delivery_attempt_duration_seconds_count", 0)
	assert(start, "wrongendpoint_queue_oldest_due_seconds", 0)
	sink := newSink(t)
	d := f.destination("metrics receiver", sink.URL, nil)
	ep, url := f.endpoint(nil)
	f.route(ep, []string{d}, nil)
	enql := func(n int) {
		t.Helper()
		for i := range n {
			if status, _ := send(t, url, fmt.Sprintf(`{"i":%d}`, i), nil); status != 200 {
				t.Fatalf("fixture capture %d", status)
			}
		}
	}
	release := make(chan struct{})
	sink.setHandler(func(n int, _ received) (int, string, time.Duration) {
		if n == 1 {
			select {
			case <-release:
			case <-time.After(8 * time.Second):
			}
		}
		return 204, "", 0
	})
	stopFirst := startM10MetricsWorker(t, f.env.DBURL, "metrics-first")
	enql(1)
	testutil.Eventually(t, 4*time.Second, "first worker starts wire attempt", func() bool { return sink.Count() == 1 })
	stopSecond := startM10MetricsWorker(t, f.env.DBURL, "metrics-second")
	enql(1)
	testutil.Eventually(t, 4*time.Second, "second worker sends while first is occupied", func() bool { return sink.Count() == 2 })
	close(release)
	wait := func(n int) { f.waitDeliveries("", "succeeded", n, 8*time.Second) }
	wait(2)
	stopFirst()
	enql(1)
	wait(3)
	stopThird := startM10MetricsWorker(t, f.env.DBURL, "metrics-replacement")
	stopSecond()
	enql(2)
	wait(5)
	stopThird()
	if sink.Count() != 5 || countRows(f, `SELECT count(DISTINCT worker_id) FROM delivery_attempts WHERE status='succeeded'`) != 3 {
		t.Fatal("expected a fixed delivery population from three detached worker incarnations")
	}
	end := scrape(scrapeToken, 200)
	prefix := "wrongendpoint_cluster_delivery_attempt"
	assert(end, prefix+`_outcomes_total{outcome="succeeded"}`, 5)
	assert(end, prefix+"_duration_seconds_count", 5)
	assert(end, prefix+`_duration_seconds_bucket{le="+Inf"}`, 5)
	assert(end, `wrongendpoint_queue_deliveries{state="running"}`, 0)
	if pg := countRows(f, `SELECT count(*) FROM delivery_attempts WHERE status='succeeded' AND duration_ms IS NOT NULL`); pg != 5 {
		t.Fatal("scrape and PostgreSQL interval have different populations")
	}
}

func TestSplitRoleMetricsWriteAmplification(t *testing.T) {
	f := automationAPI(t)
	d := f.destination("metric write receiver", newSink(t).URL, nil)
	ep, url := f.endpoint(nil)
	f.route(ep, []string{d}, nil)
	send(t, url, `{"metric":"write-cost"}`, nil)
	st := f.env.App.Store
	claims, err := st.ClaimForDestination(t.Context(), d, "measure-metric-write", 1, time.Minute)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim fixture attempt: %v", err)
	}
	var deltaWrites int
	err = st.Atomic(t.Context(), func(ctx context.Context) error {
		ok, err := st.CompleteAttempt(ctx, &claims[0], "measure-metric-write", store.AttemptOutcome{
			Status: "succeeded", NextStatus: "succeeded", Duration: 5 * time.Millisecond})
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("outcome did not apply")
		}
		return st.DB(ctx).QueryRow(ctx, `SELECT pg_stat_get_xact_tuples_inserted('delivery_metric_deltas'::regclass)
			+pg_stat_get_xact_tuples_updated('delivery_metric_deltas'::regclass)`).Scan(&deltaWrites)
	})
	if err != nil || deltaWrites != 2 {
		t.Fatalf("outcome metric row writes = %d, want 2: %v", deltaWrites, err)
	}
	t.Logf("sampled %d PostgreSQL counter row changes for one terminal outcome", deltaWrites)
}

func TestPerformanceMetricPopulations(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	r := api.PerformanceRun{}
	first, second, third := int64(2500), int64(1500), int64(9000)
	now := time.Now()
	r.Samples = []api.PerformanceSample{
		{StartedAt: &now, FinishedAt: &now, DurationUs: &first, Outcome: "succeeded"},
		{StartedAt: &now, FinishedAt: &now, DurationUs: &second, Outcome: "succeeded"},
		{StartedAt: &now, FinishedAt: &now, DurationUs: &third, Outcome: "failed"},
		{Outcome: "unknown", Dispatches: 1},
		{Outcome: "refused"},
	}
	store.SummarizePerformance(&r)
	if r.All.Count != 3 || r.Success.Count != 2 || r.All.P99Ms == nil || r.Success.P99Ms == nil || *r.All.P99Ms != 9 || *r.Success.P99Ms != 2.5 {
		t.Fatal("performance percentiles do not identify the measured and successful populations")
	}
	d := f.destination("independent delivery population", newSink(t).URL, nil)
	ep, url := f.endpoint(nil)
	f.route(ep, []string{d}, nil)
	send(t, url, `{"i":1}`, nil)
	f.waitDeliveries("", "succeeded", 1, 8*time.Second)
	sqlExec(f, `UPDATE delivery_attempts SET duration_ms=250 WHERE status='succeeded'`)
	var overview api.Overview
	f.c.Get("/metrics/overview").Want(200).JSON(&overview)
	if overview.Latency.Count != 1 || overview.Latency.P99 != 250 {
		t.Fatal("delivery percentiles did not use the independent delivery-attempt population")
	}
}

func TestCorrelationAccess(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	d := f.destination("trace receiver", newSink(t).URL, nil)
	ep, url := f.endpoint(nil)
	f.route(ep, []string{d}, nil)
	_, event := send(t, url, `{"data":"correlation-canary"}`, nil)
	f.waitDeliveries("&event_id="+event, "succeeded", 1, 8*time.Second)
	path := "/correlation/" + event
	r := f.c.Get(path).Want(200)
	if len(r.Map()["links"].([]any)) != 1 || bytes.Contains(r.Raw, []byte("correlation-canary")) {
		t.Fatal("correlation did not return a minimal delivery edge")
	}
	token := f.c.Post("/tokens", map[string]any{"name": "capture-only correlation", "scopes": []string{"workspace:read", "events:read"}}).Want(201).Str("secret")
	limited := f.c.WithToken(token)
	if linked := limited.Get(path).Want(200).Map()["links"].([]any); len(linked) != 0 {
		t.Fatal("delivery linkage leaked to capture-only caller")
	}
	limited.Get(path + "?kind=workflow").Want(403)
	f.c.Workspace = f.c.Post("/workspaces", map[string]string{"name": "Other tenant"}).Want(201).Str("id")
	f.c.Get(path).Want(404)
}

func TestTelemetryExport(t *testing.T) {
	got := make(chan []byte, 4)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/traces" || r.Header.Get("Authorization") != "" || r.Header.Get("Baggage") != "" ||
			r.Header.Get("Content-Type") != "application/json" {
			t.Error("telemetry used unapproved request metadata")
		}
		body, _ := io.ReadAll(r.Body)
		select {
		case got <- body:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "{}")
	}))
	defer collector.Close()
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.TelemetryURL = collector.URL + "/v1/traces" }})
	headers := *f.c
	headers.Headers = map[string]string{"Baggage": "credential=" + portableSecret,
		"Traceparent": "00-12345678901234567890123456789012-1234567890123456-01"}
	headers.Get("/workspace?query=" + portableSecret).Want(200)
	select {
	case data := <-got:
		if !bytes.Contains(data, []byte(`"name":"http.request"`)) || bytes.Contains(data, []byte(portableSecret)) ||
			bytes.Contains(data, []byte("12345678901234567890123456789012")) || !json.Valid(data) {
			t.Fatal("independent collector did not receive a redacted OTLP span")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("collector received no spans")
	}
}

func TestCorrelationAccessWorkflowEffectsAndIncidents(t *testing.T) {
	f := connectorTest(t)
	const canary = "scope-correlation-credential"
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+canary {
			t.Error("connector credential was not resolved")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer sink.Close()
	b := f.binding("http.post", sink.URL)
	f.secret(&b, api.DestinationAuth{Type: "bearer", Token: canary})
	f.c.Post("/connectors", f.proof(b)).Want(201)
	mapped := mappingProfile(f.fixture, "Correlation payload", `{'payload': 'trace'}`, "")
	payload := mappingProfile(f.fixture, "Publication payload", `{'message': 'trace'}`, "")
	publisher, customer := publisherFixture(t, f.fixture)
	dest, subscriber := automationSink(t, f.fixture, nil)
	subscribe(f.fixture, publisher, customer, dest, "invoice.paid", false)
	w := createWorkflow(f.fixture, connectorStep(b, mapped),
		api.WorkflowStep{ID: "publish", Kind: "publish", After: []string{"invoke"}, Mapping: &payload,
			Publication: &api.WorkflowPublishAction{PublisherID: strings.TrimPrefix(publisher, "/publishers/"), Topic: "invoice.paid"}})
	ep, captureURL := f.endpoint(nil)
	f.route(ep, []string{dest}, nil)
	saveWorkflowTrigger(f.fixture, w, ep, true, false)
	_, event := send(t, captureURL, `{"customer":"protected-correlation-canary"}`, nil)
	f.waitDeliveries("&event_id="+event, "succeeded", 1, 10*time.Second)
	replay := f.c.Post("/replays", map[string]any{"event_ids": []string{event}}).Want(201).Str("id")
	// The route delivery, the workflow publication and the replay arrive
	// through separate chained pollers. Bound all three together rather
	// than each one in turn.
	settled := time.After(30 * time.Second)
	for i := range 3 {
		select {
		case <-subscriber:
		case <-settled:
			t.Fatalf("subscriber received %d of 3 requests", i)
		}
	}
	var run string
	testutil.Eventually(t, 10*time.Second, "capture workflow settles", func() bool {
		return f.env.App.Pool.QueryRow(t.Context(), `SELECT id FROM workflow_runs WHERE source_event_id=$1 AND status='succeeded'`, event).Scan(&run) == nil
	})
	trace := f.c.Get("/correlation/" + event).Want(200)
	links := trace.Map()["links"].([]any)
	seen := map[string]bool{}
	for _, v := range links {
		link := v.(map[string]any)
		seen[link["kind"].(string)+"/"+link["id"].(string)] = true
		if link["kind"] == "publication" {
			seen["publication"] = true
		}
	}
	if !seen["workflow/"+run] || !seen["connector/"+b.ID] || !seen["replay/"+replay] || !seen["publication"] ||
		bytes.Contains(trace.Raw, []byte(canary)) || bytes.Contains(trace.Raw, []byte("protected-correlation-canary")) {
		t.Fatal("capture trace omitted effect linkage or disclosed protected material")
	}
	limited := f.c.Post("/tokens", map[string]any{"name": "workflow trace only", "scopes": []string{"workspace:read", "workflows:read", "deliveries:read"}}).Want(201).Str("secret")
	projected := f.c.WithToken(limited).Get("/correlation/" + run + "?kind=workflow").Want(200)
	for _, kind := range []string{`"kind":"connector"`, `"kind":"publication"`, `"kind":"capture"`} {
		if bytes.Contains(projected.Raw, []byte(kind)) {
			t.Fatal("trace disclosed linkage outside the token scope")
		}
	}

	receipt := workflowConnectorReceipt(f, b, run)
	for _, role := range []string{api.RoleViewer, api.RoleMember} {
		actor := invite(t, f.env, f.c, role+"-correlation@example.org", role)
		scopes := []string{"workspace:read", "workflows:read", "deliveries:read", "connectors:read"}
		if role == api.RoleViewer {
			scopes = append(scopes, "connectors:http")
		}
		key := actor.Post("/tokens", map[string]any{"name": "scoped correlation", "scopes": scopes}).Want(201).Str("secret")
		c := actor.WithToken(key)
		projection := c.Get("/correlation/" + run + "?kind=workflow").Want(200)
		if bytes.Contains(projection.Raw, []byte(b.ID)) || bytes.Contains(projection.Raw, []byte(receipt.ID)) {
			t.Fatalf("%s observed another API's protected connector linkage", role)
		}
	}

	_, failedDestination := verifiedPublishingDestination(t, f.fixture, "Monitor correlation receiver", func(w http.ResponseWriter, _ *http.Request) {
		// The correlation appears after a terminal outcome. Use a response
		// that needs no delivery retries to produce the incident.
		w.WriteHeader(http.StatusBadRequest)
	})
	monitor := createSynthetic(t, f.fixture, "Correlation outage", []string{failedDestination}, "once", time.Now().Add(-time.Second), 0)
	testutil.Eventually(t, 10*time.Second, "monitor creates an incident correlated with the scheduled workflow", func() bool {
		obs := observations(t, f.fixture, monitor.ID)
		if len(obs) == 0 || obs[0].WorkflowRunID == nil {
			return false
		}
		res := f.c.Get("/correlation/" + *obs[0].WorkflowRunID + "?kind=workflow").Want(200)
		return bytes.Contains(res.Raw, []byte(`"kind":"incident"`))
	})
}

func TestSplitRoleMetricsMeasuredZeroAndUnmeasured(t *testing.T) {
	f := automationAPI(t)
	d := f.destination("duration population receiver", newSink(t).URL, nil)
	ep, hook := f.endpoint(nil)
	f.route(ep, []string{d}, nil)
	for range 2 {
		send(t, hook, `{}`, nil)
	}
	st := f.env.App.Store
	claims, err := st.ClaimForDestination(t.Context(), d, "metric samples", 2, time.Minute)
	if err != nil || len(claims) != 2 {
		t.Fatalf("prepare duration populations: %v", err)
	}
	for i, c := range claims {
		ok, err := st.CompleteAttempt(t.Context(), &c, "metric samples", store.AttemptOutcome{
			Status: "failed", NextStatus: "dead", DurationMeasured: i == 1,
		})
		if err != nil || !ok {
			t.Fatalf("record duration population: %v", err)
		}
	}
	var absent, measured int
	if err := f.env.App.Pool.QueryRow(t.Context(), `SELECT count(*) FILTER(WHERE duration_ms IS NULL),count(*) FILTER(WHERE duration_ms=0) FROM delivery_attempts`).Scan(&absent, &measured); err != nil || absent != 1 || measured != 1 {
		t.Fatalf("lost distinction between unmeasured and measured zero: %d %d %v", absent, measured, err)
	}
	res, err := http.Get(f.env.BaseURL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	samples, err := io.ReadAll(res.Body)
	if err != nil || !bytes.Contains(samples, []byte("\nwrongendpoint_cluster_delivery_attempt_duration_seconds_count 1\n")) {
		t.Fatal("cluster scrape included an unmeasured duration")
	}
	var overview api.Overview
	f.c.Get("/metrics/overview").Want(200).JSON(&overview)
	if overview.Latency.Count != 1 || overview.Latency.P99 != 0 {
		t.Fatal("tenant percentiles excluded measured zero or included unmeasured latency")
	}
}
