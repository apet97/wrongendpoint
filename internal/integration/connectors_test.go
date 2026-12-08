package integration

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

type connectorFixture struct {
	*fixture
	key ed25519.PrivateKey
}

func connectorTest(t *testing.T, configure ...func(*testutilConfig)) *connectorFixture {
	t.Helper()
	public, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) {
		c.DestinationAttestationKey = public
		for _, fn := range configure {
			fn(c)
		}
	}})
	return &connectorFixture{f, key}
}

func (f *connectorFixture) binding(action, target string) connectors.Binding {
	f.t.Helper()
	u, err := url.Parse(target)
	if err != nil || u.Hostname() != "127.0.0.1" {
		f.t.Fatal("expected isolated loopback receiver")
	}
	var generation string
	if err := f.env.App.Store.Pool.QueryRow(f.t.Context(), `SELECT coalesce(generation,bootstrap_generation)::text FROM execution_cutover`).Scan(&generation); err != nil {
		f.t.Fatal(err)
	}
	return connectors.Binding{ConnectorBinding: api.ConnectorBinding{ID: ids.New(), Name: action, Action: action, Version: 1, ExpiresAt: time.Now().Add(time.Hour).UTC()},
		Purpose: "connector.binding", WorkspaceID: f.c.Workspace, Generation: generation, Target: target, Peer: u.Hostname()}
}

func (f *connectorFixture) proof(b connectors.Binding) map[string]string {
	f.t.Helper()
	return signConnectorDocument(f.t, f.key, b)
}

func signConnectorDocument(t testing.TB, key ed25519.PrivateKey, document any) map[string]string {
	t.Helper()
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := json.Marshal(map[string][]byte{"payload": raw, "signature": ed25519.Sign(key, raw)})
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{"evidence": string(envelope)}
}

func (f *connectorFixture) secret(b *connectors.Binding, a api.DestinationAuth) {
	f.t.Helper()
	b.EnvironmentID = f.c.Post("/environments", map[string]string{"name": "Connector " + b.ID}).Want(201).Str("id")
	body := map[string]any{"environment_id": b.EnvironmentID, "name": "Fixture reference", "auth": a}
	b.SecretID = f.c.Post("/environment-secrets", body).Want(201).Str("id")
	b.SecretRevision = 1
}

func invocations(b connectors.Binding) string {
	return "/connectors/" + b.ID + "/invocations"
}

func spec(b connectors.Binding, input api.ConnectorInput) api.ConnectorInvocation {
	return api.ConnectorInvocation{Action: b.Action, Version: b.Version, Input: input}
}

func textValue(s string) *string { return &s }

func (f *connectorFixture) invoke(b connectors.Binding, key string, input api.ConnectorInput) *testutil.Resp {
	f.t.Helper()
	client := *f.c
	client.Headers = map[string]string{"Idempotency-Key": key}
	return client.Post(invocations(b), spec(b, input))
}

func (f *connectorFixture) assertReceipt(b connectors.Binding, r *testutil.Resp, status string) {
	f.t.Helper()
	r.Want(200)
	id := r.Str("id")
	if r.Str("status") != status || r.Str("binding_id") != b.ID || r.Str("action") != b.Action || r.Str("transmission_id") == "" {
		f.t.Fatalf("expected a %s protected receipt for %s: %s", status, b.Action, r.Raw)
	}
	if countRows(f.fixture, `SELECT count(*) FROM deliveries d JOIN delivery_attempts a ON
		(a.workspace_id,a.delivery_id)=(d.workspace_id,d.id) WHERE d.id=$1 AND d.connector_id=$2
		AND d.attempt_count=1 AND a.transmission_reserved_at IS NOT NULL AND a.transmission_protected
		AND a.response_body IS NULL AND a.response_status IS NULL AND a.remote_addr=''
		AND coalesce(a.response_headers,'[]'::jsonb)='[]'::jsonb AND coalesce(a.request_headers,'[]'::jsonb)='[]'::jsonb`, id, b.ID) != 1 {
		f.t.Fatal("expected one protected authorization in the shared attempt ledger")
	}
	if countRows(f.fixture, `SELECT count(*) FROM audit_log WHERE action='connector.invoke' AND target_id=$1
		AND detail->>'invocation_id'=$2`, b.ID, id) != 1 {
		f.t.Fatal("missing mandatory invocation audit")
	}
	var receipts api.Page[api.ConnectorReceipt]
	f.c.Get(invocations(b)).Want(200).JSON(&receipts)
	if len(receipts.Items) == 0 || receipts.Items[0].ID != id || receipts.Items[0].Status != status {
		f.t.Fatalf("receipt did not persist: %+v", receipts)
	}
}

