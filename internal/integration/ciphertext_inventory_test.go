package integration

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/secrets"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

// Exercise each writer in the private fixture schema. Discover its columns
// from authenticated stored bytes, independently of their names and declared
// classification. A sealed event uses a workspace key and three separate AADs.
func observedCiphertextBindings(t *testing.T, f *fixture, binaryFields []string) []string {
	t.Helper()
	ctx := t.Context()
	st, ws := f.env.App.Store, f.c.Workspace
	var me api.Me
	f.c.Get("/auth/me").Want(200).JSON(&me)
	f.c.Post("/me/mfa/enroll", nil).Want(200)
	const state = "inventory-login-state"
	if err := st.SaveOIDCLogin(ctx, state, "fixture-browser", "nonce", "fixture-verifier"); err != nil {
		t.Fatal(err)
	}

	ep, url := f.endpoint(map[string]any{"secret": "fixture-signing-secret", "verification": map[string]string{"provider": "github"}})
	dest := f.destination("inventory", newSink(t).URL, map[string]any{"auth": map[string]string{"type": "bearer", "token": "fixture-bearer"}})
	tc := f.c.Post("/test-cases", map[string]any{
		"name": "sensitive request", "target": map[string]string{"type": "endpoint", "id": ep},
		"request":    map[string]any{"method": "POST", "headers": []map[string]string{{"name": "Authorization", "value": "fixture-header"}}},
		"assertions": []map[string]string{{"type": "status", "value": "200"}},
	}).Want(201).Str("id")
	f.c.Patch("/workspace", map[string]bool{"encrypt_events": true}).Want(200)
	status, event := send(t, url, "sealed body", nil)
	if status != 200 || event == "" {
		t.Fatal("sealed capture failed")
	}
	eventBox, err := st.Box.EventWorkspace(ws)
	if err != nil {
		t.Fatal(err)
	}
	env := f.c.Post("/environments", map[string]string{"name": "Inventory"}).Want(201).Str("id")
	ref := f.c.Post("/environment-secrets", map[string]any{
		"environment_id": env, "name": "Inventory key", "auth": map[string]string{"type": "bearer", "token": "fixture-profile-token"},
	}).Want(201).Str("id")
	app, customer := publisherFixture(t, f)
	_, destination := verifiedPublishingDestination(t, f, "inventory signing receiver", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	issue := subscribe(f, app, customer, destination, "invoice.paid", false)
	publication := publicationRequest(f, f.c, app, "inventory-publish", "invoice.paid", "{}").Want(201).Str("id")
	var proof atomic.Value
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Wrongendpoint-Verification-Request") == "1" {
			w.Header().Set("X-Wrongendpoint-Verification", proof.Load().(string))
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer receiver.Close()
	clientDest := f.destination("Client ciphertext receiver", receiver.URL, nil)
	proof.Store(f.c.Get("/destinations/" + clientDest).Want(200).Str("verification_code"))
	f.c.Post("/destinations/"+clientDest+"/verify", nil).Want(200)
	collection := f.c.Post("/http-client/collections", map[string]string{"name": "Ciphertext inventory"}).Want(201).Str("id")
	request := saveClientRequest(f, collection, api.ClientRequestInput{Name: "Read", DestinationID: clientDest, Method: "GET", Protocol: "rest"})
	run := runClient(f, f.c, request, ids.New(), api.ClientRunInput{Revision: 1}, 200).Str("id")
	proxy := createProxy(f, api.ProxySettings{DestinationID: clientDest})
	proxyResponse, _ := raw(t, "POST", proxy.Str("url"), []byte("sealed proxy evidence"), proxyHeaders(proxyToken(f, "proxy:forward"), "inventory-proxy"))
	if proxyResponse.StatusCode != 202 || proxyOperation(proxyResponse) == "" {
		t.Fatal("proxy ciphertext fixture did not record an exchange")
	}

	route := f.c.Post("/routes", map[string]any{"name": "Legacy ciphertext", "endpoint_id": ep, "destination_ids": []string{clientDest}}).Want(201).Str("id")
	sqlExec(f, `UPDATE routes SET transform='{"body_expression":"uuid()"}' WHERE id=$1`, route)
	f.c.Post("/replays", map[string]any{"event_ids": []string{event}, "target": "routes"}).Want(201)

	var legacyDelivery string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if err := st.Pool.QueryRow(ctx, `SELECT id FROM deliveries WHERE event_id=$1 AND rendered_transform IS NOT NULL`, event).Scan(&legacyDelivery); err == nil {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if legacyDelivery == "" {
		t.Fatal("legacy transform ciphertext was not stored")
	}
	eventAAD := "event/v1/" + ws + "/" + event + "/"
	probes := []struct {
		writer string
		box    *secrets.Box
		aad    string
	}{
		{"internal/store.RotatePublisherKey", st.Box, "publisher-key:" + ws + ":" + issue.Key.ID},
		{"internal/store.publishForActor", st.Box, "publication:" + ws + ":" + publication},
		{"internal/store.sealProxyEvidence", st.Box, "proxy-evidence:" + ws + ":" + proxyOperation(proxyResponse)},
		{"internal/store.SaveClientResult", st.Box, "client_result:" + ws + ":" + run},
		{"internal/store.PinRenderedTransform", st.Box, "rendered_transform:" + ws + ":" + legacyDelivery},
		{"internal/store.sealEnvironmentCredential", st.Box, "environment_secret:" + ws + ":" + ref},
		{"internal/store.AddEndpointSecret", st.Box, "endpoint_secret:" + ws + ":" + ep},
		{"internal/store.sealAuth", st.Box, "destination_auth:" + ws + ":" + dest},
		{"internal/store.sealTestCaseHeaders", st.Box, "test_case_sensitive:" + ws + ":" + tc},
		{"internal/store.BeginEnrollment", st.Box, "mfa:" + me.User.ID},
		{"internal/store.SaveOIDCLogin", st.Box, "oidc:" + state},
		{"internal/store.sealEvent", eventBox, eventAAD + "summary"},
		{"internal/store.sealEvent", eventBox, eventAAD + "details"},
		{"internal/store.sealEvent", eventBox, eventAAD + "body"},
	}
	bindings := map[string]bool{}
	found := make([]bool, len(probes))
	for _, field := range binaryFields {
		table, column, _ := strings.Cut(field, ".")
		col := pgx.Identifier{column}.Sanitize()
		rows, err := st.Pool.Query(ctx, "SELECT "+col+" FROM "+pgx.Identifier{table}.Sanitize()+" WHERE "+col+" IS NOT NULL")
		if err != nil {
			t.Fatal(err)
		}
		values, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
		if err != nil {
			t.Fatal(err)
		}
		for i, probe := range probes {
			for _, value := range values {
				if _, err := probe.box.Open(value, probe.aad); err == nil {
					bindings[probe.writer+" "+field] = true
					found[i] = true
					break
				}
			}
		}
	}
	for i, ok := range found {
		if !ok {
			t.Fatalf("no stored ciphertext authenticated for %s (probe %d)", probes[i].writer, i)
		}
	}
	return slices.Sorted(maps.Keys(bindings))
}

func registeredCiphertextBindings(owners map[string][]string) []string {
	var bindings []string
	for writer, fields := range owners {
		for _, field := range fields {
			bindings = append(bindings, writer+" "+field)
		}
	}
	return bindings
}
