package integration

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/schema"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func mappingProfile(f *fixture, name, expression, grouping string) api.MappingReference {
	f.t.Helper()
	row := f.c.Post("/mapping-profiles", map[string]any{"name": name, "definition": schema.MappingDefinition{
		InputFormat: "json", OutputFormat: "json", Expression: expression, GroupingKey: grouping,
	}}).Want(201).Map()
	return api.MappingReference{ID: row["id"].(string), Revision: 1}
}

func connectorStep(b connectors.Binding, ref api.MappingReference) api.WorkflowStep {
	return api.WorkflowStep{ID: "invoke", Kind: "connector", Mapping: &ref, Connector: &api.WorkflowConnectorAction{
		Action: b.Action, Version: b.Version, BindingID: b.ID,
	}}
}

func workflowConnectorReceipt(f *connectorFixture, b connectors.Binding, run string) api.ConnectorReceipt {
	f.t.Helper()
	var detail api.WorkflowRunDetail
	f.c.Get("/workflow-runs/" + run).Want(200).JSON(&detail)
	var delivery string
	for _, step := range detail.Steps {
		if step.StepID == "invoke" && step.DeliveryID != nil {
			delivery = *step.DeliveryID
		}
	}
	if delivery == "" {
		f.t.Fatalf("run has no correlated delivery for connector step: %+v", detail.Steps)
	}
	var receipts api.Page[api.ConnectorReceipt]
	f.c.Get(invocations(b)).Want(200).JSON(&receipts)
	for _, receipt := range receipts.Items {
		if receipt.ID == delivery {
			return receipt
		}
	}
	f.t.Fatal("workflow effect is missing from the shared connector receipt history")
	return api.ConnectorReceipt{}
}

func (f *connectorFixture) acknowledge(b connectors.Binding, key string, input api.ConnectorInput, throughWorkflow bool) {
	f.t.Helper()
	if !throughWorkflow {
		f.assertReceipt(b, f.invoke(b, key, input), "acknowledged")
		return
	}
	ref := mappingProfile(f.fixture, b.Action+" input", "body", "")
	steps := []api.WorkflowStep{connectorStep(b, ref), {
		ID: "verified", Kind: "branch", After: []string{"invoke"}, When: "params.invoke == 'succeeded'",
	}}
	var subscriber <-chan received
	var subscriberKey string
	if b.Action == "postgres.insert" {
		t := f.t.(*testing.T)
		app, customer := publisherFixture(t, f.fixture)
		deliveries := make(chan received, 1)
		destination, _ := automationSink(t, f.fixture, func(w http.ResponseWriter, body []byte, header http.Header) {
			deliveries <- received{Body: body, Header: header.Clone(), DeliveryID: header.Get("webhook-id")}
			w.WriteHeader(204)
		})
		subscriber = deliveries
		subscriberKey = subscribe(f.fixture, app, customer, destination, "invoice.paid", false).Key.Secret
		mapped := mappingProfile(f.fixture, "SQL handoff", "{'source':'postgres'}", "")
		steps = append(steps, api.WorkflowStep{ID: "webhook", Kind: "publish", After: []string{"verified"},
			When: "params.verified == 'succeeded'", Mapping: &mapped,
			Publication: &api.WorkflowPublishAction{PublisherID: strings.TrimPrefix(app, "/publishers/"), Topic: "invoice.paid"}})
	}
	w := createWorkflow(f.fixture, steps...)
	raw, _ := json.Marshal(input)
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		f.t.Fatal(err)
	}
	run := runWorkflow(f.fixture, f.c, w, key, document)
	workflowState(f.fixture, run.ID, "succeeded")
	if subscriber != nil {
		t := f.t.(*testing.T)
		got := mustReceive(t, subscriber)
		if !verifyPublisherMAC(t, got, subscriberKey) || !bytes.Contains(got.Body, []byte(`"data":{"source":"postgres"}`)) {
			t.Fatal("subscriber did not verify the Postgres handoff")
		}
		if countRows(f.fixture, `SELECT count(*) FROM audit_log WHERE action='workflow.dispatch' AND target_id=$1`, run.ID) != 2 {
			t.Fatal("Postgres and subscriber dispatch did not have separate mandatory audits")
		}
		if countRows(f.fixture, `SELECT count(*) FROM workflow_steps s JOIN deliveries d
			ON (d.workspace_id,d.publication_id)=(s.workspace_id,s.publication_id)
			JOIN delivery_attempts a ON a.delivery_id=d.id WHERE s.run_id=$1 AND s.step_id='webhook'
			AND d.id=$2 AND d.status='succeeded' AND a.transmission_reserved_at IS NOT NULL`, run.ID, got.DeliveryID) != 1 {
			t.Fatal("signed subscriber request did not match this workflow's publication and attempt")
		}
	}

	r := workflowConnectorReceipt(f, b, run.ID)
	if r.Status != "acknowledged" || r.TransmissionID == nil ||
		countRows(f.fixture, `SELECT count(*) FROM delivery_attempts WHERE delivery_id=$1 AND id=$2 AND transmission_protected
			AND transmission_reserved_at IS NOT NULL AND response_body IS NULL`, r.ID, *r.TransmissionID) != 1 ||
		countRows(f.fixture, `SELECT count(*) FROM workflow_steps WHERE run_id=$1 AND step_id='verified' AND status='succeeded'`, run.ID) != 1 {
		f.t.Fatalf("workflow connector result did not agree with the reserved attempt and branch: %+v", r)
	}
}

