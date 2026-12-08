package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/coder/websocket"
)

func clientFixture(t *testing.T, peer http.HandlerFunc) (*fixture, string, string, string) {
	t.Helper()
	f := newFixture(t, testutil.Options{})
	var proof atomic.Value
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Wrongendpoint-Verification-Request") == "1" {
			w.Header().Set("X-Wrongendpoint-Verification", proof.Load().(string))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		peer(w, r)
	}))
	t.Cleanup(receiver.Close)
	target := receiver.URL + "/hook?part=exact"
	dest := f.destination("Client receiver", target, nil)
	proof.Store(f.c.Get("/destinations/" + dest).Want(200).Str("verification_code"))
	f.c.Post("/destinations/"+dest+"/verify", nil).Want(200)
	col := f.c.Post("/http-client/collections", map[string]string{"name": "Receiver collection"}).Want(201).Str("id")
	return f, col, dest, target
}

func saveClientRequest(f *fixture, col string, req api.ClientRequestInput) string {
	return f.c.Post("/http-client/collections/"+col+"/requests", req).Want(201).Str("id")
}

func runClient(f *fixture, c *testutil.Client, request, key string, input api.ClientRunInput, status int) *testutil.Resp {
	cp := *c
	cp.Headers = map[string]string{"Idempotency-Key": key}
	return cp.Post("/http-client/requests/"+request+"/run", input).Want(status)
}

func TestClientCollection(t *testing.T) {
	var count atomic.Int32
	var forwarded atomic.Value
	f, col, dest, _ := clientFixture(t, func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		data, _ := io.ReadAll(r.Body)
		forwarded.Store(string(data))
		w.Header().Add("X-Repeated", "one")
		w.Header().Add("X-Repeated", "two")
		_, _ = io.WriteString(w, `{"record":"invoice-4"}`)
	})
	rest := saveClientRequest(f, col, api.ClientRequestInput{Name: "Read invoice", DestinationID: dest, Method: "GET", Protocol: "rest"})
	chain := saveClientRequest(f, col, api.ClientRequestInput{Name: "Process invoice", DestinationID: dest, Method: "POST", Protocol: "rest", Body: "{{ pinned.record }}"})
	key := ids.New()
	first := runClient(f, f.c, rest, key, api.ClientRunInput{Revision: 1}, 200)
	if first.Str("status") != "settled" || first.Str("result_state") != "protected" {
		t.Fatal("run did not settle")
	}
	replayed := runClient(f, f.c, rest, key, api.ClientRunInput{Revision: 1}, 200)
	if first.Str("id") != replayed.Str("id") || count.Load() != 1 {
		t.Fatal("idempotent retry repeated transmission")
	}
	run := runClient(f, f.c, chain, ids.New(), api.ClientRunInput{Revision: 1, PreviousRunID: first.Str("id"), FromJSONPath: "$.record", IntoVariable: "record"}, 200)
	if run.Map()["chain_depth"] != float64(1) || forwarded.Load() != "invoice-4" {
		t.Fatal("chain did not use the selected authorized result")
	}
	f.c.Get("/http-client/collections/" + col + "/requests").Want(200)
	f.c.Get("/http-client/runs?request_id=" + chain).Want(200)
}

func TestClientGraphQL(t *testing.T) {
	var received atomic.Value
	f, col, dest, _ := clientFixture(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		received.Store(string(raw))
		_, _ = io.WriteString(w, `{"data":{"order":"found"}}`)
	})
	env := f.c.Post("/environments", map[string]string{"name": "GraphQL variables"}).Want(201).Str("id")
	f.c.Do("PUT", "/environments/"+env+"/client-variables", map[string]any{"revision": 1, "variables": map[string]string{"region": "eu"}}).Want(200)
	request := saveClientRequest(f, col, api.ClientRequestInput{Name: "Find order", DestinationID: dest, EnvironmentID: env, Method: "POST", Protocol: "graphql",
		GraphQLQuery: "query Find($order: String!, $region: String!) { order(id: $order, region: $region) }", OperationName: "Find", Variables: map[string]any{"order": "first"}})
	result := runClient(f, f.c, request, ids.New(), api.ClientRunInput{Revision: 1, Variables: map[string]any{"order": "updated"}}, 200)
	body, _ := received.Load().(string)
	if !strings.Contains(body, `"variables":{"order":"updated","region":"eu"}`) || !strings.Contains(body, `"operationName":"Find"`) ||
		result.Map()["environment_revision"] != float64(2) {
		t.Fatal("GraphQL wire payload changed")
	}
	f.c.Get("/http-client/runs/" + result.Str("id") + "/result").Want(200)
}

