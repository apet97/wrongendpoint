package integration

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/apet97/wrongendpoint/pkg/client"
)

func suiteMockFixture(t *testing.T, f *fixture) (string, string) {
	t.Helper()
	if f.env.Cfg.Role == "api" {
		automationWorker(t, f, delivery.Config{})
	}
	mock := f.c.Post("/mocks", map[string]any{"name": "Suite mock", "profile": "strict"}).Want(201).Str("id")
	path := "/mocks/" + mock
	fixture := f.c.Post(path+"/fixtures", api.MockFixtureInput{Name: "Pinned", PinnedID: "stable", PinnedClock: time.Unix(1735689600, 0).UTC(), Seed: 23}).Want(201).Str("id")
	create := mockRule("/create", "unused")
	create["transition"] = map[string]string{"scenario": "orders", "from": "started", "to": "created"}
	create["responses"] = []map[string]any{{"status": 200, "body": `{"order":"{{ body.order }}","fixture":"{{ body.source }}","pin":"{{ pinned.id }}"}`, "template": true}}
	f.c.Post(path+"/rules", create).Want(201)
	lookup := mockRule("/lookup", "unused")
	lookup["transition"] = map[string]string{"scenario": "orders", "from": "created", "to": "done"}
	lookup["responses"] = []map[string]any{{"status": 200, "body": `{"seen":"{{ body.order }}"}`, "template": true}}
	f.c.Post(path+"/rules", lookup).Want(201)
	return mock, fixture
}

func saveSuiteCase(f *fixture, name, kind, target, path string, assertions []api.Assertion) string {
	f.t.Helper()
	return f.c.Post("/test-cases", api.TestCaseInput{Name: name, Target: api.TestTarget{Type: kind, ID: target},
		Request:    api.TestRequest{Method: "POST", Path: path, Headers: []api.Header{{Name: "Content-Type", Value: "application/json"}}},
		Assertions: assertions}).Want(201).Str("id")
}

func suiteRun(t *testing.T, c *testutil.Client, id string, revision int64, key string) api.TestMatrixRun {
	t.Helper()
	client := *c
	client.Headers = map[string]string{"Idempotency-Key": key}
	var run api.TestMatrixRun
	client.Post("/test-suites/"+id+"/runs", map[string]int64{"revision": revision}).Want(200).JSON(&run)
	deadline := time.Now().Add(10 * time.Second)
	for run.Status == "running" && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
		c.Get("/test-suite-runs/" + run.ID).Want(200).JSON(&run)
	}
	if run.Status == "running" {
		t.Fatalf("queued suite did not settle: %+v", run)
	}
	return run
}

func suiteCLI(t *testing.T, f *fixture) *cliRunner {
	t.Helper()
	token := f.c.Post("/tokens", map[string]any{"name": "Suite CI", "scopes": []string{"*"}}).Want(201).Str("secret")
	cmd := &cliRunner{t: t, env: f.env, config: filepath.Join(t.TempDir(), "config.json")}
	cmd.ok("login", "--url", f.env.BaseURL, "--token", token)
	return cmd
}