func TestWorkflowConnectorCatalogDrivers(t *testing.T) {
	for _, entry := range []struct {
		name string
		run  func(*testing.T, bool)
	}{
		{"postgres", postgresAction}, {"nats", natsAction}, {"mqtt", mqttAction}, {"amqp", amqpAction},
		{"kafka", kafkaAction}, {"s3", s3Action}, {"smtp", smtpAction},
		{"slack", slackAction}, {"pumble", pumbleAction}, {"teams", teamsAction}, {"discord", discordAction},
	} {
		t.Run(entry.name, func(t *testing.T) { entry.run(t, true) })
	}
	t.Run("http", TestWorkflowProtectedBranch)
}

func TestWorkflowProtectedBranch(t *testing.T) {
	f := connectorTest(t)
	const credential = "protected-ordinary-field-echo"
	requests := make(chan []byte, 1)
	published := make(chan received, 1)
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+credential {
			t.Error("receiver did not get enrolled credential")
		}
		body, _ := io.ReadAll(r.Body)
		requests <- body
		// The receiver can make its bounded acknowledgement depend on a
		// protected value without copying that value into the response.
		if r.Header.Get("Authorization") == "Bearer "+credential && string(body) == "reject" {
			w.WriteHeader(http.StatusForbidden)
		}
		_, _ = io.WriteString(w, `{"ordinary":"`+credential+`","approved":true}`)
	}))
	defer peer.Close()
	b := f.binding("http.post", peer.URL)
	f.secret(&b, api.DestinationAuth{Type: "bearer", Token: credential})
	f.c.Post("/connectors", f.proof(b)).Want(201)
	input := mappingProfile(f.fixture, "Connector input", "{'payload': body.message}", "")
	body := mappingProfile(f.fixture, "Publication payload", "{'message': body.message}", "")
	app, customer := publisherFixture(t, f.fixture)
	dest, _ := automationSink(t, f.fixture, func(w http.ResponseWriter, body []byte, headers http.Header) {
		published <- received{Body: body, Header: headers}
		w.WriteHeader(204)
	})
	sub := subscribe(f.fixture, app, customer, dest, "invoice.paid", false)
	w := createWorkflow(f.fixture, connectorStep(b, input),
		api.WorkflowStep{ID: "blocked", Kind: "branch", After: []string{"invoke"}, When: "has(body.approved)"},
		api.WorkflowStep{ID: "notify", Kind: "publish", After: []string{"invoke"},
			When: "params.invoke == 'succeeded'", Mapping: &body, Publication: &api.WorkflowPublishAction{
				PublisherID: strings.TrimPrefix(app, "/publishers/"), Topic: "invoice.paid",
			}},
	)
	run := runWorkflow(f.fixture, f.c, w, "publish-after-connector", map[string]any{"message": "pinned"})
	got := mustReceive(t, published)
	workflowState(f.fixture, run.ID, "succeeded")
	if !verifyPublisherMAC(t, got, sub.Key.Secret) || bytes.Contains(got.Body, []byte(credential)) || !bytes.Contains(got.Body, []byte(`"data":{"message":"pinned"}`)) {
		t.Fatal("subscriber did not receive the signed mapped publication")
	}
	var steps api.WorkflowRunDetail
	detail := f.c.Get("/workflow-runs/" + run.ID).Want(200)
	detail.JSON(&steps)
	if len(steps.Steps) != 3 || steps.Steps[0].Status != "skipped" || steps.Steps[2].PublicationID == nil || bytes.Contains(detail.Raw, []byte(credential)) {
		t.Fatalf("protected results changed a branch or publication receipt: %s", detail.Raw)
	}
	var envelope struct{ ID string }
	if json.Unmarshal(got.Body, &envelope) != nil || *steps.Steps[2].PublicationID != envelope.ID {
		t.Fatal("publication ID differs between workflow and receiver")
	}
	if countRows(f.fixture, `SELECT count(*) FROM deliveries d JOIN delivery_attempts a ON a.delivery_id=d.id
		WHERE d.publication_id=$1 AND d.status='succeeded' AND a.transmission_reserved_at IS NOT NULL`, envelope.ID) != 1 {
		t.Fatal("publication did not use a charged attempt")
	}
	r := workflowConnectorReceipt(f, b, run.ID)
	if r.Status != "acknowledged" || r.TransmissionID == nil || countRows(f.fixture,
		`SELECT count(*) FROM delivery_attempts WHERE id=$1 AND response_body IS NULL AND response_status IS NULL`, *r.TransmissionID) != 1 {
		t.Fatal("credential echo crossed the connector result boundary")
	}
	select {
	case message := <-requests:
		if string(message) != "pinned" {
			t.Fatalf("connector input was %q", message)
		}
	default:
		t.Fatal("connector did not send a request")
	}
	token := f.c.Post("/tokens", map[string]any{"name": "Use-only connector", "scopes": []string{
		"workflows:run", "workflows:read", "destinations:write", "connectors:read", "connectors:invoke",
		"connectors:http", "auth-profiles:use", "routes:read", "publishing:read", "publishing:send",
	}}).Want(201).Str("secret")
	useOnly := f.env.NewClient().WithToken(token)
	var protected api.WorkflowRunDetail
	useOnly.Get("/workflow-runs/" + run.ID).Want(200).JSON(&protected)
	if protected.Status != "evidence_unavailable" || protected.CompletedAt != nil || len(protected.Steps) != 0 {
		t.Fatal("credential-use authority exposed another run's protected receiver disposition")
	}
	for _, message := range []string{"pinned", "reject"} {
		denied := runWorkflow(f.fixture, useOnly, w, ids.New(), map[string]any{"message": message})
		workflowState(f.fixture, denied.ID, "failed")
		if countRows(f.fixture, `SELECT count(*) FROM workflow_steps WHERE run_id=$1 AND step_id='invoke' AND status='action_denied'`, denied.ID) != 1 {
			t.Fatal("use-only run exposed a receiver-controlled disposition")
		}
	}
	if len(requests) != 0 || len(published) != 0 {
		t.Fatal("a use-only run reached the protected receiver or the subscriber")
	}
	authorizedFailure := runWorkflow(f.fixture, f.c, w, ids.New(), map[string]any{"message": "reject"})
	workflowState(f.fixture, authorizedFailure.ID, "failed")
	if got := workflowConnectorReceipt(f, b, authorizedFailure.ID); got.Status != "rejected" {
		t.Fatalf("authorized result grant did not retain bounded failure: %+v", got)
	}
	if len(requests) != 1 || len(published) != 0 {
		t.Fatal("receiver rejection did not stop the authorized publication")
	}
}

