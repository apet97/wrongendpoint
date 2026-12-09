package integration

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/schema"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestMappingConsumerParity(t *testing.T) {
	f := automationAPI(t)
	const producer = "producer-key-for-mapping-fixture"
	const input = `{"amount":12,"name":"Ada"}`
	mapped := mappingProfile(f, "Normalize order", "{'amount': body.amount * pinned.draw, 'customer': body.name, 'pin':pinned.id}", "")
	draw := int64(2)
	mapped.Pinned = &rules.PinnedInputs{ID: "stable", Draw: &draw}
	preview := f.c.Post("/previews/mapping", map[string]any{"profile_id": mapped.ID, "revision": mapped.Revision, "data": input, "pinned": mapped.Pinned}).Want(200)
	want := preview.Str("output")
	if want != `{"amount":24,"customer":"Ada","pin":"stable"}` {
		t.Fatalf("unexpected preview %s", preview.Raw)
	}
	requests := make(chan string, 8)
	var gatewayDelivered atomic.Int32
	_, dest := verifiedPublishingDestination(t, f, "Mapping consumer", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Content-Digest") != "" {
			t.Error("mapped body metadata does not match the outgoing representation")
		}
		requests <- string(body)
		deliveries := r.Header.Get("X-WrongEndpoint-Delivery-Id")
		if deliveries != "" && strings.Contains(string(body), "customer") && gatewayDelivered.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
	})
	waitBody := func() string {
		t.Helper()
		select {
		case got := <-requests:
			return got
		case <-time.After(9 * time.Second):
			t.Fatal("consumer did not transmit")
			return ""
		}
	}
	col := f.c.Post("/http-client/collections", map[string]string{"name": "Parity"}).Want(201).Str("id")
	req := saveClientRequest(f, col, api.ClientRequestInput{Name: "Mapped", DestinationID: dest, Method: "POST", Protocol: "rest",
		Body: input, Mapping: &mapped, Headers: []api.Header{{Name: "Content-Type", Value: "text/plain"}, {Name: "Content-Digest", Value: "source-only"}}})
	runClient(f, f.c, req, ids.New(), api.ClientRunInput{Revision: 1}, 200)
	if got := waitBody(); got != want {
		t.Fatalf("client wrote %q, preview %q", got, want)
	}
	route := createProxy(f, api.ProxySettings{DestinationID: dest, Mapping: &mapped})
	token := proxyToken(f, "proxy:forward", "proxy:mutate", "routes:read")
	res, _ := raw(t, "POST", route.Str("url"), []byte(input), proxyHeaders(token, ids.New(), "Mutate"))
	if res.StatusCode != 202 || waitBody() != want {
		t.Fatalf("proxy did not send preview bytes, status %d", res.StatusCode)
	}
	limited := proxyToken(f, "proxy:forward", "proxy:mutate")
	res, _ = raw(t, "POST", route.Str("url"), []byte(input), proxyHeaders(limited, ids.New(), "Mutate"))
	if res.StatusCode != 403 || len(requests) != 0 {
		t.Fatal("proxy mapping used without routes:read")
	}
	ep, endpointURL := f.endpoint(map[string]any{"verification": map[string]string{"provider": "github"},
		"secret": producer, "reject_invalid": true})
	f.route(ep, []string{dest}, map[string]any{"gateway": api.GatewayPolicy{Mode: "single", Priority: 1},
		"transform": map[string]any{"mapping": mapped}})
	status, event := send(t, endpointURL, input, githubSignature(t, producer, []byte(input)))
	if status != 200 {
		t.Fatalf("Gateway capture returned %d", status)
	}
	firstWorker := automationWorker(t, f, delivery.Config{})
	if got := waitBody(); got != want {
		t.Fatalf("Gateway wrote %q, preview %q", got, want)
	}
	testutil.Eventually(t, 5*time.Second, "Gateway retry scheduled", func() bool {
		return countRows(f, "SELECT count(*) FROM deliveries WHERE event_id=$1 AND status='pending' AND attempt_count=1", event) == 1
	})
	firstWorker.Stop()
	f.c.Do("PUT", "/mapping-profiles/"+mapped.ID, map[string]any{"name": "Later mapping", "revision": 1,
		"definition": schema.MappingDefinition{InputFormat: "json", OutputFormat: "json", Expression: "{'changed':true}"}}).Want(200)
	workflow := createWorkflow(f, api.WorkflowStep{ID: "mapped", Kind: "http", DestinationID: dest, Mapping: &mapped})
	run := runWorkflow(f, f.c, workflow, ids.New(), map[string]any{"amount": 12, "name": "Ada"})
	automationWorker(t, f, delivery.Config{})
	for range 2 {
		if got := waitBody(); got != want {
			t.Fatalf("Gateway retry or workflow used changed bytes: %q", got)
		}
	}
	workflowState(f, run.ID, "succeeded")
	other := *f.c
	other.Workspace = f.c.Post("/workspaces", map[string]string{"name": "Other mapping workspace"}).Want(201).Str("id")
	other.Post("/previews/mapping", map[string]any{"profile_id": mapped.ID, "revision": mapped.Revision, "data": input}).Want(404)
	otherCol := other.Post("/http-client/collections", map[string]string{"name": "Own collection"}).Want(201).Str("id")
	other.Post("/http-client/collections/"+otherCol+"/requests", api.ClientRequestInput{
		Name: "Invalid binding", Method: "POST", Protocol: "rest", DestinationID: ids.New(), Mapping: &mapped, Body: input,
	}).Want(404)
	t.Run("protected capture projection", func(t *testing.T) {
		projected := mappingProfile(f, "Compare hidden input", "{'isOne':body.private == 'one'}", "")
		dest, sink := automationSink(t, f, nil)
		endpoint, u := f.endpoint(map[string]any{"verification": map[string]string{"provider": "github"},
			"secret": producer, "reject_invalid": true, "redaction": api.Redaction{JSONFields: []string{"private"}}})
		f.route(endpoint, []string{dest}, map[string]any{"gateway": api.GatewayPolicy{Mode: "single", Priority: 1},
			"transform": map[string]any{"mapping": projected}})
		w := createWorkflow(f, api.WorkflowStep{ID: "mapped", Kind: "http", DestinationID: dest, Mapping: &projected})
		saveWorkflowTrigger(f, w, endpoint, false, false)
		for _, body := range []string{`{"private":"one"}`, `{"private":"two"}`} {
			_, capture := send(t, u, body, githubSignature(t, producer, []byte(body)))
			req := map[string]any{"event_id": capture, "profile_id": projected.ID, "revision": 1}
			resp := f.c.Post("/previews/mapping", req).Want(200)
			if resp.Str("output") != `{"isOne":false}` {
				t.Fatalf("the projected preview evaluated an original field: %s", resp.Raw)
			}
			for range 2 {
				if got := mustReceive(t, sink); string(got.Body) != resp.Str("output") {
					t.Fatalf("a runtime consumer evaluated an original field: %s", got.Body)
				}
			}
			req["original"] = true
			output := f.c.Post("/previews/mapping", req).Want(200)
			if output.Map()["protected"] != true || body == `{"private":"one"}` && output.Str("output") != `{"isOne":true}` {
				t.Fatal("the authorized original path did not distinguish the protected field")
			}
		}
	})
}