func TestVersionedSuiteFixture(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	mock, fixture := suiteMockFixture(t, f)
	assertions := []api.Assertion{{Type: "status", Value: "200"}}
	create := saveSuiteCase(f, "Create order", "mock", mock, "/create", assertions)
	lookup := saveSuiteCase(f, "Look up order", "mock", mock, "/lookup", assertions)
	def := api.TestSuiteDefinition{Name: "Orders", Fixture: map[string]any{"source": "shared fixture"}, Cases: []api.SuiteCase{
		{Name: "create", TestCaseID: create, FixtureID: fixture, Body: "{'order':pinned.parameters.order,'source':pinned.fixture.source}",
			Assert: "body.fixture == 'shared fixture' && body.pin == 'stable'", Extract: "$"},
		{Name: "lookup", TestCaseID: lookup, FixtureID: fixture, Body: "{'order':pinned.results.create.order}",
			Assert: "body.seen == pinned.parameters.order"},
	}, Rows: []api.TestMatrixRow{
		{Name: "first", Values: map[string]any{"order": "A"}},
		{Name: "second", Values: map[string]any{"order": "B"}},
	}}
	id := f.c.Post("/test-suites", def).Want(201).Str("id")
	def.Cases[1].Assert = "now() > timestamp(0)"
	f.c.Do("PUT", "/test-suites/"+id+"?revision=1", def).Want(422)
	key := ids.New()
	first := suiteRun(t, f.c, id, 1, key)
	if first.Status != "passed" || len(first.Cases) != 4 {
		t.Fatalf("matrix did not execute fresh rows and chain result: %+v", first)
	}
	if retry := suiteRun(t, f.c, id, 1, key); retry.ID != first.ID || countRows(f, "SELECT count(*) FROM test_runs") != 4 {
		t.Fatal("suite retry repeated its cases")
	}
	readOnly := f.c.Post("/tokens", map[string]any{"name": "Tests reader", "scopes": []string{"tests:read"}}).Want(201).Str("secret")
	limited := f.env.NewClient().WithToken(readOnly)
	limited.Get("/test-suite-runs/" + first.ID).Want(403)
	limited.Get("/test-runs/" + *first.Cases[0].TestRunID).Want(403)
	if len(limited.Get("/test-runs").Want(200).Items()) != 0 {
		t.Fatal("shared test history disclosed a fixture result without mocks:read")
	}
	if countRows(f, "SELECT count(*) FROM mock_environments WHERE suite_expires_at IS NOT NULL OR scenarios<>'{}'::jsonb") != 0 {
		t.Fatal("case execution left temporary state or touched the shared fixture")
	}
	f.c.Do("PATCH", "/test-cases/"+create, map[string]any{"assertions": []api.Assertion{{Type: "status", Value: "418"}}}).Want(200)
	rules := f.c.Get("/mocks/" + mock + "/rules").Want(200).List()
	for _, rule := range rules {
		ruleID := rule["id"].(string)
		f.c.Do("DELETE", "/mocks/"+mock+"/rules/"+ruleID, nil).Want(204)
	}
	f.env.Stop()
	session := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL})
	restarted := *f.c
	restarted.Base = session.BaseURL
	again := suiteRun(t, &restarted, id, 1, ids.New())
	if again.Status != "passed" || len(again.Cases) != 4 {
		t.Fatalf("restarted process could not reproduce the same matrix: %+v", again)
	}
	for _, spec := range again.Cases {
		if spec.TestRunID == nil || spec.Status != "passed" {
			t.Fatalf("matrix case did not persist: %+v", spec)
		}
	}
}