func TestWorkflowActionOutcome(t *testing.T) {
	for _, outcome := range []string{"denied", "cancelled", "restart", "held"} {
		t.Run(outcome, func(t *testing.T) {
			public, signer, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatal(err)
			}
			f := connectorTest(t, func(c *testutilConfig) {
				c.Role = "api"
				c.EffectReceiptKey = public
			})
			var calls atomic.Int32
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				calls.Add(1)
				if outcome == "held" {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err == nil {
						_ = conn.Close()
					}
					return
				}
				w.WriteHeader(204)
			}))
			defer peer.Close()
			b := f.binding("http.post", peer.URL)
			f.c.Post("/connectors", f.proof(b)).Want(201)
			ref := mappingProfile(f.fixture, "Input", "body", "")
			w := createWorkflow(f.fixture, connectorStep(b, ref))
			key := ids.New()
			run := runWorkflow(f.fixture, f.c, w, key, map[string]any{"payload": "fixture"})
			if err := f.env.App.Store.AdvanceWorkflows(t.Context()); err != nil {
				t.Fatal(err)
			}
			wantRun, wantReceipt, wantCalls := "succeeded", "acknowledged", int32(1)
			switch outcome {
			case "denied":
				f.c.Do("DELETE", "/connectors/"+b.ID, nil).Want(204)
				wantRun, wantReceipt, wantCalls = "failed", "denied", 0
			case "cancelled":
				f.c.Post("/workflow-runs/"+run.ID+"/cancel", nil).Want(204)
				wantRun, wantReceipt, wantCalls = "cancelled", "cancelled", 0
			case "held":
				wantRun, wantReceipt = "held", "held"
			}
			testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) {
				c.Role, c.DestinationAttestationKey = "worker", f.env.Cfg.DestinationAttestationKey
			}, Engine: delivery.Config{PollInterval: 50 * time.Millisecond}})
			workflowState(f.fixture, run.ID, wantRun)
			r := workflowConnectorReceipt(f, b, run.ID)
			if r.Status != wantReceipt || calls.Load() != wantCalls || (r.TransmissionID != nil) != (wantCalls == 1) {
				t.Fatalf("unexpected receipt or receiver count: %+v, %d calls", r, calls.Load())
			}
			if outcome == "held" {
				again := runWorkflow(f.fixture, f.c, w, key, map[string]any{"payload": "fixture"})
				if again.ID != run.ID || calls.Load() != 1 {
					t.Fatal("recovering the ambiguous run repeated the effect")
				}
				evidence := store.ConnectorSettlement{Purpose: "connector.settlement", WorkspaceID: f.c.Workspace,
					BindingID: b.ID, InvocationID: r.ID, TransmissionID: *r.TransmissionID, Generation: r.Generation,
					Action: b.Action, Version: b.Version, Disposition: "applied", ExpiresAt: time.Now().Add(time.Minute)}
				f.c.Post(invocations(b)+"/"+r.ID+"/reconcile", signConnectorDocument(t, signer, evidence)).Want(200)
				workflowState(f.fixture, run.ID, "succeeded")
				if calls.Load() != 1 {
					t.Fatal("reconciliation retransmitted a settled effect")
				}
			}
		})
	}
}

