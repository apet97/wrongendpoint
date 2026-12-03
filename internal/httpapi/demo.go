package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/wrongendpoint/wrongendpoint/internal/delivery"
	"github.com/wrongendpoint/wrongendpoint/internal/ids"
	"github.com/wrongendpoint/wrongendpoint/internal/netutil"
	"github.com/wrongendpoint/wrongendpoint/internal/rules"
	"github.com/wrongendpoint/wrongendpoint/internal/signature"
	"github.com/wrongendpoint/wrongendpoint/internal/store"
	"github.com/wrongendpoint/wrongendpoint/internal/testkit"
	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

// demoSink is the only destination demo workspaces can forward to. It is a controlled
// receiver with predictable behavior:
//
//	/demo/sink/ok     200
//	/demo/sink/flaky  503 about half of the time
//	/demo/sink/fail   500 always
//	/demo/sink/slow   200 after 1.5 s
func demoSink() http.Handler {
	limiter := netutil.NewKeyedLimiter(20, 100, 50_000)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !limiter.Allow(netutil.ClientIP(r, nil)) {
			http.Error(w, `{"error":"rate_limited"}`, http.StatusTooManyRequests)
			return
		}
		n, _ := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 2<<20))
		w.Header().Set("Content-Type", "application/json")
		behavior := strings.TrimPrefix(r.URL.Path, "/demo/sink/")
		respond := func(status int, msg string) {
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(map[string]any{"sink": behavior, "received_bytes": n, "message": msg, //nolint:errcheck
				"delivery_id": r.Header.Get(delivery.HeaderDeliveryID), "attempt": r.Header.Get(delivery.HeaderAttempt)})
		}
		switch behavior {
		case "ok":
			respond(http.StatusOK, "accepted")
		case "flaky":
			if rand.IntN(2) == 0 { //nolint:gosec
				w.Header().Set("Retry-After", "2")
				respond(http.StatusServiceUnavailable, "temporarily unavailable; retry")
				return
			}
			respond(http.StatusOK, "accepted")
		case "fail":
			respond(http.StatusInternalServerError, "this sink always fails")
		case "slow":
			select {
			case <-time.After(1500 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			respond(http.StatusOK, "accepted after a delay")
		default:
			respond(http.StatusNotFound, "unknown sink")
		}
	})
}