func TestSuiteSnapshotAndJUnit(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	mock, fixture := suiteMockFixture(t, f)
	test := saveSuiteCase(f, "Snapshot order", "mock", mock, "/create", []api.Assertion{{Type: "status", Value: "200"}})
	def := api.TestSuiteDefinition{Name: "Snapshots", Cases: []api.SuiteCase{
		{Name: "create", TestCaseID: test, FixtureID: fixture, Body: "{'order':'approved','source':'fixture'}", Snapshot: true},
	}}
	suite := f.c.Post("/test-suites", def).Want(201).Str("id")
	first := suiteRun(t, f.c, suite, 1, ids.New())
	if first.Status != "failed" || first.Cases[0].Snapshot != "missing" || first.Cases[0].ActualSHA256 == "" {
		t.Fatalf("missing baseline produced %+v", first)
	}
	path := "/test-suites/" + suite + "/snapshots"
	approve := func(run api.TestMatrixRun) *testutil.Resp {
		return f.c.Post(path, api.SuiteSnapshotApproval{RunID: run.ID, Row: "default", Case: "create",
			ExpectedRevision: run.Cases[0].SnapshotRevision, ObservedSHA256: run.Cases[0].ActualSHA256})
	}
	approve(first).Want(200)
	approve(first).Want(409)
	if next := suiteRun(t, f.c, suite, 1, ids.New()); next.Status != "passed" || next.Cases[0].Snapshot != "match" {
		t.Fatalf("approved snapshot did not match: %+v", next)
	}
	def.Cases[0].Body = "{'order':'changed','source':'fixture'}"
	f.c.Do("PUT", "/test-suites/"+suite+"?revision=1", def).Want(200)
	cmd := suiteCLI(t, f)
	args := []string{"test", "run", "--suite", suite, "--revision", "2", "--format"}
	code, report, stderr := cmd.run(append(args, "junit")...)
	var parsed struct {
		Tests    int `xml:"tests,attr"`
		Failures int `xml:"failures,attr"`
		Errors   int `xml:"errors,attr"`
		Suite    struct {
			Cases []struct {
				Name    string `xml:"name,attr"`
				Class   string `xml:"classname,attr"`
				Failure struct {
					Message string `xml:"message,attr"`
				} `xml:"failure"`
			} `xml:"testcase"`
		} `xml:"testsuite"`
	}
	if code != 1 || xml.Unmarshal([]byte(report), &parsed) != nil || parsed.Tests != 1 || parsed.Failures != 1 || parsed.Errors != 0 || len(parsed.Suite.Cases) != 1 ||
		parsed.Suite.Cases[0].Class != "Snapshots.default" || !strings.Contains(parsed.Suite.Cases[0].Failure.Message, "Expected") {
		t.Fatalf("JUnit did not report the snapshot failure, code=%d stderr=%s report=%s", code, stderr, report)
	}
	diff := suiteRun(t, f.c, suite, 2, ids.New())
	if diff.Cases[0].Snapshot != "different" || diff.Cases[0].ExpectedSHA256 == diff.Cases[0].ActualSHA256 {
		t.Fatal("suite did not report the approved/observed difference")
	}
	approve(diff).Want(200)
	if code, _, _ := cmd.run(append(args, "junit")...); code != 0 {
		t.Fatal("JUnit stayed red after snapshot replacement")
	}
	legacyEndpoint, _ := f.endpoint(nil)
	legacyCase := saveSuiteCase(f, "Legacy case", "endpoint", legacyEndpoint, "", []api.Assertion{{Type: "status", Value: "200"}})
	code, legacy, stderr := cmd.run("test", "run", legacyCase, "--format", "junit")
	if code != 0 || !strings.Contains(legacy, "Legacy case") {
		t.Fatalf("legacy saved tests or JUnit broke: %d %s %s", code, legacy, stderr)
	}

	const credential = "fixture-ordinary-field-receiver-secret"
	var calls atomic.Int32
	_, dest := verifiedPublishingDestination(t, f, "Protected destination", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, `{"ordinary":"`+r.Header.Get("Authorization")+`"}`)
	})
	f.c.Patch("/destinations/"+dest, map[string]any{"auth": api.DestinationAuth{Type: "bearer", Token: credential}}).Want(200)
	// Credential changes invalidate the proof, so verify the exact new revision.
	f.c.Post("/destinations/"+dest+"/verify", nil).Want(200)
	echo := saveSuiteCase(f, "Echo", "destination", dest, "", []api.Assertion{{Type: "body_json", Name: "ordinary", Value: "try to disclose"}})
	protectedSuite := api.TestSuiteDefinition{Name: "Protected", Cases: []api.SuiteCase{{Name: "echo", TestCaseID: echo, Snapshot: true}}}
	f.c.Post("/test-suites", protectedSuite).Want(422)
	protectedSuite.Cases[0].Snapshot = false
	protectedID := f.c.Post("/test-suites", protectedSuite).Want(201).Str("id")
	protected := suiteRun(t, f.c, protectedID, 1, ids.New())
	if protected.Status != "failed" || protected.Cases[0].TestRunID == nil || protected.Cases[0].ActualSHA256 != "" || calls.Load() != 1 {
		t.Fatalf("credential echo was not executed through protected history: %+v calls=%d", protected, calls.Load())
	}
	cliArgs := []string{"test", "run", "--suite", protectedID, "--revision", "1", "--key", ids.New(), "--format"}
	code, protectedJUnit, _ := cmd.run(append(cliArgs, "junit")...)
	jsonCode, protectedJSON, _ := cmd.run(append(cliArgs, "json")...)
	if code != 1 || jsonCode != 1 || calls.Load() != 2 {
		t.Fatalf("protected output should fail both CI formats and recover the same run, codes=%d/%d calls=%d", code, jsonCode, calls.Load())
	}
	for _, value := range []string{protectedJUnit, protectedJSON, string(f.c.Get("/test-runs/" + *protected.Cases[0].TestRunID).Want(200).Raw),
		string(f.c.Get("/test-suites/" + protectedID + "/snapshots?revision=1").Want(200).Raw),
		string(f.c.Get("/export?type=configuration").Want(200).Raw)} {
		if strings.Contains(value, credential) {
			t.Fatal("ordinary-field credential echo escaped into an output")
		}
	}
}