func TestWorkflowActionOutcomeReconcilesPublication(t *testing.T) {
	for _, test := range []struct {
		name, disposition, want string
		cancel, revoke          bool
	}{
		{name: "applied", disposition: "applied", want: "succeeded"},
		{name: "no effect", disposition: "no_effect", want: "cancelled"},
		{name: "cancelled during hold", disposition: "applied", want: "cancelled", cancel: true},
		{name: "binding revoked during hold", disposition: "applied", want: "failed", revoke: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			public, signer, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatal(err)
			}
			f := connectorTest(t, func(c *testutilConfig) { c.EffectReceiptKey = public })
			var wire atomic.Int32
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				wire.Add(1)
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					_ = conn.Close()
				}
			}))
			defer receiver.Close()
			b := f.binding("http.post", receiver.URL)
			f.c.Post("/connectors", f.proof(b)).Want(201)
			publisher, customer := publisherFixture(t, f.fixture)
			signed := make(chan received, 1)
			dest, _ := automationSink(t, f.fixture, func(w http.ResponseWriter, body []byte, header http.Header) {
				signed <- received{Body: body, Header: header}
				w.WriteHeader(204)
			})
			sub := subscribe(f.fixture, publisher, customer, dest, "invoice.paid", false)
			ref := mappingProfile(f.fixture, "Pinned input", "body", "")
			w := createWorkflow(f.fixture, connectorStep(b, ref), api.WorkflowStep{
				ID: "notify", Kind: "publish", After: []string{"invoke"}, When: "params.invoke == 'succeeded'", Mapping: &ref,
				Publication: &api.WorkflowPublishAction{PublisherID: strings.TrimPrefix(publisher, "/publishers/"), Topic: "invoice.paid"},
			})
			run := runWorkflow(f.fixture, f.c, w, ids.New(), map[string]any{"payload": "settled"})
			workflowState(f.fixture, run.ID, "held")
			if countRows(f.fixture, `SELECT count(*) FROM workflow_steps WHERE run_id=$1 AND step_id='notify' AND status<>'pending'`, run.ID) != 0 {
				t.Fatal("holding the connector terminalized its successor")
			}
			receipt := workflowConnectorReceipt(f, b, run.ID)
			if receipt.TransmissionID == nil {
				t.Fatal("held invocation lost its transmission")
			}
			if test.cancel {
				f.c.Post("/workflow-runs/"+run.ID+"/cancel", nil).Want(204)
			}
			if test.revoke {
				f.c.Delete("/connectors/" + b.ID).Want(204)
			}
			proof := store.ConnectorSettlement{Purpose: "connector.settlement", WorkspaceID: f.c.Workspace, BindingID: b.ID,
				InvocationID: receipt.ID, TransmissionID: *receipt.TransmissionID, Generation: receipt.Generation, Action: b.Action,
				Version: b.Version, Disposition: test.disposition, ExpiresAt: time.Now().Add(time.Minute)}
			var settled api.ConnectorReceipt
			f.c.Post(invocations(b)+"/"+receipt.ID+"/reconcile", signConnectorDocument(t, signer, proof)).Want(200).JSON(&settled)
			if test.disposition == "applied" && (settled.Status != "acknowledged" || settled.TransmissionID == nil ||
				*settled.TransmissionID != *receipt.TransmissionID) {
				t.Fatal("signed evidence did not settle the original invocation")
			}
			workflowState(f.fixture, run.ID, test.want)
			if test.revoke && countRows(f.fixture, `SELECT count(*) FROM workflow_steps WHERE run_id=$1 AND step_id='invoke' AND status='action_denied'`, run.ID) != 1 {
				t.Fatal("workflow accepted a revoked binding's result for progression")
			}
			if test.want == "succeeded" {
				actual := mustReceive(t, signed)
				if !verifyPublisherMAC(t, actual, sub.Key.Secret) || !bytes.Contains(actual.Body, []byte(`"payload":"settled"`)) {
					t.Fatal("signed reconciliation lost the pinned publication")
				}
			} else if len(signed) != 0 || countRows(f.fixture, "SELECT count(*) FROM publications") != 0 {
				t.Fatal("reconciliation started a publication without authority to resume")
			}
			if wire.Load() != 1 {
				t.Fatalf("reconciliation repeated the connector: %d", wire.Load())
			}
		})
	}
}