func TestClientSharedAuthProfile(t *testing.T) {
	var mu sync.Mutex
	var received []string
	var calls atomic.Int32
	f, col, dest, target := clientFixture(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		received = append(received, r.Header.Get("Authorization"))
		mu.Unlock()
		calls.Add(1)
		_, _ = io.WriteString(w, `{"ordinary":"`+r.Header.Get("Authorization")+`"}`)
	})
	env := f.c.Post("/environments", map[string]string{"name": "Request environment"}).Want(201).Str("id")
	credential := func(v string) map[string]string { return map[string]string{"type": "bearer", "token": v} }
	ref := f.c.Post("/environment-secrets", map[string]any{"name": "Shared", "environment_id": env, "auth": credential("first-shared-value")}).Want(201).Str("id")
	origin, _, _ := strings.Cut(target, "/hook")
	profile := map[string]any{"name": "Shared", "environment_id": env, "secret_id": ref, "secret_revision": 1, "origin": origin, "action": "http_client.run"}
	p := f.c.Post("/auth-profiles", profile).Want(201).Str("id")
	one := saveClientRequest(f, col, api.ClientRequestInput{Name: "One", DestinationID: dest, ProfileID: p, Method: "GET", Protocol: "rest"})
	two := saveClientRequest(f, col, api.ClientRequestInput{Name: "Two", DestinationID: dest, ProfileID: p, Method: "POST", Protocol: "rest"})
	token := f.c.Post("/tokens", map[string]any{"name": "use profile", "scopes": []string{"http-client:run", "http-client:read", "destinations:read", "auth-profiles:use"}}).Want(201).Str("secret")
	use := f.c.WithToken(token)
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT reject_client_audit CHECK(action<>'http_client.run') NOT VALID`)
	runClient(f, use, one, ids.New(), api.ClientRunInput{Revision: 1}, 503)
	if calls.Load() != 0 {
		t.Fatal("audit failure reached the receiver")
	}
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT reject_client_audit`)
	for _, id := range []string{one, two} {
		first := runClient(f, use, id, ids.New(), api.ClientRunInput{Revision: 1}, 200)
		if bytes.Contains(first.Raw, []byte("first-shared-value")) || first.Map()["profile_revision"] != float64(1) {
			t.Fatal("result provenance or projection changed")
		}
		use.Get("/http-client/runs/" + first.Str("id") + "/result").Want(403)
		reveal := f.c.Get("/http-client/runs/" + first.Str("id") + "/result").Want(200)
		if !bytes.Contains(reveal.Raw, []byte("first-shared-value")) {
			t.Fatal("authorized reveal lost the echo")
		}
	}
	f.c.Post("/environment-secrets/"+ref+"/rotate", map[string]any{"revision": 1, "auth": credential("rotated-shared-value")}).Want(200)
	profile["revision"], profile["secret_revision"] = 1, 2
	f.c.Patch("/auth-profiles/"+p, profile).Want(200)
	reloaded := use.Get("/http-client/collections/" + col + "/requests").Want(200)
	if bytes.Contains(reloaded.Raw, []byte("rotated-shared-value")) {
		t.Fatal("copied credential into saved definitions")
	}
	for _, id := range []string{one, two} {
		if r := runClient(f, use, id, ids.New(), api.ClientRunInput{Revision: 1}, 200); r.Map()["profile_revision"] != float64(2) {
			t.Fatal("request failed to use revised shared binding")
		}
	}
	f.c.Post("/auth-profiles/"+p+"/revoke", map[string]int{"revision": 2}).Want(200)
	for _, id := range []string{one, two} {
		runClient(f, use, id, ids.New(), api.ClientRunInput{Revision: 1}, 404)
	}
	if calls.Load() != 4 {
		t.Fatalf("receiver count = %d, expected four", calls.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(received, ",") != "Bearer first-shared-value,Bearer first-shared-value,Bearer rotated-shared-value,Bearer rotated-shared-value" {
		t.Fatal("profile was not applied at the receiver")
	}
}

func TestClientStreams(t *testing.T) {
	f, col, dest, _ := clientFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "websocket" {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			kind, data, err := conn.Read(ctx)
			if err == nil {
				_ = conn.Write(ctx, kind, data)
				_ = conn.Close(websocket.StatusNormalClosure, "done")
			}
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: update\ndata: first\ndata: second\n\n")
		w.(http.Flusher).Flush()
	})
	sse := saveClientRequest(f, col, api.ClientRequestInput{Name: "Events", DestinationID: dest, Method: "GET", Protocol: "sse"})
	ws := saveClientRequest(f, col, api.ClientRequestInput{Name: "WebSocket", DestinationID: dest, Method: "GET", Protocol: "websocket", Frames: []string{"hello"}})
	for _, c := range []struct{ id, term, data string }{{sse, "end_of_stream", "first\nsecond"}, {ws, "closed", "hello"}} {
		r := runClient(f, f.c, c.id, ids.New(), api.ClientRunInput{Revision: 1}, 200)
		var v api.ClientResult
		f.c.Get("/http-client/runs/" + r.Str("id") + "/result").Want(200).JSON(&v)
		if v.Termination != c.term || len(v.Frames) != 1 || v.Frames[0].Body.Data != c.data {
			t.Fatalf("stream result=%+v", v)
		}
	}
}