func (f *connectorFixture) deniedInOtherWorkspace(b connectors.Binding, input api.ConnectorInput) {
	f.t.Helper()
	ws := f.c.Post("/workspaces", map[string]string{"name": "Separate workspace"}).Want(201).Str("id")
	other := *f.c
	other.Workspace = ws
	other.Headers = map[string]string{"Idempotency-Key": ids.New()}
	other.Get(invocations(b)).Want(404)
	other.Post(invocations(b), spec(b, input)).Want(404)
}

func TestConnectorCatalog(t *testing.T) {
	f := connectorTest(t)
	var actions []api.ConnectorAction
	f.c.Get("/connector-actions").Want(200).JSON(&actions)
	want := map[string]bool{"http.post": true, "postgres.insert": true, "kafka.produce": true, "nats.publish": true, "mqtt.publish": true, "amqp.publish": true,
		"s3.put": true, "smtp.send": true, "slack.webhook": true, "pumble.webhook": true, "teams.webhook": true, "discord.webhook": true}
	for _, d := range actions {
		if !want[d.ID] || d.Version != 1 || d.Acknowledgement == "" || len(d.Fields) == 0 {
			t.Fatalf("unexpected catalog action %+v", d)
		}
		delete(want, d.ID)
	}
	if len(want) != 0 {
		t.Fatalf("missing actions: %v", want)
	}
	token := f.c.Post("/tokens", map[string]any{"name": "http only", "scopes": []string{"connectors:read", "connectors:invoke", "connectors:http"}}).Want(201).Str("secret")
	use := f.c.WithToken(token)
	use.Get("/connector-actions").Want(200).JSON(&actions)
	if len(actions) != 1 || actions[0].ID != "http.post" {
		t.Fatalf("discovery leaked ungranted actions: %+v", actions)
	}

	var visits atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { visits.Add(1); w.WriteHeader(204) }))
	defer sink.Close()
	b := f.binding("http.post", sink.URL+"/approved")
	input := api.ConnectorInput{Payload: textValue("request")}
	f.invoke(b, "no-proof", input).Want(404)
	f.c.Post("/connectors", map[string]string{"evidence": "unsigned"}).Want(422)
	proof := f.proof(b)
	proof["evidence"] = strings.Replace(proof["evidence"], "\"signature\":\"", "\"signature\":\"i", 1)
	f.c.Post("/connectors", proof).Want(422)
	f.c.Post("/connectors", f.proof(b)).Want(201)
	changed := spec(b, input)
	changed.Version++
	use.Headers = map[string]string{"Idempotency-Key": "wrong-version"}
	use.Post(invocations(b), changed).Want(422)
	use.Post(invocations(b), map[string]any{"action": b.Action, "version": b.Version, "input": map[string]string{"payload": "request", "target": sink.URL + "/changed"}}).Want(422)
	noAction := f.c.Post("/tokens", map[string]any{"name": "no action grant", "scopes": []string{"connectors:read", "connectors:invoke"}}).Want(201).Str("secret")
	denied := f.c.WithToken(noAction)
	denied.Headers = use.Headers
	denied.Post(invocations(b), spec(b, input)).Want(404)
	f.deniedInOtherWorkspace(b, input)
	f.c.Delete("/connectors/" + b.ID).Want(204)
	f.c.Post("/connectors", f.proof(b)).Want(409)
	f.invoke(b, "revoked", input).Want(409)
	if visits.Load() != 0 || countRows(f.fixture, `SELECT count(*) FROM deliveries WHERE connector_id IS NOT NULL`) != 0 {
		t.Fatal("denial left a receiver effect or invocation")
	}
}