func TestSignedSuiteTriggerIsolation(t *testing.T) {
	f := automationAPI(t)
	automationWorker(t, f, delivery.Config{})
	ep, _ := f.endpoint(map[string]any{"verification": map[string]string{"provider": "github"},
		"secret": "suite-producer-key", "reject_invalid": true})
	f.c.Post("/endpoints/"+ep+"/secrets", map[string]string{"secret": "suite-test-key", "use_class": "test_signing"}).Want(201)
	w := createWorkflow(f, api.WorkflowStep{ID: "production", Kind: "branch", When: "true"})
	saveWorkflowTrigger(f, w, ep, false, true)
	tc := f.c.Post("/test-cases", api.TestCaseInput{Name: "Signed diagnostic", Target: api.TestTarget{Type: "endpoint", ID: ep},
		Request: api.TestRequest{Method: "POST", Body: `{"mode":"fixture"}`}, Signing: &api.SigningSpec{Provider: "github", UseEndpointPolicy: true},
		Assertions: []api.Assertion{{Type: "verification", Value: "valid"}}}).Want(201).Str("id")
	suite := f.c.Post("/test-suites", api.TestSuiteDefinition{Name: "Diagnostic", Cases: []api.SuiteCase{{Name: "signed", TestCaseID: tc}}}).Want(201).Str("id")
	token := f.c.Post("/tokens", map[string]any{"name": "Test signer", "scopes": []string{"tests:read", "tests:write", "endpoint-secrets:sign"}}).Want(201).Str("secret")
	c := f.env.NewClient().WithToken(token)
	run := suiteRun(t, c, suite, 1, ids.New())
	if run.Status != "passed" || len(run.Cases) != 1 {
		t.Fatalf("test-only token could not exercise verification: %+v", run)
	}
	if countRows(f, "SELECT count(*) FROM events WHERE endpoint_id=$1 AND verification_status='valid' AND capture_eligibility='diagnostic'", ep) != 1 ||
		countRows(f, "SELECT count(*) FROM workflow_capture_starts") != 0 || countRows(f, "SELECT count(*) FROM deliveries") != 0 {
		t.Fatal("suite signing created production eligibility")
	}
}

func TestSuiteFixturePreservesReceiverAmbiguity(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	var calls atomic.Int32
	peer, dest := verifiedPublishingDestination(t, f, "Uncertain destination", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		calls.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	})
	unproved := f.destination("Unproven destination", peer.URL+"/webhook", nil)
	unprovedCase := saveSuiteCase(f, "Unproven", "destination", unproved, "", []api.Assertion{{Type: "status", Value: "200"}})
	f.c.Post("/test-suites", api.TestSuiteDefinition{Name: "Unproven receiver",
		Cases: []api.SuiteCase{{Name: "call", TestCaseID: unprovedCase}}}).Want(422)
	if calls.Load() != 0 {
		t.Fatal("an unproven suite reference reached the receiver")
	}
	tc := saveSuiteCase(f, "Uncertain", "destination", dest, "", []api.Assertion{{Type: "status", Value: "200"}})
	suite := f.c.Post("/test-suites", api.TestSuiteDefinition{Name: "Unknown acknowledgment",
		Cases: []api.SuiteCase{{Name: "call", TestCaseID: tc}}}).Want(201).Str("id")
	key := ids.New()
	run := suiteRun(t, f.c, suite, 1, key)
	if run.Status != "incomplete" || run.Cases[0].Status != "incomplete" || calls.Load() != 1 {
		t.Fatalf("ambiguous receiver was not retained as incomplete: %+v", run)
	}
	if prior := suiteRun(t, f.c, suite, 1, key); prior.ID != run.ID || calls.Load() != 1 {
		t.Fatal("recovering the matrix repeated the ambiguous receiver operation")
	}
	sqlExec(f, "UPDATE test_matrix_runs SET finished_at=clock_timestamp()-interval '31 days' WHERE id=$1", run.ID)
	if err := f.env.App.Store.CleanTestMatrices(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.c.Get("/test-suite-runs/" + run.ID).Want(404)
	retry := *f.c
	retry.Headers = map[string]string{"Idempotency-Key": key}
	retry.Post("/test-suites/"+suite+"/runs", map[string]int64{"revision": 1}).Want(409)
	if calls.Load() != 1 || countRows(f, "SELECT count(*) FROM test_matrix_runs WHERE id=$1 AND report_expired AND cases='[]'", run.ID) != 1 {
		t.Fatal("retention released an unresolved receiver start or retained output")
	}

}