func TestClientInterchange(t *testing.T) {
	var seen atomic.Value
	f, _, dest, target := clientFixture(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen.Store(r.Method + " " + string(body))
		w.WriteHeader(204)
	})
	collection := `{"info":{"name":"Portable"},"event":[{"listen":"prerequest","script":{"exec":["throw 1"]}}],"item":[{"name":"Example","request":{"method":"POST","url":"{{base}}","header":[{"key":"X-Test","value":"one"},{"key":"X-Test","value":"two"}],"body":{"mode":"raw","raw":"{{message}}"}}}]}`
	environment, _ := json.Marshal(map[string]any{"values": []map[string]string{{"key": "base", "value": target}, {"key": "message", "value": "hello"}}})
	i := map[string]any{"format": "postman", "document": collection, "environment": string(environment), "destinations": map[string]string{target: dest}, "reviewed": true}
	loaded := f.c.Post("/http-client/import", i).Want(201)
	if !bytes.Contains(loaded.Raw, []byte("scripts")) {
		t.Fatal("unsupported script was not reported")
	}
	req := loaded.Map()["requests"].([]any)[0].(map[string]any)["id"].(string)
	path := "/http-client/requests/" + req + "/export"
	f.c.Post(path, map[string]any{"format": "curl", "revision": 1, "reviewed": false}).Want(403)
	for _, format := range []string{"curl", "postman"} {
		wire := f.c.Post(path, map[string]any{"format": format, "revision": 1, "reviewed": true}).Want(200).Str("document")
		i["format"], i["document"] = format, wire
		rep := f.c.Post("/http-client/import", i).Want(201).Map()["requests"].([]any)[0].(map[string]any)["id"].(string)
		runClient(f, f.c, rep, ids.New(), api.ClientRunInput{Revision: 1}, 200)
		if seen.Load() != "POST hello" {
			t.Fatal("interchange changed receiver behavior")
		}
	}
	i["format"], i["document"] = "curl", "curl --data-binary @/etc/hostname '"+target+"'"
	f.c.Post("/http-client/import", i).Want(422)
	in := `{"name":"Imported environment","values":[{"key":"version","value":"v2","enabled":true},{"key":"private","value":"fixture-secret-value","type":"secret"}]}`
	env := f.c.Post("/environments/import-postman", map[string]any{"document": in, "reviewed": true}).Want(201)
	id := env.Map()["environment"].(map[string]any)["id"].(string)
	if bytes.Contains(env.Raw, []byte("fixture-secret-value")) || !bytes.Contains(env.Raw, []byte("secret variable")) {
		t.Fatal("import retained a declared secret")
	}
	f.c.Post("/environments/"+id+"/export-postman", map[string]any{"revision": 2, "reviewed": false}).Want(403)
	wire := f.c.Post("/environments/"+id+"/export-postman", map[string]any{"revision": 2, "reviewed": true}).Want(200).Str("document")
	wire = strings.Replace(wire, "Imported environment", "Reimported environment", 1)
	again := f.c.Post("/environments/import-postman", map[string]any{"document": wire, "reviewed": true}).Want(201)
	variables := again.Map()["environment"].(map[string]any)["client_variables"].(map[string]any)
	if len(variables) != 1 || variables["version"] != "v2" {
		t.Fatal("environment roundtrip changed supported variables")
	}
}