func TestWorkflowPublicationBudget(t *testing.T) {
	f := automationAPI(t)
	app, first := publisherFixture(t, f)
	second := f.c.Post(app+"/customers", map[string]string{"name": "Another buyer"}).Want(201).Str("id")
	sink, destination := automationSink(t, f, nil)
	subscribe(f, app, first, sink, "invoice.paid", false)
	subscribe(f, app, second, sink, "invoice.paid", false)
	sqlExec(f, "UPDATE workspaces SET outbound_root_limit=1 WHERE id=$1", f.c.Workspace)
	payload := mappingProfile(f, "Publication input", "body", "")
	w := createWorkflow(f, api.WorkflowStep{ID: "notify", Kind: "publish", Mapping: &payload,
		Publication: &api.WorkflowPublishAction{PublisherID: strings.TrimPrefix(app, "/publishers/"), Topic: "invoice.paid"}})
	run := runWorkflow(f, f.c, w, ids.New(), map[string]any{"order": "fixture"})
	automationWorker(t, f, delivery.Config{})
	workflowState(f, run.ID, "failed")
	if len(destination) != 0 || countRows(f, "SELECT count(*) FROM publications") != 0 ||
		countRows(f, "SELECT count(*) FROM workflow_steps WHERE run_id=$1 AND status='action_denied'", run.ID) != 1 {
		t.Fatal("denied publication left a queued effect, subscriber request or incorrect disposition")
	}
}