// createDemo creates an isolated demo user and workspace filled with synthetic data.
// Demo workspaces have strict quotas, expire automatically and can only forward to demoSink
// (enforced by the outbound host allow-list that demo mode installs).
func (s *Server) createDemo(ctx context.Context) (string, error) {
	var userID, wsID string
	expires := time.Now().Add(s.cfg.DemoTTL)
	err := s.store.Tx(ctx, func(tx pgx.Tx) error {
		u, err := s.store.CreateUser(ctx, tx, "demo-"+ids.Token(8)+"@demo.invalid", "Demo visitor", "!", false, true)
		if err != nil {
			return err
		}
		ws, err := s.store.CreateWorkspace(ctx, tx, "Demo workspace", u.ID, store.WorkspaceDefaults{
			RetentionDays: 1, MaxEvents: 500, MaxStorageBytes: 20 << 20, MaxBodyBytes: 256 << 10, IngestRatePerSec: 5, Demo: true, ExpiresAt: &expires})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE workspaces SET max_endpoints = 6, max_destinations = 6, max_mocks = 3 WHERE id = $1`, ws.ID); err != nil {
			return err
		}
		// Demo visitors are members, not owners: workspace administration stays closed.
		if _, err := tx.Exec(ctx, `UPDATE memberships SET role = 'member' WHERE workspace_id = $1 AND user_id = $2`, ws.ID, u.ID); err != nil {
			return err
		}
		userID, wsID = u.ID, ws.ID
		return nil
	})
	if err != nil {
		return "", err
	}
	if err := s.SeedSynthetic(ctx, wsID, userID, "demo"); err != nil {
		s.log.Error("seed demo workspace", "error", err, "workspace_id", wsID)
	}
	return userID, nil
}

// SeedSynthetic fills a workspace with a synthetic dataset: endpoints, destinations that
// point at the built-in sink, routes, captured events (valid, invalid and expired
// signatures), a mock API and saved tests. It is used for demo sessions and by
// `wrongendpoint-server seed`.
func (s *Server) SeedSynthetic(ctx context.Context, ws, userID, origin string) error {
	sink := s.cfg.IngestBaseURL.String() + "/demo/sink/"
	fast := api.RetryPolicy{MaxAttempts: 4, InitialBackoffMs: 2000, MaxBackoffMs: 15000, Multiplier: 2, Jitter: 0.2, MaxAgeSeconds: 3600,
		RetryOnStatus: []string{"408", "429", "5xx"}, RetryOnNetwork: true}
	mkDest := func(name, behavior, desc string) (string, error) {
		return s.store.CreateDestination(ctx, ws, &api.Destination{Name: name, Description: desc, URL: sink + behavior, AuthType: "none",
			TimeoutMs: 5000, MaxConcurrency: 4, RetryPolicy: fast, VerificationCode: "we-verify-" + ids.Token(16)}, nil, true, "built_in_sink")
	}
	billing, err := mkDest("Billing service", "ok", "Always answers 200.")
	if err != nil {
		return err
	}
	analytics, err := mkDest("Analytics pipeline", "flaky", "Fails about half of the time; shows retries.")
	if err != nil {
		return err
	}
	crm, err := mkDest("Legacy CRM", "fail", "Always answers 500; shows dead letters.")
	if err != nil {
		return err
	}

	const stripeSecret = "whsec_demoSyntheticSecretNotARealKey0001"
	const githubSecret = "demo-synthetic-github-secret"
	mkEndpoint := func(name, desc, provider, secret string) (*api.Endpoint, error) {
		e, err := s.store.CreateEndpoint(ctx, s.store.Pool, ws, userID, &api.Endpoint{Name: name, Description: desc, Token: ids.Token(16),
			ResponseStatus: 200, ResponseHeaders: map[string]string{"Content-Type": "application/json"}, ResponseBody: `{"received":true}`,
			Verification: signature.Policy{Provider: provider}})
		if err != nil {
			return nil, err
		}
		if secret != "" {
			if _, err := s.store.AddEndpointSecret(ctx, s.store.Pool, ws, e.ID, "demo", secret, nil); err != nil {
				return nil, err
			}
		}
		return e, nil
	}
	stripe, err := mkEndpoint("Stripe payments", "Synthetic Stripe events with signature verification.", signature.Stripe, stripeSecret)
	if err != nil {
		return err
	}
	github, err := mkEndpoint("GitHub repository", "Synthetic GitHub events with signature verification.", signature.GitHub, githubSecret)
	if err != nil {
		return err
	}
	orders, err := mkEndpoint("Orders (custom)", "Unsigned JSON, form and XML events.", signature.None, "")
	if err != nil {
		return err
	}

	routes := []api.Route{
		{EndpointID: stripe.ID, Name: "Payments to billing", Enabled: true, DestinationIDs: []string{billing},
			Filter: rules.Filter{Verification: "valid", Body: []rules.FieldMatch{{Name: "type", Op: "prefix", Value: "payment_intent."}}}},
		{EndpointID: stripe.ID, Name: "Compact events to analytics", Enabled: true, Position: 1, DestinationIDs: []string{analytics},
			Filter:    rules.Filter{Expression: `has(body.type) && body.livemode == false`},
			Transform: rules.Transform{SetHeaders: map[string]string{"X-Event-Type": "{{ body.type }}"}, BodyExpression: `{"event": body.type, "id": body.id, "amount": has(body.data.object.amount) ? body.data.object.amount : 0}`}},
		{EndpointID: github.ID, Name: "Pushes to analytics", Enabled: true, DestinationIDs: []string{analytics},
			Filter: rules.Filter{Headers: []rules.FieldMatch{{Name: "X-GitHub-Event", Op: "equals", Value: "push"}}}},
		{EndpointID: orders.ID, Name: "Orders to CRM", Enabled: true, DestinationIDs: []string{crm},
			Filter: rules.Filter{Methods: []string{"POST"}}},
	}
	for i := range routes {
		if _, err := s.store.SaveRoute(ctx, ws, &routes[i]); err != nil {
			return err
		}
	}

	send := func(e *api.Endpoint, templateID string, signing *api.SigningSpec) {
		t, ok := testkit.TemplateByID(templateID)
		if !ok {
			return
		}
		req, err := s.buildSend(ctx, ws, e, api.SendInput{Method: t.Method, Headers: t.Headers, Body: t.Body, Signing: signing}, origin)
		if err != nil {
			s.log.Warn("seed: build event", "error", err)
			return
		}
		s.ingest.Capture(ctx, e.Token, req)
	}
	endpointSigned := &api.SigningSpec{UseEndpointPolicy: true}
	old := time.Now().Add(-2 * time.Hour)
	send(github, "github.ping", endpointSigned)
	send(stripe, "stripe.checkout.session.completed", endpointSigned)
	send(orders, "generic.xml", nil)
	send(github, "github.pull_request.opened", endpointSigned)
	send(stripe, "stripe.invoice.payment_failed", &api.SigningSpec{Provider: signature.Stripe, Secret: "whsec_aWrongSecretUsedToShowAnInvalidSignature"})
	send(orders, "generic.form", nil)
	send(stripe, "stripe.payment_intent.succeeded", &api.SigningSpec{UseEndpointPolicy: true, Timestamp: &old})
	send(github, "github.push", endpointSigned)
	send(orders, "generic.order.created", nil)
	send(stripe, "stripe.payment_intent.succeeded", endpointSigned)

	// A mock API.
	m, err := s.store.CreateMock(ctx, ws, &api.Mock{Name: "Payments API (mock)", Description: "A small programmable API.", Token: ids.Token(16), RecordRequests: true})
	if err != nil {
		return err
	}
	mockRules := []api.MockRule{
		{MockID: m.ID, Name: "Get customer", Enabled: true, Method: "GET", Path: "/v1/customers/{id}", SequenceMode: "cycle",
			Responses: []api.MockResponse{{Status: 200, Template: true, JSON: map[string]any{"id": "{{ params.id }}", "object": "customer", "email": "{{ params.id }}@example.com", "created": "{{ now() }}"}}}},
		{MockID: m.ID, Name: "Create charge (declines every third request)", Enabled: true, Method: "POST", Path: "/v1/charges", SequenceMode: "cycle",
			Responses: []api.MockResponse{
				{Status: 201, Template: true, JSON: map[string]any{"id": "ch_{{ uuid() }}", "status": "succeeded", "amount": "{{ has(body.amount) ? body.amount : 0 }}"}},
				{Status: 201, Template: true, JSON: map[string]any{"id": "ch_{{ uuid() }}", "status": "succeeded", "amount": "{{ has(body.amount) ? body.amount : 0 }}"}},
				{Status: 402, JSON: map[string]any{"error": map[string]any{"code": "card_declined", "message": "Your card was declined."}}},
			}},
		{MockID: m.ID, Name: "Slow report", Enabled: true, Method: "GET", Path: "/v1/reports/*", SequenceMode: "cycle",
			Responses: []api.MockResponse{{Status: 200, DelayMs: 800, JSON: map[string]any{"status": "ready"}}}},
		{MockID: m.ID, Name: "Large amounts need review", Enabled: true, Method: "POST", Path: "/v1/charges", Priority: 10, SequenceMode: "cycle",
			Conditions: rules.Conditions{Body: []rules.FieldMatch{{Name: "amount", Op: "gt", Value: "100000"}}},
			Responses:  []api.MockResponse{{Status: 202, JSON: map[string]any{"status": "requires_review"}}}},
	}
	for i := range mockRules {
		if _, err := s.store.CreateMockRule(ctx, s.store.Pool, ws, &mockRules[i]); err != nil {
			return err
		}
	}

	// Saved tests.
	pi, _ := testkit.TemplateByID("stripe.payment_intent.succeeded")
	tests := []api.TestCase{
		{Name: "Signed Stripe payment is accepted and routed", Target: api.TestTarget{Type: "endpoint", ID: stripe.ID},
			Request:    api.TestRequest{Method: "POST", Path: "/", Headers: pi.Headers, Body: pi.Body},
			Signing:    &api.SigningSpec{Provider: signature.Stripe, UseEndpointPolicy: true},
			Assertions: []api.Assertion{{Type: "status", Value: "200"}, {Type: "verification", Value: "valid"}, {Type: "deliveries", Op: "gte", Value: "1"}}},
		{Name: "Mock returns the requested customer", Target: api.TestTarget{Type: "mock", ID: m.ID},
			Request: api.TestRequest{Method: "GET", Path: "/v1/customers/cus_42"},
			Assertions: []api.Assertion{{Type: "status", Value: "200"}, {Type: "body_json", Name: "id", Op: "equals", Value: "cus_42"},
				{Type: "header", Name: "Content-Type", Op: "contains", Value: "json"}}},
	}
	for i := range tests {
		if _, err := s.store.CreateTestCase(ctx, ws, &tests[i]); err != nil {
			return err
		}
	}
	return nil
}