func TestClientResultDisclosure(t *testing.T) {
	f, col, dest, _ := clientFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Echo", "fixture-frame-canary")
		_, _ = io.WriteString(w, "data: fixture-frame-canary\n\n")
	})
	request := saveClientRequest(f, col, api.ClientRequestInput{Name: "Projected stream", DestinationID: dest, Method: "GET", Protocol: "sse"})
	token := f.c.Post("/tokens", map[string]any{"name": "read client history", "scopes": []string{"http-client:run", "http-client:read", "destinations:read"}}).Want(201).Str("secret")
	use := f.c.WithToken(token)
	r := runClient(f, use, request, ids.New(), api.ClientRunInput{Revision: 1}, 200)
	path := "/http-client/runs/" + r.Str("id") + "/result"
	use.Get(path).Want(403)
	for _, response := range []*testutil.Resp{r, use.Get("/http-client/runs").Want(200)} {
		if bytes.Contains(response.Raw, []byte("fixture-frame-canary")) {
			t.Fatal("result leaked in ordinary response")
		}
	}
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT reject_client_result CHECK(action<>'http_client.result_reveal') NOT VALID`)
	f.c.Get(path).Want(503)
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT reject_client_result`)
	r = f.c.Get(path).Want(200)
	if !bytes.Contains(r.Raw, []byte("fixture-frame-canary")) {
		t.Fatal("audited reveal lost actual receiver evidence")
	}
	sqlExec(f, `UPDATE client_runs SET result_expires_at=clock_timestamp()-interval '1 second' WHERE request_id=$1`, request)
	f.c.Get(path).Want(404)
	if _, err := f.env.App.Store.Housekeeping(t.Context(), time.Hour, time.Hour); err != nil {
		t.Fatal(err)
	}
	if countRows(f, `SELECT count(*) FROM client_runs WHERE request_id=$1 AND result_ciphertext IS NULL AND retained_bytes=0`, request) != 1 {
		t.Fatal("result retention did not purge the protected bytes")
	}
}

func TestClientStreamsCancellationAndFrameLimit(t *testing.T) {
	connected := make(chan struct{}, 1)
	f, col, dest, _ := clientFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if r.Header.Get("X-Stream-Scenario") == "cancel" {
			_, _ = io.WriteString(w, "data: received before cancel\n\n")
			w.(http.Flusher).Flush()
			connected <- struct{}{}
			<-r.Context().Done()
			return
		}
		for range 20 {
			_, _ = io.WriteString(w, "data: repeated\n\n")
		}
	})
	limited := saveClientRequest(f, col, api.ClientRequestInput{Name: "Frame limit", DestinationID: dest, Method: "GET", Protocol: "sse"})
	run := runClient(f, f.c, limited, ids.New(), api.ClientRunInput{Revision: 1}, 200)
	var result api.ClientResult
	f.c.Get("/http-client/runs/" + run.Str("id") + "/result").Want(200).JSON(&result)
	if result.Termination != "frame_limit" || len(result.Frames) != 16 {
		t.Fatal("frame limit was not enforced at receiver")
	}
	request := saveClientRequest(f, col, api.ClientRequestInput{Name: "Cancelled", DestinationID: dest, Method: "GET", Protocol: "sse",
		Headers: []api.Header{{Name: "X-Stream-Scenario", Value: "cancel"}}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.env.BaseURL+"/api/v1/http-client/requests/"+request+"/run", strings.NewReader(`{"revision":1}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", ids.New())
	req.Header.Set("X-WrongEndpoint-Workspace", f.c.Workspace)
	done := make(chan error, 1)
	go func() {
		res, err := f.c.HTTP.Do(req)
		if res != nil {
			res.Body.Close()
		}
		done <- err
	}()
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("stream peer was not connected")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("client cancellation did not return")
	}
	var runID string
	testutil.Eventually(t, 5*time.Second, "cancelled stream result retained", func() bool {
		return f.env.App.Pool.QueryRow(t.Context(), `SELECT id FROM client_runs WHERE request_id=$1 AND result_ciphertext IS NOT NULL`, request).Scan(&runID) == nil
	})
	f.c.Get("/http-client/runs/" + runID + "/result").Want(200).JSON(&result)
	if result.Termination != "cancelled" {
		t.Fatalf("unexpected terminal reason: %q", result.Termination)
	}
}