func TestWorkflowProtectedBranchDeliveryStream(t *testing.T) {
	for _, outcome := range []string{"settled", "reaped"} {
		t.Run(outcome, func(t *testing.T) {
			f := connectorTestWithOptions(t, testutil.Options{Engine: delivery.Config{
				Concurrency: 1, PollInterval: 50 * time.Millisecond,
			}})
			var calls atomic.Int32
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer stream-fixture-credential" {
					t.Error("connector omitted its enrolled credential")
				}
				_, _ = io.Copy(io.Discard, r.Body)
				calls.Add(1)
				w.WriteHeader(204)
			}))
			defer peer.Close()
			b := f.binding("http.post", peer.URL)
			f.secret(&b, api.DestinationAuth{Type: "bearer", Token: "stream-fixture-credential"})
			f.c.Post("/connectors", f.proof(b)).Want(201)
			ref := mappingProfile(f.fixture, "Stream test input", "body", "")
			w := createWorkflow(f.fixture, connectorStep(b, ref))
			crashed := make(chan string, 1)
			if outcome == "reaped" {
				f.env.App.Engine.CrashBeforeRecord = func(c *store.ClaimedDelivery) bool {
					if c.ConnectorID != b.ID {
						return false
					}
					crashed <- c.ID
					return true
				}
			}

			const producer = "stream-fixture-producer"
			ep, endpointURL := f.endpoint(map[string]any{
				"verification": map[string]string{"provider": "github"}, "secret": producer, "reject_invalid": true,
			})
			f.route(ep, []string{f.destination("Ordinary delivery", newSink(t).URL, nil)}, nil)
			token := f.c.Post("/tokens", map[string]any{"name": "Use-only subscriber", "scopes": []string{
				"deliveries:read", "connectors:read", "connectors:invoke", "connectors:http", "auth-profiles:use",
			}}).Want(201).Str("secret")
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.env.BaseURL+"/api/v1/stream?types=delivery", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("delivery stream returned %d", resp.StatusCode)
			}

			run := runWorkflow(f.fixture, f.c, w, ids.New(), map[string]any{"payload": outcome})
			wantRun, wantReceipt := "succeeded", "acknowledged"
			if outcome == "reaped" {
				select {
				case id := <-crashed:
					sqlExec(f.fixture, "UPDATE deliveries SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1", id)
				case <-ctx.Done():
					t.Fatal("connector did not reach the settlement boundary")
				}
				wantRun, wantReceipt = "held", "held"
			}
			workflowState(f.fixture, run.ID, wantRun)
			receipt := workflowConnectorReceipt(f, b, run.ID)
			if receipt.Status != wantReceipt || calls.Load() != 1 {
				t.Fatalf("expected a real %s connector attempt, got %s, receiver calls %d", outcome, receipt.Status, calls.Load())
			}

			// An ordinary delivery through the same worker is the stream
			// barrier and proves the limited subscriber still receives updates.
			const payload = `{"barrier":true}`
			_, event := send(t, endpointURL, payload, githubSignature(t, producer, []byte(payload)))
			ordinary := f.waitDeliveries("&event_id="+event, "succeeded", 1, 5*time.Second)[0]["id"]
			scanner := bufio.NewScanner(resp.Body)
			for scanner.Scan() {
				data, ok := strings.CutPrefix(scanner.Text(), "data: ")
				if !ok {
					continue
				}
				var update struct {
					ID     string `json:"delivery_id"`
					Status string `json:"status"`
				}
				if err := json.Unmarshal([]byte(data), &update); err != nil {
					t.Fatal(err)
				}
				switch {
				case update.ID == receipt.ID:
					t.Fatalf("generic stream disclosed the protected %s disposition", outcome)
				case update.ID == ordinary && update.Status == "succeeded":
					return
				}
			}
			t.Fatalf("ordinary delivery update missing from stream: %v", scanner.Err())
		})
	}
}