func TestLegacyMappingDisposition(t *testing.T) {
	for _, dynamicFirst := range []bool{false, true} {
		expression := "uuid() + '" + ids.New() + "'"
		for _, dynamic := range []bool{dynamicFirst, !dynamicFirst} {
			if dynamic {
				if _, err := rules.CompileExpressionProfile(expression, false, rules.DynamicMockCEL); err != nil {
					t.Fatal(err)
				}
			} else if _, err := schema.CompileMapping(schema.MappingDefinition{InputFormat: "json", OutputFormat: "json", Expression: expression}); err == nil {
				t.Fatal("strict profile admitted volatile CEL")
			}
		}
	}
	t.Run("pinned legacy wire", TestLegacyCELUpgradePinsFirstRenderedRequest)
	t.Run("unprovable prior transmission", TestLegacyCELUpgradeHoldsUnprovablePriorBytes)
}

func TestMappedAggregate(t *testing.T) {
	f := automationAPI(t)
	dest, sink := automationSink(t, f, nil)
	mapping := mappingProfile(f, "Count by customer", "{'visible': body.order}", "body.customer.lowerAscii()")
	endpoint, endpointURL := f.endpoint(map[string]any{"redaction": api.Redaction{JSONFields: []string{"secret"}}})
	route := f.route(endpoint, []string{dest}, map[string]any{"gateway": api.GatewayPolicy{
		Mode: "count", GroupMapping: &mapping, WindowSeconds: 300, Ordered: true,
	}})
	for _, body := range []string{
		`{"order":1,"customer":"Ada","secret":"A"}`, `{"order":2,"customer":"ADA","secret":"B"}`,
		`{"order":3,"customer":"Grace","secret":"A"}`,
	} {
		send(t, endpointURL, body, nil)
	}
	if countRows(f, "SELECT count(*) FROM gateway_groups WHERE route_id=$1", route) != 2 {
		t.Fatal("mapped grouping disagreed with the independent customer groups")
	}
	sqlExec(f, "UPDATE gateway_groups SET window_end=clock_timestamp()-interval '1 millisecond' WHERE route_id=$1", route)
	automationWorker(t, f, delivery.Config{})
	expected := map[string]int{}
	for key, count := range map[string]int{"ada": 2, "grace": 1} {
		sha := sha256.Sum256([]byte(key))
		expected[hex.EncodeToString(sha[:])] = count
	}
	for range 2 {
		event := mustReceive(t, sink)
		var count struct {
			Count     int
			KeyDigest string `json:"key_digest"`
		}
		if json.Unmarshal(event.Body, &count) != nil {
			t.Fatal("the aggregate is not JSON")
		}
		members := countRows(f, "SELECT count(DISTINCT event_id) FROM gateway_dispositions WHERE delivery_id=$1 AND disposition='admitted'", event.DeliveryID)
		if members != count.Count || expected[count.KeyDigest] != count.Count {
			t.Fatalf("aggregate disagreed with its committed members: %s", event.Body)
		}
		delete(expected, count.KeyDigest)
	}
}