func TestHTTPActionAndConnectorDisclosure(t *testing.T) {
	f := connectorTest(t)
	const secret = "fixture-private-http-auth"
	var visits atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		visits.Add(1)
		body, _ := io.ReadAll(r.Body)
		if r.Method != "POST" || r.URL.Path != "/approved" || string(body) != "fixture body" || r.Header.Get("Authorization") != "Bearer "+secret {
			t.Error("unexpected HTTP receiver request")
		}
		w.Header().Set("X-Receiver", secret)
		w.WriteHeader(201)
		_, _ = w.Write([]byte(secret))
	}))
	defer sink.Close()
	b := f.binding("http.post", sink.URL+"/approved")
	f.secret(&b, api.DestinationAuth{Type: "bearer", Token: secret})
	f.c.Post("/connectors", f.proof(b)).Want(201)
	input := api.ConnectorInput{Payload: textValue("fixture body")}
	sk := ids.New()
	r := f.invoke(b, sk, input)
	f.assertReceipt(b, r, "acknowledged")
	if bytes.Contains(r.Raw, []byte(secret)) || bytes.Contains(f.c.Get(invocations(b)).Want(200).Raw, []byte(secret)) {
		t.Fatal("protected echo was projected")
	}
	if again := f.invoke(b, sk, input).Want(200); again.Str("id") != r.Str("id") {
		t.Fatal("retry did not recover the original operation")
	}
	f.invoke(b, sk, api.ConnectorInput{Payload: textValue("different request")}).Want(409)
	sqlExec(f.fixture, `ALTER TABLE audit_log ADD CONSTRAINT connector_fail_audit CHECK(action<>'connector.invoke') NOT VALID`)
	f.invoke(b, "audit-denial", input).Want(503)
	sqlExec(f.fixture, `ALTER TABLE audit_log DROP CONSTRAINT connector_fail_audit`)
	f.c.Post("/environment-secrets/"+b.SecretID+"/rotate", map[string]any{"revision": 1, "auth": api.DestinationAuth{Type: "bearer", Token: "replacement"}}).Want(200)
	f.invoke(b, "rotated", input).Want(409)
	f.invoke(b, sk, input).Want(200)
	if visits.Load() != 1 {
		t.Fatal("authorization, audit failure, or replay repeated the original HTTP effect")
	}
}

