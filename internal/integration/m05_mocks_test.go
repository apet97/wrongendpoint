package integration

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/testutil"
)

func mockRule(path, body string) map[string]any {
	return map[string]any{"path": path, "method": "POST", "responses": []map[string]any{{"status": 200, "body": body}}}
}

func TestMockResourceOpenAPIRoundTrip(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	mock := f.c.Post("/mocks", map[string]any{"name": "Orders", "profile": "strict"}).Want(201)
	path := "/mocks/" + mock.Str("id")
	f.c.Patch(path, map[string]any{"name": "Orders updated"}).Want(200)
	doc := `{"openapi":"3.1.0","paths":{"/orders/{id}":{"post":{"responses":{"201":{"description":"Created","content":{"application/json":{"example":{"record":"fixture"}}}}}}}}}`
	f.c.Post(path+"/import-openapi", map[string]any{"document": doc}).Want(200)
	f.c.Post(path+"/rules", mockRule("/fallback/*", "fallback")).Want(201)
	got := f.c.Get(path + "/openapi").Want(200).Map()
	if len(got["warnings"].([]any)) != 1 {
		t.Fatalf("OpenAPI wildcard warning missing: %v", got)
	}
	paths := got["document"].(map[string]any)["paths"].(map[string]any)
	op := paths["/orders/{id}"].(map[string]any)["post"].(map[string]any)
	if len(op["parameters"].([]any)) != 1 || op["responses"].(map[string]any)["201"] == nil {
		t.Fatalf("missing operation or required parameter: %v", op)
	}
	second := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL})
	reload := *f.c
	reload.Base = second.BaseURL
	if reload.Get(path).Want(200).Str("name") != "Orders updated" {
		t.Fatal("edited resource did not survive API restart")
	}
	r, b := raw(t, "POST", mock.Str("url")+"/orders/42", nil, nil)
	if r.StatusCode != 201 || !strings.Contains(string(b), `"record":"fixture"`) {
		t.Fatalf("imported operation returned %d %s", r.StatusCode, b)
	}
	f.c.Delete(path).Want(204)
	reload.Get(path).Want(404)
	if r, _ := raw(t, "POST", mock.Str("url")+"/orders/42", nil, nil); r.StatusCode != 404 {
		t.Fatalf("deleted mock returned %d", r.StatusCode)
	}
}