func TestSuiteFixtureDetachedExecution(t *testing.T) {
	f := automationAPI(t)
	var calls atomic.Int32
	entered, release := make(chan struct{}, 2), make(chan struct{})
	defer close(release)
	_, dest := verifiedPublishingDestination(t, f, "Slow suite receiver", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		entered <- struct{}{}
		select {
		case <-release:
		case <-time.After(1200 * time.Millisecond):
		}
		w.WriteHeader(204)
	})
	tc := saveSuiteCase(f, "Slow case", "destination", dest, "", []api.Assertion{{Type: "status", Value: "204"}})
	suite := f.c.Post("/test-suites", api.TestSuiteDefinition{Name: "Worker matrix",
		Cases: []api.SuiteCase{{Name: "call", TestCaseID: tc}}, Rows: []api.TestMatrixRow{{Name: "one"}, {Name: "two"}},
	}).Want(201).Str("id")
	token := f.c.Post("/tokens", map[string]any{"name": "Matrix CI", "scopes": []string{"tests:read", "tests:write", "destinations:read"}}).Want(201).Str("secret")
	c := client.New(f.env.BaseURL, token)
	c.HTTP.Timeout = 500 * time.Millisecond
	key := ids.New()
	run, err := c.RunTestMatrix(t.Context(), suite, 1, key)
	if err != nil || run.Status != "running" {
		t.Fatalf("admission did not return a receipt: %+v %v", run, err)
	}
	dsn := f.env.DBURL
	f.env.Stop()
	revived := testutil.Start(t, testutil.Options{DBURL: dsn, Config: func(c *testutilConfig) { c.Role = "api" }})
	c.BaseURL = revived.BaseURL
	worker := automationWorker(t, &fixture{env: revived}, delivery.Config{})
	defer worker.Stop()
	select {
	case <-entered:
	case <-time.After(8 * time.Second):
		t.Fatal("separate worker did not claim the matrix")
	}
	wait, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	prior, err := c.WaitTestMatrix(wait, run)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) || prior.Status != "running" {
		t.Fatalf("cancelled observation returned a terminal report: %+v %v", prior, err)
	}
	again, err := c.RunTestMatrix(t.Context(), suite, 1, key)
	if err != nil || again.ID != run.ID {
		t.Fatalf("lost receipt identity: %+v %v", again, err)
	}
	wait, cancel = context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	result, err := c.WaitTestMatrix(wait, again)
	if err != nil || result.Status != "passed" || len(result.Cases) != 2 || calls.Load() != 2 {
		t.Fatalf("worker repeated or abandoned a case: %+v %v (calls %d)", result, err, calls.Load())
	}
}

func TestSuiteSnapshotMasksQueryBeforeComputation(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	mock, fixtureID := suiteMockFixture(t, f)
	const secret = "query-suite-private-input"
	echo := mockRule("/query-check", "unused")
	echo["responses"] = []map[string]any{{"status": 200, "template": true, "body": `{"ordinary":"{{ query.token }}"}`}}
	f.c.Post("/mocks/"+mock+"/rules", echo).Want(201)
	tc := f.c.Post("/test-cases", api.TestCaseInput{Name: "Echo masked query", Target: api.TestTarget{Type: "mock", ID: mock},
		Request:    api.TestRequest{Method: "POST", Path: "/query-check", Query: "to%6ben=" + secret},
		Assertions: []api.Assertion{{Type: "status", Value: "200"}}}).Want(201).Str("id")
	suite := f.c.Post("/test-suites", api.TestSuiteDefinition{Name: "Mask query fixture",
		Cases: []api.SuiteCase{{Name: "echo", TestCaseID: tc, FixtureID: fixtureID, Assert: "body.ordinary == '[REDACTED]'", Snapshot: true}}}).Want(201).Str("id")
	run := suiteRun(t, f.c, suite, 1, ids.New())
	if run.Status != "failed" || len(run.Cases) != 1 || run.Cases[0].Snapshot != "missing" || run.Cases[0].TestRunID == nil {
		t.Fatalf("redacted input did not produce the projected observation: %+v", run)
	}
	path := "/test-suites/" + suite + "/snapshots"
	f.c.Post(path, api.SuiteSnapshotApproval{RunID: run.ID, Row: "default", Case: "echo", ObservedSHA256: run.Cases[0].ActualSHA256}).Want(200)
	cmd := suiteCLI(t, f)
	code, junit, stderr := cmd.run("test", "run", "--suite", suite, "--revision", "1", "--format", "junit")
	if code != 0 {
		t.Fatalf("approved projected snapshot failed CI (%d): %s %s", code, junit, stderr)
	}
	for _, result := range []string{junit, string(f.c.Get(path).Want(200).Raw),
		string(f.c.Get("/test-runs/" + *run.Cases[0].TestRunID).Want(200).Raw),
		string(f.c.Get("/export?type=configuration").Want(200).Raw)} {
		if strings.Contains(result, secret) {
			t.Fatal("saved query credential escaped its projection")
		}
	}
}