func TestConnectorWireRetryHTTPAction(t *testing.T) {
	f := connectorTest(t)
	var visits, pooledVisits atomic.Int32
	pooledPeers := make(chan string, 3)
	peers := make(chan string, 2)
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Idempotency-Key") != "caller-can-replay" || r.Header.Get("X-Idempotency-Key") != "alternate" {
			t.Error("receiver replayability headers missing")
		}
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/pooled-control" {
			select {
			case pooledPeers <- r.RemoteAddr:
			default:
			}
			if pooledVisits.Add(1) != 2 {
				w.WriteHeader(204)
				return
			}
			dropHTTPResponse(t, w)
			return
		}
		select {
		case peers <- r.RemoteAddr:
		default:
		}
		if visits.Add(1) == 1 {
			w.WriteHeader(204)
			return
		}
		dropHTTPResponse(t, w)
	}))
	defer sink.Close()

	// A control uses a real warm HTTP/1 connection. The receiver consumes
	// the request before dropping its response, causing net/http to resend
	// this empty replayable POST. Production must avoid that path.
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	control := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	var reused atomic.Bool
	for range 2 {
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
			if info.Reused {
				reused.Store(true)
			}
		}})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, sink.URL+"/pooled-control", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Idempotency-Key", "caller-can-replay")
		req.Header.Set("X-Idempotency-Key", "alternate")
		resp, err := control.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 204 {
			t.Fatalf("unexpected control status %d", resp.StatusCode)
		}
	}
	if pooledVisits.Load() != 3 || !reused.Load() {
		t.Fatal("control did not resend after losing a response on a reused connection")
	}
	warm, lost, retry := <-pooledPeers, <-pooledPeers, <-pooledPeers
	if warm != lost || lost == retry {
		t.Fatal("control did not lose the response on the original pooled socket")
	}

	b := f.binding("http.post", sink.URL)
	f.c.Post("/connectors", f.proof(b)).Want(201)
	input := api.ConnectorInput{Payload: textValue(""), ReplayHeader: textValue("caller-can-replay"), XReplayHeader: textValue("alternate")}
	f.assertReceipt(b, f.invoke(b, "first", input), "acknowledged")
	r := f.invoke(b, "lost", input)
	f.assertReceipt(b, r, "held")
	if again := f.invoke(b, "lost", input).Want(200); again.Str("id") != r.Str("id") || again.Str("status") != "held" || visits.Load() != 2 {
		t.Fatal("lost HTTP response was retried")
	}
	if first, second := <-peers, <-peers; first == second {
		t.Fatal("the unsafe request reused the warm HTTP connection")
	}
	if countRows(f.fixture, `SELECT transmissions::integer FROM workspace_transmission_budget WHERE workspace_id=$1 AND transmissions=2`, f.c.Workspace) != 2 {
		t.Fatal("expected exactly two send reservations")
	}
}

func dropHTTPResponse(t testing.TB, w http.ResponseWriter) {
	t.Helper()
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	_ = conn.Close()
}

func TestConnectorCatalogProtectedListenerPort(t *testing.T) {
	var visits atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		visits.Add(1)
		w.WriteHeader(204)
	}))
	defer sink.Close()
	f := connectorTest(t, func(c *testutilConfig) { c.ListenAddr = sink.Listener.Addr().String() })
	host, port, err := net.SplitHostPort(sink.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	for _, spelling := range []string{port, "0" + port} {
		b := f.binding("http.post", "http://"+net.JoinHostPort(host, spelling))
		f.c.Post("/connectors", f.proof(b)).Want(422)
		f.invoke(b, "listener-"+spelling, api.ConnectorInput{Payload: textValue("")}).Want(404)
	}
	if visits.Load() != 0 {
		t.Fatal("a protected listener received connector traffic")
	}
}

func TestConnectorCatalogRenewalAndRetention(t *testing.T) {
	f := connectorTest(t)
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { dropHTTPResponse(t, w) }))
	defer sink.Close()
	b := f.binding("http.post", sink.URL)
	f.c.Post("/connectors", f.proof(b)).Want(201)
	sqlExec(f.fixture, `INSERT INTO connector_bindings(id,workspace_id,action,version,name,generation,issuer,document,expires_at)
		SELECT gen_random_uuid(),workspace_id,action,version,name,generation,issuer,document,expires_at
		FROM connector_bindings CROSS JOIN generate_series(1,199) WHERE id=$1`, b.ID)
	replacement := f.binding("http.post", sink.URL)
	f.c.Post("/connectors", f.proof(replacement)).Want(422)
	f.c.Delete("/connectors/" + b.ID).Want(204)
	f.c.Post("/connectors", f.proof(b)).Want(409)
	f.c.Post("/connectors", f.proof(replacement)).Want(201)
	r := f.invoke(replacement, "retained", api.ConnectorInput{Payload: textValue("")})
	f.assertReceipt(replacement, r, "held")
	sqlExec(f.fixture, `UPDATE connector_bindings SET expires_at=now()-interval '25 hours' WHERE id IN ($1,$2)`, b.ID, replacement.ID)
	if _, err := f.env.App.Store.Housekeeping(t.Context(), 30*24*time.Hour, 30*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if countRows(f.fixture, `SELECT count(*) FROM connector_bindings WHERE id=$1`, b.ID) != 0 ||
		countRows(f.fixture, `SELECT count(*) FROM connector_bindings WHERE id=$1`, replacement.ID) != 1 {
		t.Fatal("retention must remove expired unreferenced proofs and preserve held receipts")
	}
}