func TestMockResourceForwardUpgrade(t *testing.T) {
	ctx := t.Context()
	database := testutil.NewDatabase(t)
	pool, err := db.Connect(ctx, database, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	migrations, err := db.Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE schema_migrations(version integer PRIMARY KEY,name text NOT NULL,applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		t.Fatal(err)
	}
	for _, migration := range migrations[:50] {
		if _, err := pool.Exec(ctx, migration.SQL); err != nil {
			t.Fatalf("legacy schema %s: %v", migration.Name, err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO schema_migrations(version,name) VALUES($1,$2)`, migration.Version, migration.Name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE execution_cutover SET bootstrap_generation=gen_random_uuid()`); err != nil {
		t.Fatal(err)
	}
	workspace, mock, token := ids.New(), ids.New(), ids.Token(16)
	if _, err := pool.Exec(ctx, `INSERT INTO workspaces(id,name) VALUES($1,'Legacy Mock')`, workspace); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO mocks(id,workspace_id,name,token,record_requests) VALUES($1,$2,'Imported API',$3,false)`, mock, workspace, token); err != nil {
		t.Fatal(err)
	}
	// Model the legacy importer output and a saved sequence that already ran once.
	if _, err := pool.Exec(ctx, `INSERT INTO mock_rules(id,workspace_id,mock_id,method,path,responses,hit_count)
		VALUES($1,$2,$3,'GET','/orders/{id}','[{"status":200,"json":{"id":"first"}},{"status":201,"json":{"id":"second"}}]',1)`,
		ids.New(), workspace, mock); err != nil {
		t.Fatal(err)
	}
	env := testutil.Start(t, testutil.Options{DBURL: database})
	res, body := raw(t, "GET", env.BaseURL+"/mock/"+token+"/orders/1", nil, nil)
	if res.StatusCode != 201 || string(body) != `{"id":"second"}` {
		t.Fatalf("forward upgrade reset an imported rule or its sequence: %d %s", res.StatusCode, body)
	}
}

func TestMockFixtureProfilesAndReset(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	for _, strictFirst := range []bool{true, false} {
		name := fmt.Sprintf("cache-order-%t", strictFirst)
		expression := "{{ uuid() + '" + name + "' }}"
		for _, strict := range []bool{strictFirst, !strictFirst} {
			profile, want := "dynamic", 201
			if strict {
				profile, want = "strict", 422
			}
			m := f.c.Post("/mocks", map[string]any{"name": name, "profile": profile}).Want(201)
			r := mockRule("/volatile", expression)
			r["responses"].([]map[string]any)[0]["template"] = true
			f.c.Post("/mocks/"+m.Str("id")+"/rules", r).Want(want)
			if !strict {
				res, b := raw(t, "POST", m.Str("url")+"/volatile", nil, nil)
				if res.StatusCode != 200 || len(b) < len(name)+36 || !strings.HasSuffix(string(b), name) {
					t.Fatalf("dynamic evaluation order failed: %d %q", res.StatusCode, b)
				}
			}
		}
	}

	m := f.c.Post("/mocks", map[string]any{"name": "Reproducible", "profile": "strict"}).Want(201)
	path := "/mocks/" + m.Str("id")
	body := map[string]any{"name": "Staging", "pinned_clock": "2025-01-02T03:04:05Z", "pinned_id": "stable-order", "seed": 73}
	a := f.c.Post(path+"/fixtures", body).Want(201)
	body["name"] = "QA"
	b := f.c.Post(path+"/fixtures", body).Want(201)
	rule := mockRule("/seed", "unused")
	rule["sequence_mode"] = "random"
	rule["conditions"] = map[string]string{"expression": "pinned.seed == 73 && event.id == 'stable-order'"}
	rule["responses"] = []map[string]any{
		{"status": 200, "body": "A {{ pinned.id }} {{ pinned.clock }} {{ pinned.draw }}", "template": true},
		{"status": 200, "body": "B {{ pinned.id }} {{ pinned.clock }} {{ pinned.draw }}", "template": true},
	}
	f.c.Post(path+"/rules", rule).Want(201)
	sequence := func(base string) []string {
		var responses []string
		for range 4 {
			res, data := raw(t, "POST", base+"/seed", nil, nil)
			if res.StatusCode != 200 || !strings.Contains(string(data), "stable-order 2025-01-02T03:04:05Z") {
				t.Fatalf("invalid pinned result %d %q", res.StatusCode, data)
			}
			responses = append(responses, string(data))
		}
		return responses
	}
	first := strings.Join(sequence(a.Str("url")), ",")
	if strings.Join(sequence(b.Str("url")), ",") != first {
		t.Fatal("same seed in independent environments did not reproduce a sequence")
	}
	f.c.Post(path+"/fixtures/"+a.Str("id")+"/reset", nil).Want(204)
	second := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL})
	base := strings.Replace(a.Str("url"), f.env.BaseURL, second.BaseURL, 1)
	if strings.Join(sequence(base), ",") != first {
		t.Fatal("reset followed by a server restart did not reproduce fixture bytes")
	}
	_, after := raw(t, "POST", b.Str("url")+"/seed", nil, nil)
	if strings.Contains(first, string(after)) {
		t.Fatal("reset advanced or rewound the wrong environment")
	}
	body["name"] = "QA updated"
	fixturePath := path + "/fixtures/" + b.Str("id")
	f.c.Do("PUT", fixturePath, body).Want(200)
	f.c.Get(fixturePath).Want(200)
	f.c.Delete(fixturePath).Want(204)
	if r, _ := raw(t, "POST", b.Str("url")+"/seed", nil, nil); r.StatusCode != 404 {
		t.Fatal("deleted fixture URL still responds")
	}
	f.c.Get("/events?mock_id=" + m.Str("id")).Want(200)
	if countRows(f, `SELECT count(*) FROM events WHERE mock_id=$1`, m.Str("id")) != 0 {
		t.Fatal("fixture calls entered the default mock history")
	}
}

func TestMockScenarioCompetingDispatchAndReset(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	second := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL})
	m := f.c.Post("/mocks", map[string]any{"name": "Scenario", "record_requests": false}).Want(201)
	path := "/mocks/" + m.Str("id")
	e := f.c.Post(path+"/fixtures", map[string]any{"name": "Orders", "pinned_clock": "2025-01-02T03:04:05Z", "pinned_id": "test", "seed": 1}).Want(201)
	for _, step := range []struct {
		from, to string
		status   int
	}{{"started", "ready", 201}, {"ready", "done", 202}} {
		r := mockRule("/step", step.to)
		r["transition"] = map[string]string{"scenario": "orders", "from": step.from, "to": step.to}
		r["responses"].([]map[string]any)[0]["status"] = step.status
		f.c.Post(path+"/rules", r).Want(201)
	}
	urls := []string{e.Str("url"), strings.Replace(e.Str("url"), f.env.BaseURL, second.BaseURL, 1)}
	run := func(resets int) map[int]int {
		t.Helper()
		gate := make(chan struct{})
		var wg sync.WaitGroup
		codes := make(chan int, 12)
		for i := range 12 {
			wg.Go(func() {
				<-gate
				req, _ := http.NewRequest(http.MethodPost, urls[i%2]+"/step", nil)
				res, err := http.DefaultClient.Do(req)
				if err != nil {
					codes <- 0
					return
				}
				res.Body.Close()
				codes <- res.StatusCode
			})
		}
		resetPath := path + "/fixtures/" + e.Str("id") + "/reset"
		close(gate)
		for range resets {
			f.c.Post(resetPath, nil).Want(204)
		}
		wg.Wait()
		close(codes)
		count := map[int]int{}
		for status := range codes {
			count[status]++
		}
		return count
	}
	if results := run(0); results[201] != 1 || results[202] != 1 || results[404] != 10 {
		t.Fatalf("one request per legal transition: %v", results)
	}
	f.c.Post(path+"/fixtures/"+e.Str("id")+"/reset", nil).Want(204)
	if results := run(2); results[201] > 3 || results[202] > results[201] || results[404]+results[201]+results[202] != 12 {
		t.Fatalf("reset race returned illegal replies: %v", results)
	}
	f.c.Post(path+"/fixtures/"+e.Str("id")+"/reset", nil).Want(204)
	if results := run(0); results[201] != 1 || results[202] != 1 || results[404] != 10 {
		t.Fatalf("reset did not restore legal initial state: %v", results)
	}
	current := f.c.Get(path + "/fixtures/" + e.Str("id")).Want(200).Map()
	if current["scenarios"].(map[string]any)["orders"] != "done" {
		t.Fatalf("selected replies diverged from saved state: %v", current)
	}
	if r, _ := raw(t, "POST", m.Str("url")+"/step", nil, nil); r.StatusCode != 201 {
		t.Fatal("fixture transition mutated the mock's default state")
	}
}
