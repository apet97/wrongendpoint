package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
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
			w.Header().Set("X-Fixture-Handshake", "audited-canary")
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
		if c.id == ws && (v.CloseCode != 1000 || !slices.Contains(v.Headers, api.Header{Name: "X-Fixture-Handshake", Value: "audited-canary"})) {
			t.Fatal("WebSocket handshake or close code was lost")
		}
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
	col := loaded.Map()["collection"].(map[string]any)["id"].(string)
	reviewPath := "/http-client/collections/" + col + "/export-review"
	destinationRevision := f.c.Get(reviewPath).Want(200).Map()["items"].([]any)[0].(map[string]any)["destination_revision"]
	f.c.Post(path, map[string]any{"format": "curl", "revision": 1, "destination_revision": destinationRevision, "reviewed": false}).Want(403)
	for _, format := range []string{"curl", "postman"} {
		wire := f.c.Post(path, map[string]any{"format": format, "revision": 1, "destination_revision": destinationRevision, "reviewed": true}).Want(200).Str("document")
		i["format"], i["document"] = format, wire
		rep := f.c.Post("/http-client/import", i).Want(201).Map()["requests"].([]any)[0].(map[string]any)["id"].(string)
		runClient(f, f.c, rep, ids.New(), api.ClientRunInput{Revision: 1}, 200)
		if seen.Load() != "POST hello" {
			t.Fatal("interchange changed receiver behavior")
		}
	}
	saveClientRequest(f, col, api.ClientRequestInput{Name: "Second item", DestinationID: dest, Protocol: "rest", Method: "PATCH", Body: "second"})
	saveClientRequest(f, col, api.ClientRequestInput{Name: "Stream item", DestinationID: dest, Protocol: "sse", Method: "GET"})
	review := f.c.Get(reviewPath).Want(200).Str("fingerprint")
	exportPath := "/http-client/collections/" + col + "/export"
	reviewed := map[string]any{"fingerprint": review, "reviewed": true}
	exported := f.c.Post(exportPath, reviewed).Want(200)
	if !bytes.Contains(exported.Raw, []byte("Stream item was omitted")) {
		t.Fatal("missing portability loss")
	}
	i["format"], i["document"] = "postman", exported.Str("document")
	items := f.c.Post("/http-client/import", i).Want(201).Map()["requests"].([]any)
	if len(items) != 2 {
		t.Fatalf("wrong number of portable items: %d", len(items))
	}
	for _, item := range items {
		request := item.(map[string]any)
		runClient(f, f.c, request["id"].(string), ids.New(), api.ClientRunInput{Revision: 1}, 200)
		want := "POST hello"
		if request["name"] == "Second item" {
			want = "PATCH second"
		}
		if seen.Load() != want {
			t.Fatalf("reimport transmitted %v, want %s", seen.Load(), want)
		}
	}
	f.c.Patch("/destinations/"+dest, map[string]any{"url": target + "&edited=1"}).Want(200)
	f.c.Post(exportPath, reviewed).Want(409)
	f.c.Post(path, map[string]any{"format": "curl", "revision": 1, "destination_revision": destinationRevision, "reviewed": true}).Want(409)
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
		switch r.Header.Get("X-Stream-Scenario") {
		case "cancel":
			_, _ = io.WriteString(w, "data: received before cancel\n\n")
			w.(http.Flusher).Flush()
			fallthrough
		case "cancel_before_headers":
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
	for _, scenario := range []string{"cancel", "cancel_before_headers"} {
		t.Run(scenario, func(t *testing.T) {
			request := saveClientRequest(f, col, api.ClientRequestInput{Name: "Cancelled", DestinationID: dest, Method: "GET", Protocol: "sse",
				Headers: []api.Header{{Name: "X-Stream-Scenario", Value: scenario}}})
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
			var cancelled api.ClientResult
			f.c.Get("/http-client/runs/" + runID + "/result").Want(200).JSON(&cancelled)
			if cancelled.Termination != "cancelled" || scenario == "cancel_before_headers" && (cancelled.Status != 0 || cancelled.ErrorKind != "canceled") {
				t.Fatalf("unexpected terminal reason: %q", cancelled.Termination)
			}
		})
	}
}