func TestConnectorDisclosureSettlement(t *testing.T) {
	public, secret, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := connectorTest(t, func(c *testutilConfig) { c.EffectReceiptKey = public })
	var sends atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		sends.Add(1)
		dropHTTPResponse(t, w)
	}))
	defer sink.Close()
	b := f.binding("http.post", sink.URL)
	f.c.Post("/connectors", f.proof(b)).Want(201)
	token := func(name string, scopes ...string) *testutil.Client {
		return f.c.WithToken(f.c.Post("/tokens", map[string]any{"name": name, "scopes": scopes}).Want(201).Str("secret"))
	}
	legacy := token("legacy", "effects:reconcile")
	wrongAction := token("unrelated connector", "effects:reconcile", "connectors:read", "connectors:s3")
	settler := token("connector settlement", "effects:reconcile", "connectors:read", "connectors:http")
	for _, tt := range []struct{ disposition, status string }{{"applied", "acknowledged"}, {"no_effect", "cancelled"}} {
		input := api.ConnectorInput{Payload: textValue("")}
		r := f.invoke(b, tt.disposition, input)
		f.assertReceipt(b, r, "held")
		id := r.Str("id")
		path := invocations(b) + "/" + id + "/reconcile"
		legacy.Get("/effects/" + id).Want(404)
		if bytes.Contains(legacy.Get("/effects/held").Want(200).Raw, []byte(id)) {
			t.Fatal("legacy list disclosed a connector operation")
		}
		evidence := store.ConnectorSettlement{Purpose: "connector.settlement", WorkspaceID: f.c.Workspace, BindingID: b.ID,
			InvocationID: id, TransmissionID: r.Str("transmission_id"), Generation: r.Str("generation"),
			Action: b.Action, Version: b.Version, Disposition: tt.disposition, ExpiresAt: time.Now().Add(time.Minute).UTC()}
		doc := signConnectorDocument(t, secret, evidence)
		legacy.Post("/effects/"+id+"/reconcile", doc).Want(404)
		wrongAction.Post(path, doc).Want(404)
		bad := evidence
		bad.Disposition = "authorize_retry"
		settler.Post(path, signConnectorDocument(t, secret, bad)).Want(422)
		bad = evidence
		bad.TransmissionID = ids.New()
		settler.Post(path, signConnectorDocument(t, secret, bad)).Want(409)
		sqlExec(f.fixture, `ALTER TABLE audit_log ADD CONSTRAINT deny_connector_settlement_test CHECK (action<>'connector.reconcile') NOT VALID`)
		settler.Post(path, doc).Want(503)
		sqlExec(f.fixture, `ALTER TABLE audit_log DROP CONSTRAINT deny_connector_settlement_test`)
		f.invoke(b, tt.disposition, input).Want(200)
		resolved := settler.Post(path, doc).Want(200)
		if resolved.Str("status") != tt.status || resolved.Str("transmission_id") != evidence.TransmissionID ||
			f.invoke(b, tt.disposition, input).Want(200).Str("status") != tt.status {
			t.Fatal("settlement did not preserve the original invocation and transmission")
		}
		settler.Post(path, doc).Want(409)
	}
	if sends.Load() != 2 || countRows(f.fixture, `SELECT count(*) FROM delivery_attempts a JOIN deliveries d ON d.id=a.delivery_id WHERE d.connector_id=$1`, b.ID) != 2 ||
		countRows(f.fixture, `SELECT count(*) FROM audit_log WHERE action='connector.reconcile' AND target_id=$1`, b.ID) != 2 {
		t.Fatal("settlement changed transmission accounting or omitted an audit")
	}
}