func TestWorkflowConnectorWorkspaceSlotIsolation(t *testing.T) {
	f := connectorTest(t, func(c *testutilConfig) { c.Role = "api" })
	other := *f.c
	other.Workspace = f.c.Post("/workspaces", map[string]string{"name": "Second connector workspace"}).Want(201).Str("id")
	f2 := *f.fixture
	f2.c = &other

	arrivals := make(chan string, 4)
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		arrivals <- string(b)
		w.WriteHeader(204)
	}))
	defer peer.Close()
	enroll := func(f *connectorFixture, data string) api.WorkflowRun {
		b := f.binding("http.post", peer.URL)
		f.c.Post("/connectors", f.proof(b)).Want(201)
		ref := mappingProfile(f.fixture, "Connector payload", "body", "")
		w := createWorkflow(f.fixture, connectorStep(b, ref))
		return runWorkflow(f.fixture, f.c, w, ids.New(), map[string]any{"payload": data})
	}
	a := enroll(f, "first")
	b := enroll(&connectorFixture{fixture: &f2, key: f.key}, "second")
	st := f.env.App.Store
	if err := st.AdvanceWorkflows(t.Context()); err != nil {
		t.Fatal(err)
	}
	sqlExec(f.fixture, "UPDATE deliveries SET next_attempt_at=clock_timestamp()-interval '30 seconds' WHERE workspace_id=$1 AND connector_id IS NOT NULL", f.c.Workspace)
	lock, err := st.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback(context.Background())
	if _, err := lock.Exec(t.Context(), "SELECT pg_advisory_xact_lock(762451,hashtext($1))", f.c.Workspace); err != nil {
		t.Fatal(err)
	}
	testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) {
		c.Role, c.DestinationAttestationKey = "worker", f.env.Cfg.DestinationAttestationKey
	}, Engine: delivery.Config{PollInterval: 50 * time.Millisecond}})
	wait := func(want string) {
		t.Helper()
		select {
		case got := <-arrivals:
			if got != want {
				t.Fatalf("received %q instead of %q", got, want)
			}
		case <-time.After(7 * time.Second):
			t.Fatalf("independent receiver did not receive %q", want)
		}
	}
	wait("second")
	workflowState(&f2, b.ID, "succeeded")
	if err := lock.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	wait("first")
	workflowState(f.fixture, a.ID, "succeeded")
}