func TestClientSharedAuthProfileApprovalBindings(t *testing.T) {
	var sends atomic.Int32
	f, col, dest, target := clientFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		sends.Add(1)
		w.WriteHeader(204)
	})
	admin := invite(t, f.env, f.c, "client-approver@example.org", "admin")
	env := f.c.Post("/environments", map[string]string{"name": "Reviewed variables"}).Want(201).Str("id")
	credential := func(v string) map[string]string { return map[string]string{"type": "bearer", "token": v} }
	secret := f.c.Post("/environment-secrets", map[string]any{"name": "Reviewed secret", "environment_id": env, "auth": credential("first")}).Want(201).Str("id")
	origin, _, _ := strings.Cut(target, "/hook")
	fields := map[string]any{"name": "Reviewed auth", "environment_id": env, "secret_id": secret, "secret_revision": 1, "origin": origin, "action": "http_client.run"}
	profile := f.c.Post("/auth-profiles", fields).Want(201).Str("id")
	definition := api.ClientRequestInput{Name: "Approved request", EnvironmentID: env, ProfileID: profile, DestinationID: dest, Protocol: "rest", Method: "POST", Body: "{{ pinned.message }}"}
	req := saveClientRequest(f, col, definition)
	f.c.Do("PUT", "/environments/"+env+"/client-variables", map[string]any{"revision": 1, "variables": map[string]string{"message": "reviewed"}}).Want(200)
	token := f.c.Post("/tokens", map[string]any{"name": "HTTP agent", "approval_required": true,
		"scopes": []string{"http-client:run", "http-client:read", "destinations:read", "auth-profiles:use"}}).Want(201)
	client := f.c.WithToken(token.Str("secret"))
	path := "/http-client/requests/" + req + "/run"
	body := api.ClientRunInput{Revision: 1}
	review := func() map[string]any {
		snapshot := admin.Get("/agent-approvals/revision?client_request_id=" + req + "&client_request_revision=1").Want(200).Map()
		return map[string]any{"actor_kind": "token", "actor_id": token.Str("id"), "operation": "run-client-request",
			"path": path, "request_body": `{"revision":1}`, "budget": 1, "revision": snapshot["revision"], "client_binding": snapshot["client_binding"]}
	}
	approve := func(snapshot map[string]any) {
		nonce := admin.Post("/agent-approvals", snapshot).Want(200).Str("nonce")
		client.Headers = map[string]string{"Idempotency-Key": ids.New(), "X-WrongEndpoint-Approval": nonce}
	}
	missing := review()
	delete(missing, "client_binding")
	admin.Post("/agent-approvals", missing).Want(422)
	approve(review())
	client.Post(path, body).Want(200)
	for _, edit := range []func(){
		func() {
			f.c.Do("PUT", "/environments/"+env+"/client-variables", map[string]any{"revision": 2, "variables": map[string]string{"message": "changed"}}).Want(200)
		},
		func() {
			fields["revision"] = 1
			fields["name"] = "Revised auth"
			f.c.Patch("/auth-profiles/"+profile, fields).Want(200)
		},
		func() {
			f.c.Post("/environment-secrets/"+secret+"/rotate", map[string]any{"revision": 1, "auth": credential("second")}).Want(200)
			fields["revision"], fields["secret_revision"] = 2, 2
			f.c.Patch("/auth-profiles/"+profile, fields).Want(200)
		},
	} {
		snapshot := review()
		approve(snapshot)
		edit()
		client.Post(path, body).Want(403)
		// A fresh workspace revision must not make the old reviewed
		// dependency binding eligible for a new nonce.
		snapshot["revision"] = review()["revision"]
		admin.Post("/agent-approvals", snapshot).Want(409)
	}
	approve(review())
	definition.Body = "edited saved request"
	f.c.Do("PUT", "/http-client/requests/"+req, struct {
		api.ClientRequestInput
		Revision int64 `json:"revision"`
	}{definition, 1}).Want(200)
	client.Post(path, body).Want(409)
	if sends.Load() != 1 {
		t.Fatalf("stale approvals allowed additional sends: %d", sends.Load())
	}
}