func TestSuiteFixtureRetentionRestoresCapacity(t *testing.T) {
	f := automationAPI(t)
	ep, _ := f.endpoint(nil)
	tc := saveSuiteCase(f, "No receiver", "endpoint", ep, "", nil)
	suite := f.c.Post("/test-suites", api.TestSuiteDefinition{Name: "Matrix retention",
		Cases: []api.SuiteCase{{Name: "case", TestCaseID: tc}}}).Want(201).Str("id")
	sqlExec(f, `INSERT INTO test_matrix_runs(workspace_id,id,suite_id,revision,actor_key,start_hash,status,created_at,deadline_at,total,generation,claimed_at)
    SELECT $1,gen_random_uuid(),$2,1,'user:expired',g::text,'running',
         clock_timestamp()-interval '32 days',clock_timestamp()-interval '31 days',1,
         (SELECT coalesce(generation,bootstrap_generation) FROM execution_cutover),clock_timestamp()-interval '32 days'
    FROM generate_series(1,8192) g`, f.c.Workspace, suite)
	initiate := *f.c
	initiate.Headers = map[string]string{"Idempotency-Key": ids.New()}
	initiate.Post("/test-suites/"+suite+"/runs", map[string]int64{"revision": 1}).Want(429)
	if err := f.env.App.Store.CleanTestMatrices(t.Context()); err != nil {
		t.Fatal(err)
	}
	if countRows(f, "SELECT count(*) FROM test_matrix_runs") != 0 {
		t.Fatal("expired matrices with no unresolved receiver retained report capacity")
	}
	var receipt api.TestMatrixRun
	initiate.Post("/test-suites/"+suite+"/runs", map[string]int64{"revision": 1}).Want(200).JSON(&receipt)
	if receipt.Status != "running" {
		t.Fatalf("released capacity did not admit a new matrix: %+v", receipt)
	}
}

func TestSuiteFixtureSingleConnectionWorker(t *testing.T) {
	f := automationAPI(t)
	mock := f.c.Post("/mocks", map[string]string{"name": "Single connection mock", "profile": "strict"}).Want(201).Str("id")
	fixture := f.c.Post("/mocks/"+mock+"/fixtures", api.MockFixtureInput{
		Name: "Pinned", PinnedID: "single-connection", PinnedClock: time.Unix(1735689600, 0).UTC(), Seed: 1,
	}).Want(201).Str("id")
	f.c.Post("/mocks/"+mock+"/rules", mockRule("/fixture", `{"ready":true}`)).Want(201)
	test := saveSuiteCase(f, "Fixture result", "mock", mock, "/fixture", []api.Assertion{{Type: "status", Value: "200"}})
	suite := f.c.Post("/test-suites", api.TestSuiteDefinition{Name: "One-connection matrix",
		Cases: []api.SuiteCase{{Name: "fixture", TestCaseID: test, FixtureID: fixture, Assert: "body.ready == true"}},
	}).Want(201).Str("id")

	testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) {
		c.Role, c.DBMaxConns = "worker", 1
	}})
	run := suiteRun(t, f.c, suite, 1, ids.New())
	if run.Status != "passed" || len(run.Cases) != 1 || run.Cases[0].Status != "passed" {
		t.Fatalf("single-connection worker did not complete the strict fixture: %+v", run)
	}
}
