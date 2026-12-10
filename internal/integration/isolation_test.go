package integration

import (
	"bufio"
	"context"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestWorkspaceIsolation(t *testing.T) {
	connectors := connectorTest(t, func(c *testutilConfig) {
		c.Registration = "open"
		// Exercise every authorization boundary on the same fixture IP.
		c.APIRatePerSec = 200
	})
	fa := connectors.fixture
	env, a := fa.env, fa.c
	sink := newSink(t)

	const marker = "TENANT-A-SECRET-MARKER"
	connector := connectors.binding("http.post", sink.URL)
	a.Post("/connectors", connectors.proof(connector)).Want(201)
	connectorInput := spec(connector, api.ConnectorInput{Payload: textValue(marker)})
	invoker := *a
	invoker.Headers = map[string]string{"Idempotency-Key": "workspace-a-connector"}
	invocationID := invoker.Post(invocations(connector), connectorInput).Want(200).Str("id")
	project := a.Post("/projects", map[string]any{"name": "A project"}).Want(201).Str("id")
	epID, epURL := fa.endpoint(map[string]any{"name": "A endpoint", "verification": map[string]any{"provider": "github"}, "secret": "a-secret", "project_id": project})
	secretID := a.Get("/endpoints/" + epID + "/secrets").Want(200).List()[0]["id"].(string)
	destID := fa.destination("A destination", sink.URL, nil)
	alertBody := map[string]any{"name": "isolated", "kind": "dead_letters_over", "threshold": 2, "destination_id": destID, "format": "generic", "cooldown_seconds": 60, "enabled": false}
	alertID := a.Post("/alert-rules", alertBody).Want(201).Str("id")
	routeID := fa.route(epID, []string{destID}, nil)
	first, second := `{"marker":"`+marker+`"}`, `{"marker":"`+marker+`","n":2}`
	_, eventID := send(t, epURL, first, githubSignature(t, "a-secret", []byte(first)))
	_, event2 := send(t, epURL, second, githubSignature(t, "a-secret", []byte(second)))
	delivery := fa.waitDeliveries("&event_id="+eventID, "succeeded", 1, 10*time.Second)[0]["id"].(string)
	replayID := a.Post("/replays", map[string]any{"event_ids": []string{eventID}, "target": "destination", "destination_id": destID}).Want(201).Str("id")
	mockID := a.Post("/mocks", map[string]any{"name": "A mock"}).Want(201).Str("id")
	ruleID := a.Post("/mocks/"+mockID+"/rules", map[string]any{"path": "/x", "responses": []map[string]any{{"status": 200, "body": marker}}}).Want(201).Str("id")
	mockFixtureInput := api.MockFixtureInput{Name: "Tenant A fixture", PinnedClock: time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC), PinnedID: marker, Seed: 1}
	mockFixtureID := a.Post("/mocks/"+mockID+"/fixtures", mockFixtureInput).Want(201).Str("id")
	testID := a.Post("/test-cases", map[string]any{"name": "A test", "target": map[string]any{"type": "endpoint", "id": epID},
		"request": map[string]any{"method": "POST", "body": "{}"}, "assertions": []map[string]any{{"type": "status", "value": "200"}}}).Want(201).Str("id")
	runID := a.Post("/test-cases/"+testID+"/run", map[string]any{}).Want(200).Str("id")
	suiteDef := api.TestSuiteDefinition{Name: marker, Cases: []api.SuiteCase{{Name: "case", TestCaseID: testID}}}
	suiteID := a.Post("/test-suites", suiteDef).Want(201).Str("id")
	matrix := suiteRun(t, a, suiteID, 1, ids.New())
	tokenA := a.Post("/tokens", map[string]any{"name": "A token", "scopes": []string{"*"}}).Want(201)
	invID := a.Post("/workspace/invitations", map[string]any{"email": "guest@example.com", "role": "member"}).Want(201).Str("id")
	ownerA := a.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"].(string)
	sessionA := a.Get("/auth/sessions").Want(200).List()[0]["id"].(string)
	attemptID := a.Get("/deliveries/" + delivery).Want(200).Map()["attempts"].([]any)[0].(map[string]any)["id"].(string)
	probeAuth := map[string]string{"type": "bearer", "token": marker}
	environmentID := a.Post("/environments", map[string]string{"name": "Isolation fixture"}).Want(201).Str("id")
	credentialID := a.Post("/environment-secrets", map[string]any{"environment_id": environmentID, "name": "secret A", "auth": probeAuth}).Want(201).Str("id")
	profileBinding := map[string]any{"name": "profile A", "origin": sink.URL, "environment_id": environmentID,
		"secret_id": credentialID, "secret_revision": 1}
	profileID := a.Post("/auth-profiles", profileBinding).Want(201).Str("id")
	profileBinding["revision"] = 1
	var effect *store.EffectOperation
	if err := env.App.Store.Atomic(t.Context(), func(ctx context.Context) error {
		d, err := env.App.Store.GetDestination(ctx, a.Workspace, destID, false)
		if err != nil {
			return err
		}
		effect, _, err = env.App.Store.CreateProfileEffect(ctx, store.StartIdentity{WorkspaceID: a.Workspace, Actor: "user:" + ownerA,
			Key: ids.New(), RequestHash: ids.Hash("isolation fixture")}, d, profileID, 1)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	publisher, customer := publisherFixture(t, fa)
	publisherID := strings.TrimPrefix(publisher, "/publishers/")
	_, publishingDestination := verifiedPublishingDestination(t, fa, "Isolation publishing receiver",
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	sub := subscribe(fa, publisher, customer, publishingDestination, "invoice.paid", false)
	publicationRequest(fa, a, publisher, "isolation-start", "invoice.paid", "{}").Want(201)
	var publisherDelivery string
	if err := env.App.Pool.QueryRow(t.Context(), `SELECT id FROM deliveries WHERE workspace_id=$1 AND subscription_id=$2`, a.Workspace, sub.Subscription.ID).Scan(&publisherDelivery); err != nil {
		t.Fatal(err)
	}
	tunnel := a.Post("/tunnels", map[string]string{"name": "Tenant A tunnel"}).Want(201).Str("id")
	binding := tunnelBinding(fa, tunnel, "Tenant A mirror", "mirror", epID, sink.URL+"/isolated")
	job := tunnelStart(a, tunnel, binding, "isolation-job", eventID).Want(201).Str("id")
	collectionID := a.Post("/http-client/collections", map[string]string{"name": "Isolation collection"}).Want(201).Str("id")
	proof := a.Get("/destinations/" + destID).Want(200).Str("verification_code")
	sink.setHandler(func(_ int, r received) (int, string, time.Duration) {
		if r.Header.Get("X-Wrongendpoint-Verification-Request") == "1" {
			return 200, proof, 0
		}
		return 200, `{"private":"` + marker + `"}`, 0
	})
	a.Post("/destinations/"+destID+"/verify", nil).Want(200)
	clientDefinition := api.ClientRequestInput{Name: "Isolation request", Method: "GET", Protocol: "rest", DestinationID: destID}
	clientRequestID := saveClientRequest(fa, collectionID, clientDefinition)
	clientRunID := runClient(fa, a, clientRequestID, ids.New(), api.ClientRunInput{Revision: 1}, 200).Str("id")
	mappingBody := map[string]any{"name": "Isolation mapping", "definition": map[string]string{"input_format": "json", "output_format": "json", "expression": "body"}}
	mappingID := a.Post("/mapping-profiles", mappingBody).Want(201).Str("id")
	mappingBody["revision"] = 1
	shareID := a.Post("/events/"+eventID+"/shares", map[string]int{"lifetime_seconds": 600}).Want(201).Str("id")

	proxySettings := api.ProxySettings{Name: "Tenant A proxy", Method: "POST", DestinationID: destID, Enabled: true}
	proxy := a.Post("/proxy/routes", proxySettings).Want(201)
	proxyResponse, _ := raw(t, "POST", proxy.Str("url"), []byte(marker), proxyHeaders(tokenA.Str("secret"), "tenant-a"))
	if proxyResponse.StatusCode != 202 || proxyOperation(proxyResponse) == "" {
		t.Fatal("proxy isolation fixture did not record an exchange")
	}
	recordingMockID := a.Post("/mocks", api.MockInput{Name: "Tenant A recordings"}).Want(201).Str("id")
	recordingRuleID := a.Post("/proxy/exchanges/"+proxyOperation(proxyResponse)+"/mock-rule", map[string]any{
		"mock_id": recordingMockID, "name": "Tenant A recording", "approved": true,
	}).Want(201).Str("rule_id")

	workflow := createWorkflow(fa, api.WorkflowStep{ID: "isolate", Kind: "approval"})
	saveWorkflowTrigger(fa, workflow, epID, false, false)
	workflowRun := runWorkflow(fa, a, workflow, "isolation-workflow", nil)
	scheduleID := a.Post("/schedules", api.WorkflowScheduleInput{
		Name: "Tenant A schedule", WorkflowID: workflow.ID, Revision: workflow.Revision,
		FirstAt: time.Now().Add(time.Hour), Every: 3600, Misfire: "skip",
	}).Want(201).Str("id")
	groupEndpoint, groupURL := fa.endpoint(map[string]any{"name": "Tenant A gateway"})
	groupRoute := fa.route(groupEndpoint, []string{publishingDestination}, map[string]any{
		"gateway": api.GatewayPolicy{Mode: "count", Key: "'isolation'", WindowSeconds: 300},
	})
	send(t, groupURL, first, nil)
	var hold string
	if err := env.App.Pool.QueryRow(t.Context(), "SELECT id FROM gateway_groups WHERE workspace_id=$1 AND route_id=$2",
		a.Workspace, groupRoute).Scan(&hold); err != nil {
		t.Fatal(err)
	}
	sqlExec(fa, "UPDATE deliveries SET status='held' WHERE workspace_id=$1 AND id=$2", a.Workspace, hold)

	monitor := createHeartbeat(t, fa)
	dueHeartbeat(fa, monitor.ID)
	var incidentID string
	testutil.Eventually(t, 5*time.Second, "workspace A's incident exists", func() bool {
		rows := a.Get("/incidents").Want(200).Items()
		if len(rows) == 0 {
			return false
		}
		incidentID = rows[0]["id"].(string)
		return true
	})
	window := api.MaintenanceInput{StartsAt: time.Now().Add(time.Hour), EndsAt: time.Now().Add(2 * time.Hour)}
	windowID := a.Post("/monitors/"+monitor.ID+"/maintenance", window).Want(201).Str("id")
	reviewer := invite(t, env, a, "isolation-replay-reviewer@example.com", "admin")
	sequence := api.ReplayInput{EventIDs: []string{event2}, DestinationID: publishingDestination,
		Sequence: &api.ReplaySequence{StartDelaySeconds: 60}}
	replayActor := approveSequence(t, fa, reviewer, a, "user", ownerA, "isolation-sequence", sequence)
	sequenceID := replayActor.Post("/replays", sequence).Want(201).Str("id")
	sequenceItem := sequenceRows(fa, sequenceID)[0].DeliveryID
	reviewerID := reviewer.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"].(string)
	a.Delete("/workspace/members/" + reviewerID).Want(204)

	contractDocument := `{"openapi":"3.1.0","paths":{"/":{"post":{"responses":{"200":{}}}}}}`
	contractID := importCustomer(t, fa, contractDocument)
	bindCustomer(fa, contractID, "capture", epID)
	performanceDest, _ := verifiedFixtureReceiver(t, fa, "/load", map[string]any{"timeout_ms": 500}, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	grantPerformance(fa, performanceDest, "POST", 2, 1)
	performanceSettings := performanceInput(performanceDest, api.PerformanceStage{Kind: "steady", Rate: 1, Seconds: 1, Concurrency: 1})
	profile := profileFrom(fa, performanceSettings)
	performanceRunID := startPerformance(fa, profile, ids.New())

	b := env.NewClient()
	me := b.Post("/auth/register", map[string]any{"email": "mallory@example.com", "name": "Mallory", "password": "mallory long password"}).Want(200).Map()
	b.Workspace = me["workspaces"].([]any)[0].(map[string]any)["id"].(string)
	if b.Workspace == a.Workspace {
		t.Fatal("users must get separate workspaces")
	}
	bTok := b.WithToken(b.Post("/tokens", map[string]any{"name": "B", "scopes": []string{"*"}}).Want(201).Str("secret"))
	fb := &fixture{t: t, env: env, c: b}
	bEndpoint, _ := fb.endpoint(nil)
	bDest := fb.destination("B destination", sink.URL, nil)

	spoof := *b
	spoof.Workspace = a.Workspace
	spoof.Get("/endpoints").Want(404)
	spoof.Get("/events").Want(404)

	idFor := func(path, param string) string {
		path = strings.TrimPrefix(path, "/previews")
		switch {
		case param == "binding_id":
			return binding.ID
		case param == "job_id":
			return job
		case param == "customer_id":
			return customer
		case param == "subscription_id":
			return sub.Subscription.ID
		case param == "delivery_id" && strings.Contains(path, "/sequence/"):
			return sequenceItem
		case param == "delivery_id":
			return publisherDelivery
		case param == "window_id":
			return windowID
		case strings.HasPrefix(path, "/monitors/"):
			return monitor.ID
		case strings.HasPrefix(path, "/incidents/"):
			return incidentID
		case param == "key_id":
			return sub.Key.ID
		case strings.HasPrefix(path, "/publishers/"):
			return publisherID
		case strings.HasPrefix(path, "/tunnels/") || strings.HasPrefix(path, "/tunnel-agent/"):
			return tunnel
		case param == "other_id":
			return event2
		case param == "secret_id":
			return secretID
		case param == "rule_id" && strings.HasSuffix(path, "/recording"):
			return recordingRuleID
		case param == "rule_id":
			return ruleID
		case param == "fixture_id":
			return mockFixtureID
		case strings.HasPrefix(path, "/proxy/routes/"):
			return proxy.Str("id")
		case strings.HasPrefix(path, "/proxy/exchanges/"):
			return proxyOperation(proxyResponse)
		case param == "attempt_id":
			return attemptID
		case param == "invocation_id":
			return invocationID
		case param == "kind":
			return "endpoint"
		case param == "user_id":
			return ownerA
		case param == "token":
			return "not-a-valid-invitation-token"
		case strings.HasPrefix(path, "/alert-rules/"):
			return alertID
		case strings.HasPrefix(path, "/endpoints/"):
			return epID
		case strings.HasPrefix(path, "/events/"):
			return eventID
		case strings.HasPrefix(path, "/correlation/"):
			return eventID
		case strings.HasPrefix(path, "/gateway/holds/"):
			return hold
		case strings.HasPrefix(path, "/workflows/"):
			return workflow.ID
		case strings.HasPrefix(path, "/workflow-runs/") && param == "step":
			return "isolate"
		case strings.HasPrefix(path, "/workflow-runs/"):
			return workflowRun.ID
		case strings.HasPrefix(path, "/schedules/"):
			return scheduleID
		case strings.HasPrefix(path, "/event-shares/"):
			return shareID
		case strings.HasPrefix(path, "/contracts/"):
			return contractID
		case strings.HasPrefix(path, "/performance/grants/"):
			return performanceDest
		case strings.HasPrefix(path, "/performance/profiles/"):
			return profile.ID
		case strings.HasPrefix(path, "/performance/runs/"):
			return performanceRunID
		case strings.HasPrefix(path, "/mapping-profiles/"):
			return mappingID
		case strings.HasPrefix(path, "/http-client/collections/"):
			return collectionID
		case strings.HasPrefix(path, "/http-client/requests/"):
			return clientRequestID
		case strings.HasPrefix(path, "/http-client/runs/"):
			return clientRunID
		case strings.HasPrefix(path, "/environments/"):
			return environmentID
		case strings.HasPrefix(path, "/destinations/"):
			return destID
		case strings.HasPrefix(path, "/routes/"):
			return routeID
		case strings.HasPrefix(path, "/connectors/"):
			return connector.ID
		case strings.HasPrefix(path, "/deliveries/"):
			return delivery
		case strings.HasPrefix(path, "/replays/") && strings.Contains(path, "/sequence"):
			return sequenceID
		case strings.HasPrefix(path, "/replays/"):
			return replayID
		case strings.HasPrefix(path, "/environment-secrets/"):
			return credentialID
		case strings.HasPrefix(path, "/auth-profiles/"):
			return profileID
		case strings.HasPrefix(path, "/effects/"):
			return effect.ID
		case strings.HasPrefix(path, "/portable-reviews/"):
			return epID
		case strings.HasPrefix(path, "/mocks/") && strings.HasSuffix(path, "/recording"):
			return recordingMockID
		case strings.HasPrefix(path, "/mocks/"):
			return mockID
		case strings.HasPrefix(path, "/test-suites/"):
			return suiteID
		case strings.HasPrefix(path, "/test-suite-runs/"):
			return matrix.ID
		case strings.HasPrefix(path, "/test-cases/"):
			return testID
		case strings.HasPrefix(path, "/test-runs/"):
			return runID
		case strings.HasPrefix(path, "/tokens/"):
			return tokenA.Str("id")
		case strings.HasPrefix(path, "/projects/"):
			return project
		case strings.HasPrefix(path, "/workspace/invitations/"):
			return invID
		case strings.HasPrefix(path, "/auth/sessions/"):
			return sessionA
		}
		t.Fatalf("no identifier mapping for %s {%s}", path, param)
		return ""
	}
	configInput := map[string]any{"document": "version: 1\n"}
	bodies := map[string]any{
		"plan-configuration": configInput, "apply-configuration": reviewedConfig(a, configBase(environmentID), configInput),
		"set-monitor-state": map[string]bool{"enabled": false}, "create-maintenance-window": window,
		"publish-status-page": map[string]string{"public_name": "Other service"}, "set-incident-state": map[string]bool{"resolved": true},
		"settle-replay-sequence-item": map[string]string{"transmission_id": ids.New(), "disposition": "evidence_unavailable"},
		"revise-customer-contract":    api.ContractInput{Name: "Foreign contract", Document: contractDocument},
		"approve-customer-contract":   map[string]int{"revision": 1},
		"bind-customer-contract":      api.ContractBindingInput{Kind: "capture", SourceID: bEndpoint},
		"preview-contract-event":      map[string]any{"revision": 1, "event_id": eventID},
		"diagnose-contract-event":     map[string]any{"revision": 1, "event_id": eventID},
		"verify-consumer-contract":    api.ContractProviderInput{Revision: 1, DestinationID: performanceDest, Method: "POST"},
		"convert-proxy-recording":     map[string]any{"name": "Foreign copy", "approved": true, "mock_id": mockID},
		"save-performance-grant":      api.PerformanceGrantInput{Enabled: true, Method: "POST", MaxRate: 2, MaxConcurrency: 1, MaxTransmissions: 10},
		"revise-performance-profile":  performanceSettings,
		"start-performance-run":       api.PerformanceStartInput{Revision: 1},
		"revise-test-suite":           suiteDef,
		"run-test-matrix":             map[string]int64{"revision": 1},
		"approve-suite-snapshot": api.SuiteSnapshotApproval{RunID: matrix.ID, Row: "default", Case: "case",
			ObservedSHA256: strings.Repeat("0", 64)},
		"revise-workflow":       api.WorkflowDefinition{Name: "Foreign update", Steps: workflow.Steps},
		"save-workflow-trigger": api.WorkflowTriggerInput{EndpointID: epID, Enabled: true},
		"update-schedule":       map[string]bool{"enabled": false},
		"create-capture-share":  map[string]int{"lifetime_seconds": 60}, "revise-mapping-profile": mappingBody,
		"create-client-request": clientDefinition, "update-client-request": map[string]any{"revision": 1, "name": "Other", "destination_id": destID, "method": "GET", "protocol": "rest"},
		"run-client-request": api.ClientRunInput{Revision: 1}, "export-client-request": map[string]any{"revision": 1, "format": "curl", "reviewed": true, "destination_revision": 1},
		"export-client-collection":         map[string]any{"fingerprint": strings.Repeat("0", 64), "reviewed": true},
		"set-client-environment-variables": map[string]any{"revision": 1, "variables": map[string]string{"example": "value"}},
		"export-postman-environment":       map[string]any{"revision": 1, "reviewed": true},
		"update-endpoint":                  map[string]any{"name": "pwned"}, "add-endpoint-secret": map[string]any{"secret": "x"},
		"send-to-endpoint": map[string]any{"body": "{}"}, "verify-event": map[string]any{}, "update-destination": map[string]any{"name": "pwned"},
		"update-route": map[string]any{"name": "pwned"}, "update-mock": map[string]any{"name": "pwned"},
		"create-mock-rule": map[string]any{"path": "/p", "responses": []map[string]any{{"status": 200}}},
		"update-mock-rule": map[string]any{"name": "pwned"}, "import-mock-openapi": map[string]any{"document": `{"openapi":"3.0.0","paths":{"/a":{"get":{"responses":{"200":{"description":"ok"}}}}}}`},
		"create-mock-fixture": mockFixtureInput, "replace-mock-fixture": mockFixtureInput, "replace-proxy-route": proxySettings,
		"verify-mock-requests": map[string]any{}, "reset-mock": map[string]any{"delete_requests": true}, "update-test-case": map[string]any{"name": "pwned"},
		"create-test-case-from-event": map[string]any{}, "run-test-case": map[string]any{}, "update-project": map[string]any{"name": "pwned"},
		"update-member": map[string]any{"role": "viewer"}, "replace-alert-rule": alertBody,
		"rotate-environment-secret": map[string]any{"revision": 1, "auth": probeAuth}, "revoke-environment-secret": map[string]int{"revision": 1},
		"update-auth-profile": profileBinding, "revoke-auth-profile": map[string]int{"revision": 1},
		"test-auth-profile": map[string]any{"destination_id": destID, "revision": 1}, "reconcile-effect": map[string]string{"evidence": "invalid"},
		"approve-portable-resource": map[string]string{"fingerprint": strings.Repeat("0", 64)}, "attest-destination": map[string]string{"evidence": "invalid"},
		"invoke-connector": connectorInput, "reconcile-connector-invocation": map[string]string{"evidence": "invalid"},
		"add-publisher-topic":            map[string]string{"topic": "invoice.paid"},
		"create-publisher-customer":      map[string]string{"name": "cross-tenant"},
		"create-publisher-subscription":  map[string]any{"topic": "invoice.paid", "destination_id": publishingDestination, "deduplicates": false},
		"rotate-publisher-key":           map[string]int{"overlap_seconds": 60},
		"publish-webhook":                map[string]string{"topic": "invoice.paid", "payload": "{}"},
		"update-subscriber-subscription": map[string]bool{"enabled": true},
		"create-tunnel-binding":          map[string]string{"name": "cross-tenant", "local_url": binding.LocalURL, "method": "POST", "action": "mirror", "source_id": epID},
		"start-tunnel-mirror":            map[string]string{"event_id": eventID},
		"start-tunnel-return":            map[string]string{"event_id": eventID},
		"connect-tunnel-agent":           map[string]any{"nonce": "we_connect_" + strings.Repeat("a", 52), "bindings": []any{binding}},
		"poll-tunnel-agent":              map[string]int{"generation": 1},
		"check-tunnel-dispatch":          api.TunnelDispatchCheck{AttemptID: attemptID, Generation: 1, InstallationGeneration: ids.New()},
		"report-tunnel-result":           map[string]any{"generation": 1, "attempt_id": attemptID, "outcome": "denied", "response_status": 0},
	}
	param := regexp.MustCompile(`\{([a-z_]+)\}`)
	attacked := 0
	for _, op := range env.App.Server.Operations() {
		if !strings.Contains(op.Path, "{") || op.Perm.Public {
			continue
		}
		path := param.ReplaceAllStringFunc(op.Path, func(m string) string { return idFor(op.Path, m[1:len(m)-1]) })
		switch op.ID {
		case "replace-proxy-route", "delete-proxy-route", "revise-test-suite", "revise-customer-contract", "revise-performance-profile":
			path += "?revision=1"
		case "revise-workflow":
			path += "?from_revision=1"
		case "list-contract-observations":
			path += "?source=capture"
		case "compare-contract-revisions":
			path += "?from=1&to=1"
		case "compare-performance-runs":
			path += "?baseline=" + performanceRunID
		}
		for name, client := range map[string]*testutil.Client{"session": b, "token": bTok} {
			if op.Perm.Account && name == "token" {
				continue
			}
			var body any
			if op.Method == "POST" || op.Method == "PATCH" || op.Method == "PUT" {
				body = bodies[strings.TrimPrefix(op.ID, "offline-")]
				if body == nil {
					body = map[string]any{}
				}
			}
			requester := *client
			if op.ID == "test-auth-profile" || op.ID == "run-client-request" || op.ID == "publish-webhook" || op.ID == "start-workflow" || strings.HasPrefix(op.ID, "start-tunnel-") {
				requester.Headers = map[string]string{"Idempotency-Key": "other-workspace-profile-fixture"}
			}
			if op.ID == "invoke-connector" || op.ID == "run-test-matrix" || op.ID == "verify-consumer-contract" || op.ID == "start-performance-run" {
				requester.Headers = map[string]string{"Idempotency-Key": "other-workspace-connector"}
			}
			if op.ID == "apply-configuration" {
				requester.Headers = map[string]string{"Idempotency-Key": "other-workspace-configuration"}
			}
			resp := requester.Do(op.Method, path, body)
			attacked++
			if op.Perm.Capability != "" {
				if resp.Status != 401 {
					t.Errorf("%s accepted the wrong credential family: status %d", op.ID, resp.Status)
				}
			} else if resp.Status != 404 && resp.Status != 403 {
				t.Errorf("%s (%s %s) as %s from another workspace: status %d, want 404\n%.300s", op.ID, op.Method, path, name, resp.Status, resp.Raw)
			}
			if strings.Contains(string(resp.Raw), marker) || strings.Contains(string(resp.Raw), "A endpoint") {
				t.Errorf("%s leaked data of workspace A", op.ID)
			}
		}
	}
	if attacked < 100 {
		t.Fatalf("the sweep covered only %d requests; operations are missing", attacked)
	}

	b.Post("/routes", map[string]any{"endpoint_id": epID, "name": "x", "destination_ids": []string{bDest}}).Want(422)
	b.Post("/routes", map[string]any{"endpoint_id": bEndpoint, "name": "x", "destination_ids": []string{destID}}).Want(422)
	b.Post("/replays", map[string]any{"event_ids": []string{eventID}, "target": "destination", "destination_id": bDest}).Want(404)
	b.Post("/replays/preview", map[string]any{"event_ids": []string{eventID}}).Want(404)
	b.Post("/replays", map[string]any{"delivery_ids": []string{delivery}}).Want(404)
	b.Post("/deliveries/recover", map[string][]string{"delivery_ids": {delivery}}).Want(404)
	b.Post("/events/delete", map[string]any{"event_ids": []string{eventID, event2}}).Want(200)
	b.Post("/test-cases", map[string]any{"name": "x", "target": map[string]any{"type": "endpoint", "id": epID}, "request": map[string]any{"method": "POST"}, "assertions": []any{}}).Want(422)
	b.Post("/test-runs", map[string]any{"test_case_ids": []string{testID}}).Want(404)
	b.Post("/test-runs/report", map[string]any{"test_case_id": testID, "status": "passed", "duration_ms": 1, "results": []any{}}).Want(404)
	b.Post("/routes/preview", map[string]any{"event_id": eventID}).Want(404)
	b.Post("/previews/mapping", map[string]any{"event_id": eventID, "definition": mappingBody["definition"]}).Want(404)
	b.Post("/capture-observers", map[string]any{"endpoint_id": epID, "name": "Other observer", "enabled": true, "allow_unsigned": false}).Want(404)

	b.Post("/schema/infer", map[string]string{"event_id": eventID}).Want(404)
	b.Post("/schema/infer-original", map[string]string{"event_id": eventID}).Want(404)
	b.Post("/schema/validate", map[string]any{"schema": map[string]any{}, "event_id": eventID}).Want(404)
	b.Post("/endpoints", map[string]any{"name": "x", "project_id": project}).Want(422)
	b.Post("/signatures", map[string]any{"signing": map[string]any{"provider": "github", "secret": "s"}, "endpoint_id": epID, "body": "x"}).Want(404)

	for _, path := range []string{"/events?q=" + marker, "/events", "/deliveries", "/replays", "/mocks", "/test-cases",
		"/test-runs", "/test-suites", "/monitors", "/incidents", "/contracts", "/performance/profiles", "/audit-log?limit=200"} {
		resp := b.Get(path).Want(200)
		for _, foreign := range []string{marker, eventID, monitor.ID, incidentID, contractID, profile.ID, "A endpoint"} {
			if strings.Contains(string(resp.Raw), foreign) {
				t.Errorf("%s of workspace B contains data of workspace A", path)
			}
		}
	}
	if o := b.Get("/metrics/overview").Want(200).Map(); o["events"] != float64(0) || o["attempts"] != float64(0) {
		t.Errorf("metrics of B count activity of A: %v", o)
	}
	for _, kind := range []string{"events", "deliveries", "audit_log", "configuration"} {
		resp := b.Get("/export?type=" + kind)
		if resp.Status == 429 {
			time.Sleep(11 * time.Second)
			resp = b.Get("/export?type=" + kind)
		}
		if resp.Want(200); strings.Contains(string(resp.Raw), marker) || strings.Contains(string(resp.Raw), "A destination") || strings.Contains(string(resp.Raw), epID) {
			t.Errorf("export %s of workspace B contains data of workspace A", kind)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", env.BaseURL+"/api/v1/stream", nil)
	req.Header.Set("Authorization", "Bearer "+bTok.Token)
	stream, err := http.DefaultClient.Do(req)
	if err != nil || stream.StatusCode != 200 {
		t.Fatalf("stream: %v", err)
	}
	defer stream.Body.Close()
	got := make(chan string, 50)
	go func() {
		sc := bufio.NewScanner(stream.Body)
		for sc.Scan() {
			got <- sc.Text()
		}
	}()
	time.Sleep(200 * time.Millisecond)
	send(t, epURL, `{"marker":"`+marker+`","live":true}`, nil)
	timeout := time.After(1500 * time.Millisecond)
loop:
	for {
		select {
		case line := <-got:
			if strings.Contains(line, "data:") && strings.Contains(line, "method") {
				t.Fatalf("workspace B received a live event of workspace A: %s", line)
			}
		case <-timeout:
			break loop
		}
	}

	if e := a.Get("/endpoints/" + epID).Want(200).Map(); e["name"] != "A endpoint" || e["secret_count"] != float64(1) {
		t.Errorf("endpoint of A was modified: %v", e)
	}
	if d := a.Get("/destinations/" + destID).Want(200).Map(); d["name"] != "A destination" {
		t.Errorf("destination of A was modified")
	}
	a.Get("/routes/" + routeID).Want(200)
	a.Get("/events/" + eventID).Want(200)
	a.Get("/events/" + event2).Want(200)
	a.Get("/mocks/" + mockID).Want(200)
	if n := len(a.Get("/mocks/" + mockID + "/rules").Want(200).List()); n != 1 {
		t.Errorf("mock rules of A changed: %d", n)
	}
	a.Get("/mocks/" + recordingMockID + "/rules/" + recordingRuleID + "/recording").Want(200)
	if row := a.Get("/contracts/" + contractID).Want(200).Map(); row["revision"] != float64(1) || row["approved_revision"] != float64(1) {
		t.Error("customer contract of A changed")
	}
	if row := a.Get("/performance/profiles/" + profile.ID).Want(200).Map(); row["revision"] != float64(1) {
		t.Error("performance profile of A changed")
	}
	if row := a.Get("/performance/runs/" + performanceRunID).Want(200).Map(); row["cancelled"] != false {
		t.Error("performance run of A was cancelled")
	}
	a.Get("/test-cases/" + testID).Want(200)
	a.Get("/projects").Want(200)
	if n := len(a.Get("/workspace/members").Want(200).List()); n != 1 {
		t.Errorf("members of A changed: %d", n)
	}
	a.WithToken(tokenA.Str("secret")).Get("/endpoints").Want(200)

	pool := env.App.Pool
	_, err = pool.Exec(ctx, `INSERT INTO routes (id, workspace_id, endpoint_id, name) VALUES ($1, $2, $3, 'cross')`, ids.New(), b.Workspace, epID)
	if err == nil {
		t.Error("composite foreign key must reject a route of workspace B on an endpoint of workspace A")
	}
	_, err = pool.Exec(ctx, `INSERT INTO deliveries (id, workspace_id, event_id, destination_id, trigger, status, max_attempts, next_attempt_at, deadline_at)
		VALUES ($1, $2, $3, $4, 'replay', 'pending', 1, now(), now())`, ids.New(), b.Workspace, eventID, bDest)
	if err == nil {
		t.Error("composite foreign key must reject a delivery of workspace B for an event of workspace A")
	}
	_, err = pool.Exec(ctx, `INSERT INTO route_destinations (route_id, destination_id, workspace_id) VALUES ($1, $2, $3)`, routeID, bDest, a.Workspace)
	if err == nil {
		t.Error("composite foreign key must reject linking a route of A to a destination of B")
	}
}