func TestClientSharedAuthProfileApprovalEditRace(t *testing.T) {
	for _, editFirst := range []bool{false, true} {
		name := "run_wins"
		if editFirst {
			name = "edit_wins"
		}
		t.Run(name, func(t *testing.T) {
			var dispatched atomic.Int32
			f, col, dest, _ := clientFixture(t, func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != "reviewed" {
					t.Error("receiver did not get the reviewed request body")
				}
				dispatched.Add(1)
				w.WriteHeader(204)
			})
			admin := invite(t, f.env, f.c, "request-edit-approver@example.org", "admin")
			definition := api.ClientRequestInput{Name: "Reviewed request", DestinationID: dest, Protocol: "rest", Method: "POST", Body: "reviewed"}
			id := saveClientRequest(f, col, definition)
			path := "/http-client/requests/" + id
			token := f.c.Post("/tokens", map[string]any{"name": "Approved runner", "approval_required": true,
				"scopes": []string{"http-client:run", "http-client:read", "destinations:read"}}).Want(201)
			review := admin.Get("/agent-approvals/revision?client_request_id=" + id + "&client_request_revision=1").Want(200).Map()
			nonce := admin.Post("/agent-approvals", map[string]any{
				"actor_kind": "token", "actor_id": token.Str("id"), "operation": "run-client-request",
				"path": path + "/run", "request_body": `{"revision":1}`, "budget": 1, "revision": review["revision"],
				"client_binding": review["client_binding"],
			}).Want(200).Str("nonce")
			client := f.c.WithToken(token.Str("secret"))
			client.Headers = map[string]string{"Idempotency-Key": ids.New(), "X-WrongEndpoint-Approval": nonce}
			gate, err := f.env.App.Pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer gate.Rollback(context.WithoutCancel(t.Context()))
			if _, err := gate.Exec(t.Context(), "LOCK TABLE audit_log IN SHARE MODE"); err != nil {
				t.Fatal(err)
			}
			editDone, runDone := make(chan *testutil.Resp, 1), make(chan *testutil.Resp, 1)
			definition.Body = "edited"
			edit := func() {
				go func() {
					editDone <- f.c.Do("PUT", path, struct {
						api.ClientRequestInput
						Revision int64 `json:"revision"`
					}{definition, 1})
				}()
			}
			run := func() { go func() { runDone <- client.Post(path+"/run", api.ClientRunInput{Revision: 1}) }() }
			first, second := run, edit
			if editFirst {
				first, second = edit, run
			}
			first()
			// The audit gate pauses the winner while it holds its row locks.
			// Check the actual wait graph before releasing either request.
			var firstPID int
			testutil.Eventually(t, 5*time.Second, "first request blocked on its audit", func() bool {
				firstPID = countRows(f, `SELECT coalesce(max(pid),0) FROM pg_stat_activity WHERE datname=current_database()
					AND $1::int=ANY(pg_blocking_pids(pid)) AND query LIKE 'INSERT INTO audit_log%'`, gate.Conn().PgConn().PID())
				return firstPID != 0
			})
			second()
			testutil.Eventually(t, 5*time.Second, "second request blocked behind the first", func() bool {
				return countRows(f, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database()
					AND $1::int=ANY(pg_blocking_pids(pid))`, firstPID) == 1
			})
			if err := gate.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			select {
			case resp := <-editDone:
				if resp.Want(200).Map()["revision"] != float64(2) {
					t.Fatal("edit did not commit the next revision")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("saved request edit remained blocked")
			}
			status, sends := 200, int32(1)
			if editFirst {
				status, sends = 409, 0
			}
			select {
			case resp := <-runDone:
				resp.Want(status)
			case <-time.After(5 * time.Second):
				t.Fatal("approved run remained blocked")
			}
			if dispatched.Load() != sends {
				t.Fatalf("receiver saw %d sends, want %d", dispatched.Load(), sends)
			}
		})
	}
}

func TestClientCollectionProtectedChainReceiverAndCompleteness(t *testing.T) {
	var secondPeerHits atomic.Int32
	var partial atomic.Bool
	f, col, dest, _ := clientFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		if partial.Load() {
			w.Header().Set("Content-Length", "200")
		}
		_, _ = io.WriteString(w, `{"value":"protected-fixture"}`)
	})
	read := saveClientRequest(f, col, api.ClientRequestInput{Name: "Source", DestinationID: dest, Protocol: "rest", Method: "GET"})
	write := saveClientRequest(f, col, api.ClientRequestInput{Name: "Chain", DestinationID: dest, Protocol: "rest", Method: "POST", Body: "{{ pinned.value }}"})
	in := api.ClientRunInput{Revision: 1, FromJSONPath: "$.value", IntoVariable: "value"}
	partial.Store(true)
	in.PreviousRunID = runClient(f, f.c, read, ids.New(), api.ClientRunInput{Revision: 1}, 200).Str("id")
	runClient(f, f.c, write, ids.New(), in, 422)
	partial.Store(false)
	in.PreviousRunID = runClient(f, f.c, read, ids.New(), api.ClientRunInput{Revision: 1}, 200).Str("id")
	var proof atomic.Value
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Wrongendpoint-Verification-Request") == "1" {
			w.Header().Set("X-Wrongendpoint-Verification", proof.Load().(string))
		} else {
			secondPeerHits.Add(1)
		}
		w.WriteHeader(204)
	}))
	defer other.Close()
	f.c.Patch("/destinations/"+dest, map[string]any{"url": other.URL, "auth": map[string]string{"type": "none"}}).Want(200)
	proof.Store(f.c.Get("/destinations/" + dest).Want(200).Str("verification_code"))
	f.c.Post("/destinations/"+dest+"/verify", nil).Want(200)
	runClient(f, f.c, write, ids.New(), in, 409)
	if secondPeerHits.Load() != 0 {
		t.Fatal("receiver edit forwarded a protected result to a different peer")
	}
}

func TestClientResultDisclosureChainScopeRecheckedAtReservation(t *testing.T) {
	var sends atomic.Int32
	f, col, dest, _ := clientFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		sends.Add(1)
		_, _ = io.WriteString(w, `{"value":"protected-fixture"}`)
	})
	read := saveClientRequest(f, col, api.ClientRequestInput{Name: "Read", DestinationID: dest, Protocol: "rest", Method: "GET"})
	write := saveClientRequest(f, col, api.ClientRequestInput{Name: "Write", DestinationID: dest, Protocol: "rest", Method: "POST", Body: "{{ pinned.value }}"})
	previous := runClient(f, f.c, read, ids.New(), api.ClientRunInput{Revision: 1}, 200).Str("id")
	scopes := []string{"http-client:run", "http-client:read", "destinations:read", "receiver-results:reveal"}
	token := f.c.Post("/tokens", map[string]any{"name": "Chaining agent", "scopes": scopes}).Want(201)
	client := f.c.WithToken(token.Str("secret"))
	client.Headers = map[string]string{"Idempotency-Key": ids.New()}
	tx, err := f.env.App.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.WithoutCancel(t.Context()))
	if _, err := tx.Exec(t.Context(), "LOCK TABLE audit_log IN SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	in := api.ClientRunInput{Revision: 1, PreviousRunID: previous, FromJSONPath: "$.value", IntoVariable: "value"}
	done := make(chan *testutil.Resp, 1)
	go func() { done <- client.Post("/http-client/requests/"+write+"/run", in) }()
	testutil.Eventually(t, 3*time.Second, "protected chain waiting after entry permission check", func() bool {
		return countRows(f, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database()
			AND wait_event_type='Lock' AND query LIKE 'INSERT INTO audit_log%'`) > 0
	})
	sqlExec(f, `UPDATE api_tokens SET scopes=array_remove(scopes,'receiver-results:reveal') WHERE id=$1`, token.Str("id"))
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case denied := <-done:
		denied.Want(403)
	case <-time.After(5 * time.Second):
		t.Fatal("chain request remained blocked")
	}
	if sends.Load() != 1 {
		t.Fatal("protected chain sent after scope revocation")
	}
}

func TestClientStreamsLimitsAndHandshakeDisclosure(t *testing.T) {
	var mode atomic.Int32
	f, col, dest, _ := clientFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "websocket" {
			w.Header().Set("X-Fixture-Handshake", "ordinary-handshake-canary")
			if mode.Load() == 1 {
				w.WriteHeader(400)
				return
			}
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			ctx, cancel := context.WithTimeout(r.Context(), time.Second)
			defer cancel()
			switch mode.Load() {
			case 3:
				_ = conn.Close(websocket.StatusPolicyViolation, "fixture policy close")
				return
			case 4:
				return
			}
			_ = conn.Write(ctx, websocket.MessageText, bytes.Repeat([]byte("x"), 9<<10))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+strings.Repeat("x", 9<<10)+"\n\n")
	})
	ws := saveClientRequest(f, col, api.ClientRequestInput{Name: "WS", DestinationID: dest, Protocol: "websocket", Method: "GET"})
	sse := saveClientRequest(f, col, api.ClientRequestInput{Name: "SSE", DestinationID: dest, Protocol: "sse", Method: "GET"})
	for index, item := range []struct {
		id, termination string
		handshake       bool
		close           int
	}{
		{ws, "frame_size_limit", true, 0}, {ws, "handshake_rejected", true, 0}, {sse, "frame_size_limit", false, 0},
		{ws, "peer_closed", true, 1008}, {ws, "disconnected", true, 0},
	} {
		mode.Store(int32(index))
		run := runClient(f, f.c, item.id, ids.New(), api.ClientRunInput{Revision: 1}, 200)
		if bytes.Contains(run.Raw, []byte("ordinary-handshake-canary")) {
			t.Fatal("ordinary run revealed a handshake header")
		}
		var result api.ClientResult
		f.c.Get("/http-client/runs/" + run.Str("id") + "/result").Want(200).JSON(&result)
		closeMatches := result.CloseCode == item.close || item.termination == "disconnected" && result.CloseCode == 1006
		if result.Termination != item.termination || !closeMatches || len(result.Frames) != 0 ||
			slices.Contains(result.Headers, api.Header{Name: "X-Fixture-Handshake", Value: "ordinary-handshake-canary"}) != item.handshake {
			t.Fatalf("unexpected audited stream evidence: %+v", result)
		}
	}
}

func TestClientStreamsMixedSSELineEndings(t *testing.T) {
	f, col, dest, _ := clientFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range []string{"\ufeffevent: change\rdata: first\rdata: second\r\r", "data: third\r", "\n\r", "\ndata: fourth\n\n"} {
			_, _ = io.WriteString(w, chunk)
			w.(http.Flusher).Flush()
		}
	})
	id := saveClientRequest(f, col, api.ClientRequestInput{Name: "SSE line endings", DestinationID: dest, Protocol: "sse", Method: "GET"})
	run := runClient(f, f.c, id, ids.New(), api.ClientRunInput{Revision: 1}, 200)
	var result api.ClientResult
	f.c.Get("/http-client/runs/" + run.Str("id") + "/result").Want(200).JSON(&result)
	if result.Termination != "end_of_stream" || len(result.Frames) != 3 ||
		result.Frames[0].Type != "change" || result.Frames[0].Body.Data != "first\nsecond" ||
		result.Frames[1].Body.Data != "third" || result.Frames[2].Body.Data != "fourth" {
		t.Fatalf("SSE line endings changed the frames: %+v", result)
	}
}
