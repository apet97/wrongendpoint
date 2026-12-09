package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/netutil"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/redact"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/schema"
	"github.com/apet97/wrongendpoint/internal/signature"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testkit"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/danielgtaylor/huma/v2"
)

var testRunLimiter = netutil.NewKeyedLimiter(5, 100, 100_000)

func (s *Server) validateTestCase(ctx context.Context, ws string, t *api.TestCase) error {
	if strings.TrimSpace(t.Name) == "" {
		return errInvalid("name", "The name must not be empty.")
	}
	switch t.Target.Type {
	case "endpoint":
		if _, err := s.store.GetEndpoint(ctx, ws, t.Target.ID); err != nil {
			return errInvalid("target.id", "The endpoint does not exist in this workspace.")
		}
	case "mock":
		if _, err := s.store.GetMock(ctx, ws, t.Target.ID); err != nil {
			return errInvalid("target.id", "The mock does not exist in this workspace.")
		}
	case "destination":
		if _, err := s.store.GetDestination(ctx, ws, t.Target.ID, s.requireVerified()); err != nil {
			return errInvalid("target.id", "The destination does not exist in this workspace.")
		}
	case "url":
		u, err := url.Parse(t.Target.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
			return errInvalid("target.url", "The target URL must be an http(s) URL without credentials.")
		}
		t.Target.ID = ""
	default:
		return errInvalid("target.type", "Unknown target type.")
	}
	if t.Target.Type != "url" {
		t.Target.URL = ""
	}
	t.Request.Method = strings.ToUpper(strings.TrimSpace(t.Request.Method))
	if !httpMethods[t.Request.Method] {
		return errInvalid("request.method", "The HTTP method is not supported.")
	}
	if t.Request.Path != "" && (!strings.HasPrefix(t.Request.Path, "/") || strings.ContainsAny(t.Request.Path, "?# \r\n")) {
		return errInvalid("request.path", "The path must start with / and must not contain ?, # or whitespace.")
	}
	for _, h := range t.Request.Headers {
		if !rules.ValidHeaderName(h.Name) || !rules.ValidHeaderValue(h.Value) {
			return errInvalid("request.headers", "The header "+h.Name+" is not valid.")
		}
	}
	if _, err := decodeBody(t.Request.Body, t.Request.BodyEncoding); err != nil {
		return err
	}
	if len(t.Request.Body) > 4<<20 {
		return errInvalid("request.body", "The saved request body is larger than 4 MiB.")
	}
	if t.Signing != nil {
		if t.Signing.Secret != "" {
			return errInvalid("signing.secret", "Secrets are not stored in test cases. Leave it empty to use the endpoint's secret, or pass a secret when the test is run.")
		}
		policy := signature.Policy{Provider: t.Signing.Provider, HMAC: t.Signing.HMAC}
		if !t.Signing.UseEndpointPolicy {
			if err := policy.Validate(); err != nil {
				return errInvalid("signing", err.Error())
			}
		}
	}
	if err := testkit.ValidateAssertions(t.Assertions); err != nil {
		return errInvalid("assertions", err.Error())
	}
	return nil
}

func (s *Server) testCaseEndpointRedaction(ctx context.Context, ws string, t *api.TestCase) (api.Redaction, error) {
	var red api.Redaction
	if t.SourceEventID != nil {
		var err error
		red, err = s.store.CapturedTestRedaction(ctx, ws, *t.SourceEventID)
		if err != nil {
			return red, err
		}
	}
	if t.Target.Type == "endpoint" {
		e, err := s.store.GetEndpoint(ctx, ws, t.Target.ID)
		if err != nil {
			return red, err
		}
		red.Headers = append(red.Headers, e.Redaction.Headers...)
		red.Patterns = append(red.Patterns, e.Redaction.Patterns...)
		red.JSONFields = append(red.JSONFields, e.Redaction.JSONFields...)
	}
	return red, nil
}

func sensitiveTestHeader(red api.Redaction, name string) bool {
	if delivery.IsSensitiveHeader(name) {
		return true
	}
	canon := http.CanonicalHeaderKey(name)
	for _, n := range red.Headers {
		if http.CanonicalHeaderKey(strings.TrimSpace(n)) == canon {
			return true
		}
	}
	return false
}

func (s *Server) splitSensitiveTestHeaders(ctx context.Context, ws string, t *api.TestCase, prior []api.Header) ([]api.Header, error) {
	red, missing := s.testCaseEndpointRedaction(ctx, ws, t)
	stored := map[string][]string{}
	for _, h := range prior {
		canon := http.CanonicalHeaderKey(h.Name)
		stored[canon] = append(stored[canon], h.Value)
	}
	var sensitive []api.Header
	for i, h := range t.Request.Headers {
		if missing == nil && !sensitiveTestHeader(red, h.Name) && len(stored[http.CanonicalHeaderKey(h.Name)]) == 0 {
			if h.Value == api.SensitiveValueMask {
				return nil, errInvalid("request.headers", "The value of "+h.Name+" is masked. Send the real value.")
			}
			t.Request.Headers[i].Sensitive = false
			continue
		}
		value := h.Value
		if value == api.SensitiveValueMask {
			canon := http.CanonicalHeaderKey(h.Name)
			q := stored[canon]
			if len(q) == 0 {
				return nil, errInvalid("request.headers", "The value of "+h.Name+" is masked and no stored value exists. Send the real value.")
			}
			value, stored[canon] = q[0], q[1:]
		}
		sensitive = append(sensitive, api.Header{Name: h.Name, Value: value})
		t.Request.Headers[i] = api.Header{Name: h.Name, Value: api.SensitiveValueMask, Sensitive: true}
	}
	return sensitive, nil
}

func (s *Server) openTestCaseHeaders(ctx context.Context, ws string, tc *api.TestCase, revision *string) error {
	masked := false
	for _, h := range tc.Request.Headers {
		if h.Sensitive {
			masked = true
			break
		}
	}
	if !masked {
		return nil
	}
	real, err := s.store.TestCaseSensitiveHeadersAt(ctx, ws, tc.ID, revision)
	if err != nil {
		return err
	}
	stored := map[string][]string{}
	for _, h := range real {
		canon := http.CanonicalHeaderKey(h.Name)
		stored[canon] = append(stored[canon], h.Value)
	}
	for i, h := range tc.Request.Headers {
		if !h.Sensitive {
			continue
		}
		canon := http.CanonicalHeaderKey(h.Name)
		q := stored[canon]
		if len(q) == 0 {
			return errNotFound("The stored value of " + h.Name)
		}
		tc.Request.Headers[i] = api.Header{Name: h.Name, Value: q[0]}
		stored[canon] = q[1:]
	}
	return nil
}

func (s *Server) lastTestRun(ctx context.Context, ws string, t *api.TestCase, includeProtected bool) (protected bool, err error) {
	last, err := s.store.LastTestRuns(ctx, ws, []string{t.ID}, includeProtected, mustPrincipal(ctx).HasScope("mocks:read"))
	if err != nil {
		return false, err
	}
	if r := last[t.ID]; r != nil {
		t.LastRun = &r.TestRun
		return !r.Shared, nil
	}
	return false, nil
}

func (s *Server) checkTestSource(ctx context.Context, tc *api.TestCase, original bool) error {
	if tc.SourceEventID == nil {
		return nil
	}
	_, err := s.computationEvent(ctx, *tc.SourceEventID, original)
	return err
}

func (s *Server) authorizeCaptureHistory(ctx context.Context, tc *api.TestCase) error {
	if tc.SourceEventID == nil {
		return nil
	}
	if err := s.checkTestSource(ctx, tc, true); err != nil {
		return err
	}
	return s.audit(ctx, "event.diagnose", "event", *tc.SourceEventID, map[string]any{"test_case_id": tc.ID})
}

func (s *Server) readTestRun(ctx context.Context, id string) (*api.TestRun, error) {
	p := mustPrincipal(ctx)
	if !p.Allows(perm(api.RoleViewer, "tests:read")) {
		return nil, errForbidden("Reading a saved test result requires tests:read.")
	}
	r, err := s.store.GetTestRun(ctx, p.WorkspaceID, id)
	if err != nil {
		return nil, err
	}
	if r.SuiteFixture && !p.HasScope("mocks:read") {
		return nil, errForbidden("Fixture observations require mocks:read.")
	}
	if !r.Shared && r.TestCaseID != nil {
		tc, err := s.store.GetTestCase(ctx, p.WorkspaceID, *r.TestCaseID)
		if err != nil {
			return nil, s.mapStoreErr(err, "The test case")
		}
		if err := s.authorizeCaptureHistory(ctx, tc); err != nil {
			return nil, err
		}
	}
	r.ReceiverOperation, err = s.store.SynchronousOperation(ctx, p.WorkspaceID, id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, s.mapStoreErr(err, "receiver operation")
	}
	return &r.TestRun, nil
}

// Re-evaluate all runs contributing to the response in one database snapshot.
// originalIDs contains only runs whose original diagnostic was authorized and audited.
func (s *Server) authorizeTestResults(ctx context.Context, runIDs, originalIDs []string) error {
	if err := s.checkDispatchAuthority(ctx); err != nil {
		return err
	}
	visible, err := s.store.TestResultsVisible(ctx, mustPrincipal(ctx).WorkspaceID, runIDs, originalIDs, mustPrincipal(ctx).HasScope("mocks:read"))
	if err != nil {
		return s.mapStoreErr(err, "The test results")
	}
	if !visible {
		return errForbidden("The source policy changed. This result requires an audited history read.")
	}
	return nil
}

// Cases created before representation tracking may contain assertions inferred
// from an original response. Keep the stored expectations for audited review.
func protectedTestInput(tc *api.TestCase) bool {
	return tc.SourceEventID != nil && tc.CaptureInput != "projected"
}

func hideProtectedDiagnostics(t *api.TestCase) {
	if protectedTestInput(t) {
		t.LastRun = nil
		if t.CaptureInput == "unknown" {
			t.Assertions = []api.Assertion{}
		}
	}
}

func (s *Server) displayTestCase(ctx context.Context, ws string, t *api.TestCase) {
	hideProtectedDiagnostics(t)
	red, missing := s.testCaseEndpointRedaction(ctx, ws, t)
	t.Request.Query = redact.RawQuery(t.Request.Query)
	for i, h := range t.Request.Headers {
		if missing != nil || sensitiveTestHeader(red, h.Name) {
			t.Request.Headers[i] = api.Header{Name: h.Name, Value: api.SensitiveValueMask, Sensitive: true}
		}
	}
	if missing != nil {
		if t.Request.Body != "" {
			t.Request.Body = redact.Mask
			t.Request.BodyEncoding = ""
			t.BodyRedacted = true
		}
		return
	}
	if len(red.JSONFields) == 0 && len(red.Patterns) == 0 {
		return
	}
	body := []byte(t.Request.Body)
	if t.Request.BodyEncoding == "base64" {
		decoded, err := base64.StdEncoding.DecodeString(t.Request.Body)
		if err != nil {
			return
		}
		body = decoded
	}
	out, _, changed := redact.Body(body, red)
	if !changed {
		return
	}
	t.BodyRedacted = true
	if t.Request.BodyEncoding == "base64" {
		t.Request.Body = base64.StdEncoding.EncodeToString(out)
	} else {
		t.Request.Body = string(out)
	}
}

func headerList(m map[string]string) []api.Header {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]api.Header, 0, len(m))
	for _, k := range names {
		out = append(out, api.Header{Name: k, Value: m[k]})
	}
	return out
}

type executedTestCase struct {
	run      *api.TestRun
	recovery *api.TestRunRecovery
}

func (s *Server) runTestCase(ctx context.Context, p *auth.Principal, tc *api.TestCase, secret, key string, triggerWorkflow bool) (*executedTestCase, error) {
	return s.runTestCaseWithFixture(ctx, p, tc, secret, key, triggerWorkflow, testRunFixture{})
}

type testRunFixture struct {
	Token          string
	PositiveProof  bool
	HeaderRevision string
	MatrixID       string
}

func (s *Server) runTestCaseWithFixture(ctx context.Context, p *auth.Principal, tc *api.TestCase, secret, key string, triggerWorkflow bool, fixture testRunFixture) (*executedTestCase, error) {
	ws := p.WorkspaceID
	run := &api.TestRun{TestCaseID: &tc.ID, TestName: tc.Name, Runner: "server", ActorLabel: p.Label(), Results: []api.AssertionResult{}}
	start := time.Now()
	recoverRun := func(op *api.ReceiverOperation) (*executedTestCase, error) {
		// The start lookup already matched the workspace, actor and request.
		// Skip history entirely for writers without read access.
		if p.Allows(perm(api.RoleViewer, "tests:read")) {
			saved, err := s.readTestRun(ctx, op.ID)
			if err == nil {
				return &executedTestCase{run: saved}, nil
			}
			if !errors.Is(err, store.ErrNotFound) {
				return nil, s.mapStoreErr(err, "The test run")
			}
		}
		return &executedTestCase{recovery: &api.TestRunRecovery{TestCaseID: tc.ID, ReceiverOperation: *op}}, nil
	}
	identity := synchronousStart(p, key, "tests:write", tc.ID, false)
	var headerRevision *string
	if fixture.PositiveProof {
		headerRevision = &fixture.HeaderRevision
		identity.Prepare = func(ctx context.Context, operation string) (context.Context, error) {
			if err := s.checkDispatchAuthority(ctx); err != nil {
				return ctx, err
			}
			return ctx, s.store.BindMatrixReceiver(ctx, ws, fixture.MatrixID, operation)
		}
	}
	if key != "" || tc.Target.Type == "destination" {
		prior, err := s.store.LookupSynchronousStart(ctx, identity.StartIdentity)
		if err != nil {
			return nil, s.mapStoreErr(err, "receiver operation")
		}
		if prior != nil {
			return recoverRun(prior)
		}
	}
	if protectedTestInput(tc) {
		if err := s.authorizeCaptureHistory(ctx, tc); err != nil {
			return nil, err
		}
	}
	storedHeaders := tc.CaptureInput != "projected" && slices.ContainsFunc(tc.Request.Headers, func(h api.Header) bool { return h.Sensitive })
	var policy json.RawMessage
	save := func() (*executedTestCase, error) {
		if !run.ResponseProtected {
			run.DurationMs = int(time.Since(start).Milliseconds())
		}
		saved, err := s.store.InsertTestRunWithFixture(ctx, ws, run, policy, fixture.Token != "")
		if err != nil {
			return nil, s.mapStoreErr(err, "The test run")
		}
		var originals []string
		if protectedTestInput(tc) {
			originals = []string{saved.ID}
		}
		if err := s.authorizeTestResults(ctx, []string{saved.ID}, originals); err != nil {
			return nil, err
		}
		saved.ReceiverOperation = run.ReceiverOperation
		return &executedTestCase{run: saved}, nil
	}
	if tc.CaptureInput == "projected" {
		var err error
		policy, err = s.store.CaptureRunPolicy(ctx, ws, tc)
		if err != nil {
			return nil, s.mapStoreErr(err, "The source policy")
		}
		body, err := decodeBody(tc.Request.Body, tc.Request.BodyEncoding)
		if err != nil {
			return nil, err
		}
		tc.Request.Query = redact.RawQuery(tc.Request.Query)
		var masks []api.Redaction
		if err := json.Unmarshal(policy, &masks); err != nil || len(masks) != 2 {
			return nil, newError(503, "policy_unavailable", "The source policy could not be loaded.")
		}
		for _, cfg := range masks {
			tc.Request.Headers, _ = redact.Headers(tc.Request.Headers, cfg.Headers)
			body, _, _ = redact.Body(body, cfg)
		}
		if tc.Request.BodyEncoding == "base64" {
			tc.Request.Body = base64.StdEncoding.EncodeToString(body)
		} else {
			tc.Request.Body = string(body)
		}
	} else if err := s.openTestCaseHeaders(ctx, ws, tc, headerRevision); err != nil {
		run.Status, run.Error = "error", "the stored credential headers could not be read"
		return save()
	}
	var obs testkit.Observation
	eventID := ""
	fail := func(msg string) { run.Status, run.Error = "error", msg }

	signing := tc.Signing
	if signing != nil && secret != "" {
		cp := *signing
		cp.Secret = secret
		signing = &cp
	}
	send := api.SendInput{TriggerWorkflow: triggerWorkflow, Method: tc.Request.Method, Path: tc.Request.Path, Query: tc.Request.Query, Headers: tc.Request.Headers,
		Body: tc.Request.Body, BodyEncoding: tc.Request.BodyEncoding, Signing: signing}

	var authorizeDispatch func(context.Context) error
	if _, bound := approvalBudget(ctx); bound || ctx.Value(recheckKey) != nil || policy != nil {
		authorizeDispatch = func(dispatchCtx context.Context) error {
			if err := s.checkDispatchAuthority(dispatchCtx); err != nil {
				return err
			}
			if policy != nil {
				live, err := s.store.CaptureRunPolicy(dispatchCtx, ws, tc)
				if err != nil {
					return s.mapStoreErr(err, "The capture policy")
				}
				if !bytes.Equal(policy, live) {
					return errConflict("precondition_failed", "The capture policy changed before dispatch.")
				}
			}
			return nil
		}
	}

	switch tc.Target.Type {
	case "endpoint":
		e, err := s.store.GetEndpoint(ctx, ws, tc.Target.ID)
		if err != nil {
			fail("the target endpoint no longer exists")
			break
		}
		run.TargetLabel = "endpoint " + e.Name
		req, err := s.buildSend(ctx, ws, e, send, "test")
		if err != nil {
			fail(err.Error())
			break
		}
		if triggerWorkflow {
			req.AfterCommit = func(f func()) { afterEdit(ctx, func(context.Context) { f() }) }
		}
		res, err := s.ingest.CaptureAuthorized(approvedDispatchContext(ctx), e.Token, req, authorizeDispatch)
		if err != nil {
			return nil, err
		}
		if triggerWorkflow && res.ErrorCode != "" {
			return nil, captureRefusal(res.Status, res.ErrorCode, res.RetryAfter)
		}
		obs = testkit.Observation{Status: res.Status, Headers: headerList(res.Headers), Body: []byte(res.Body),
			HasEvent: res.EventID != "", Verification: res.Verification, SchemaStatus: res.SchemaStatus, Deliveries: res.RouteCount}
		obs.DurationMs = int(time.Since(start).Milliseconds()) + res.DelayMs
		eventID = res.EventID
		if fixture.PositiveProof && storedHeaders {
			run.ResponseProtected = true
			fail("This request used protected credentials. Receiver output and assertions are withheld.")
		}
	case "mock":
		m, err := s.store.GetMock(ctx, ws, tc.Target.ID)
		if err != nil {
			fail("the target mock no longer exists")
			break
		}
		run.TargetLabel = "mock " + m.Name
		send.Signing = nil
		if fixture.Token != "" {
			send.Query = redact.RawQuery(strings.TrimPrefix(send.Query, "?"))
		}
		req, err := s.buildSend(ctx, ws, nil, send, "test")
		if err != nil {
			fail(err.Error())
			break
		}
		token := m.Token
		if fixture.Token != "" {
			token = fixture.Token
		}
		resp, err := s.mocks.ServeAuthorized(ctx, token, req, authorizeDispatch)
		if err != nil {
			return nil, err
		}
		if fixture.Token != "" {
			credentials := s.cfg.DataCredentials()
			protected := credentials.ContainsOutputCredential(string(resp.Body))
			for name, value := range resp.Headers {
				protected = protected || sensitiveTestHeader(api.Redaction{}, name) || credentials.ContainsOutputCredential(value)
			}
			if protected {
				run.ResponseProtected = true
				fail("The fixture output is protected.")
				break
			}
		}
		if resp.Fault != "" {
			fail("the mock simulated a transport fault (" + resp.Fault + ")")
			break
		}
		obs = testkit.Observation{Status: resp.Status, Headers: headerList(resp.Headers), Body: resp.Body}
		obs.DurationMs = int(time.Since(start).Milliseconds()) + int(resp.Delay.Milliseconds())
		eventID = resp.EventID
	case "destination":
		d, destAuth, err := s.store.DestinationForDispatch(ctx, ws, tc.Target.ID, s.requireVerified() || fixture.PositiveProof)
		if err != nil {
			fail("the target destination no longer exists")
			break
		}
		run.TargetLabel = "destination " + d.Name
		if !d.Verified || d.ArchivedAt != nil {
			fail("the destination is archived or not verified")
			break
		}
		send.Signing = nil
		req, err := s.buildSend(ctx, ws, nil, send, "test")
		if err != nil {
			fail(err.Error())
			break
		}
		target, _ := url.Parse(d.URL)
		if req.Path != "/" {
			target.Path = strings.TrimRight(target.Path, "/") + req.Path
		}
		if req.RawQuery != "" {
			target.RawQuery = req.RawQuery
		}
		outReq := &rules.OutRequest{Method: req.Method, URL: target.String(), Body: req.Body}
		for _, h := range req.Headers {
			outReq.Headers = append(outReq.Headers, [2]string{h.Name, h.Value})
		}
		sendHeaders, _, err := delivery.Finalize(outReq, delivery.DeliveryIdentity{}, destAuth, time.Now())
		if err != nil {
			fail(err.Error())
			break
		}
		// All URL, credential and request bytes are now pinned in memory.
		if authorizeDispatch != nil {
			if err := authorizeDispatch(ctx); err != nil {
				return nil, err
			}
		}
		if err := s.audit(ctx, "destination.test", "destination", d.ID, map[string]any{"test_case_id": tc.ID, "dispatch_version": d.DispatchVersion}); err != nil {
			return nil, err
		}
		run.ResponseProtected = storedHeaders || s.protectedDestinationTest(outReq.URL, sendHeaders, destAuth)
		result, dispatchErr := delivery.SendDestination(approvedDispatchContext(ctx), s.store, s.outbound, identity, d.ID, d.DispatchVersion, run.ResponseProtected,
			outbound.Request{Method: outReq.Method, URL: outReq.URL, Headers: sendHeaders, Body: outReq.Body, MaxResponseBytes: s.cfg.ResponseCaptureSize})
		if dispatchErr != nil {
			return nil, s.mapStoreErr(dispatchErr, "destination binding")
		}
		run.ID, run.ReceiverOperation = result.Operation.ID, result.Operation
		resp, err := result.Response, result.SendError
		if resp == nil && err == nil {
			return recoverRun(result.Operation)
		}
		if run.ResponseProtected {
			fail("This request used protected credentials. Receiver output and assertions are withheld.")
			break
		}
		if err != nil {
			fail("the request failed: " + err.Error())
			break
		}
		obs = testkit.Observation{Status: resp.Status, Body: resp.Body, DurationMs: int(resp.Duration.Milliseconds())}
		for _, h := range resp.Headers {
			obs.Headers = append(obs.Headers, api.Header{Name: h[0], Value: h[1]})
		}

	case "url":
		fail("tests with a url target run on your machine with the CLI: `wrongendpoint test run`")
	default:
		fail("unknown target type")
	}

	if run.Status != "error" {
		run.Results = testkit.Evaluate(tc.Assertions, obs)
		run.Status = "passed"
		if !testkit.Passed(run.Results) {
			run.Status = "failed"
		}
		body := obs.Body
		if len(body) > 64<<10 {
			body = body[:64<<10]
		}
		if obs.Headers == nil {
			obs.Headers = []api.Header{}
		}
		view := displayBody(body, false)
		view.Size, view.Truncated = len(obs.Body), len(obs.Body) > len(body)
		run.Response = &api.TestResponse{Status: obs.Status, Headers: maskHeaders(obs.Headers, api.Redaction{}), Body: view, DurationMs: obs.DurationMs, EventID: eventID}
	}
	return save()
}

// Bind the saved test result and its captured event in the transaction that
// admits the workflow. The recovery entry contains the test run ID only.
func (s *Server) runWorkflowTestCase(ctx context.Context, p *auth.Principal, tc *api.TestCase, secret, key string) (*api.TestRun, error) {
	request, err := json.Marshal([2]string{tc.ID, secret})
	if err != nil {
		return nil, err
	}
	start := store.StartIdentity{WorkspaceID: p.WorkspaceID, Actor: p.ActorID(),
		Key: "workflow-test:" + digest([]byte(key)), RequestHash: ids.Hash(string(request))}
	var run *api.TestRun
	err = s.atomic(ctx, func(ctx context.Context) error {
		generation, prior, err := s.store.BeginIdempotent(ctx, start)
		if err != nil {
			return err
		}
		if prior != nil {
			if !bytes.Equal(prior.RequestHash, start.RequestHash) {
				return errConflict("idempotency_key_reused", "This Idempotency-Key was already used with a different request.")
			}
			if !p.HasScope("tests:read") || !ids.Valid(string(prior.Response)) {
				return errConflict("idempotency_response_unavailable", "The key still identifies the previous test run. Its saved result is unavailable.")
			}
			if err := s.checkDispatchAuthority(ctx); err != nil {
				return err
			}
			run, err = s.readTestRun(ctx, string(prior.Response))
			if errors.Is(err, store.ErrNotFound) {
				return errConflict("idempotency_response_unavailable", "The key still identifies the previous test run. Its saved result is unavailable.")
			}
			return err
		}
		if !testRunLimiter.Allow(p.WorkspaceID) {
			return newError(http.StatusTooManyRequests, "", "Too many test runs. Wait a moment.")
		}
		execution, err := s.runTestCase(ctx, p, tc, secret, "", true)
		if err != nil {
			return err
		}
		run = execution.run
		if run.Response != nil && run.Response.EventID != "" {
			return s.store.FinishCaptureStart(ctx, start, generation, run.Response.EventID, []byte(run.ID))
		}
		return s.store.FinishIdempotent(ctx, start, generation, http.StatusOK, []byte(run.ID), "")
	})
	return run, err
}

var signatureHeaders = map[string]bool{
	"X-Hub-Signature": true, "X-Hub-Signature-256": true, "Stripe-Signature": true, "X-Shopify-Hmac-Sha256": true,
	"Webhook-Id": true, "Webhook-Timestamp": true, "Webhook-Signature": true,
}

func (s *Server) registerTests() {
	const tag = "Testing"
	read, write := perm(api.RoleViewer, "tests:read"), perm(api.RoleMember, "tests:write")
	s.registerTestMatrices(read, write)

	reg(s, http.MethodGet, "/templates", "list-templates", tag, "List sample webhook payloads", read,
		func(ctx context.Context, _ *struct{}) (*Out[[]api.Template], error) {
			return out(testkit.Templates), nil
		}, describe("Synthetic sample events for GitHub, Stripe, Shopify, Standard Webhooks and generic integrations. Signature headers are added when an event is sent with a signing block."))

	type signIn struct {
		Body api.SignatureInput
	}
	reg(s, http.MethodPost, "/signatures", "generate-signature", tag, "Generate signature headers for a payload", write,
		func(ctx context.Context, in *signIn) (*Out[api.SignatureOutput], error) {
			if in.Body.Signing.Secret == "" {
				return nil, errInvalid("signing.secret", "Provide the secret to sign with. Stored endpoint secrets are only used for requests sent to their own endpoint.")
			}
			body, err := decodeBody(in.Body.Body, in.Body.BodyEncoding)
			if err != nil {
				return nil, err
			}
			var endpoint *api.Endpoint
			if in.Body.EndpointID != "" {
				if !mustPrincipal(ctx).HasScope("endpoints:read") {
					return nil, errForbidden("Inspecting the endpoint requires endpoints:read.")
				}
				if endpoint, err = s.store.GetEndpoint(ctx, mustPrincipal(ctx).WorkspaceID, in.Body.EndpointID); err != nil {
					return nil, s.mapStoreErr(err, "The endpoint")
				}
			}
			headers, err := s.resolveSigning(ctx, mustPrincipal(ctx).WorkspaceID, endpoint, &in.Body.Signing, body, func(name string) string {
				if name == "Content-Type" {
					return in.Body.ContentType
				}
				return ""
			}, in.Body.URL)
			if err != nil {
				return nil, err
			}
			return out(api.SignatureOutput{Headers: headerList(headers)}), nil
		}, maxBody(48<<20), describe("Computes the headers a provider would attach for a secret that you supply, for example to sign a request to a service on your machine. The server never signs caller-directed payloads with a stored secret through this operation."))

	type inferIn struct {
		Body struct {
			EventID  string   `json:"event_id,omitempty" format:"uuid"`
			EventIDs []string `json:"event_ids,omitempty" minItems:"1" maxItems:"8"`
		}
	}
	infer := func(ctx context.Context, in *inferIn, original bool, authorize func(string) error) (*Out[map[string]any], error) {
		eventIDs := in.Body.EventIDs
		if in.Body.EventID != "" {
			if len(eventIDs) > 0 {
				return nil, errInvalid("event_ids", "Supply an event ID or a set of sample IDs.")
			}
			eventIDs = []string{in.Body.EventID}
		}
		if len(eventIDs) == 0 || len(eventIDs) > 8 {
			return nil, errInvalid("event_ids", "Choose between one and eight samples.")
		}
		samples := make([][]byte, 0, len(eventIDs))
		for _, id := range eventIDs {
			if !ids.Valid(id) {
				return nil, errInvalid("event_ids", "Each sample must have a valid event ID.")
			}
			ev, err := s.computationEvent(ctx, id, original)
			if err != nil {
				return nil, err
			}
			if authorize != nil {
				if err = authorize(ev.ID); err != nil {
					return nil, err
				}
			}
			samples = append(samples, ev.Body)
		}
		mask := ""
		if !original {
			mask = redact.Mask
		}
		inferred, err := schema.InferSamples(samples, mask)
		if err != nil {
			return nil, errInvalid("event_ids", err.Error())
		}
		return out(inferred), nil
	}
	reg(s, http.MethodPost, "/schema/infer", "infer-event-schema", tag, "Infer a JSON Schema from visible event samples", read,
		func(ctx context.Context, in *inferIn) (*Out[map[string]any], error) {
			return infer(ctx, in, false, nil)
		})
	regAtomic(s, http.MethodPost, "/schema/infer-original", "infer-original-event-schema", tag, "Audit schema inference from original event samples", perm(api.RoleAdmin, "diagnostics:original"),
		func(ctx context.Context, in *inferIn) (*Out[map[string]any], error) {
			if !mustPrincipal(ctx).HasScope("tests:read") {
				return nil, errForbidden("Inference requires tests:read.")
			}
			return infer(ctx, in, true, func(id string) error {
				return s.audit(ctx, "event.diagnose", "event", id, map[string]any{"via": "schema_inference"})
			})
		})

	type schemaIn struct {
		Body api.SchemaValidateInput
	}
	reg(s, http.MethodPost, "/schema/validate", "validate-schema", tag, "Validate a document or event against a JSON Schema", read,
		func(ctx context.Context, in *schemaIn) (*Out[api.SchemaValidateResult], error) {
			sc, err := schema.Compile(in.Body.Schema)
			if err != nil {
				return nil, errInvalid("schema", err.Error())
			}
			var violations []string
			if in.Body.EventID != "" {
				ev, err := s.computationEvent(ctx, in.Body.EventID, in.Body.Original)
				if err != nil {
					return nil, s.mapStoreErr(err, "The event")
				}
				if in.Body.Original {
					if err := s.audit(ctx, "event.diagnose", "event", ev.ID, map[string]any{"via": "schema"}); err != nil {
						return nil, err
					}
				}
				violations = sc.ValidateBytes(ev.Body)
			} else {
				violations = sc.Validate(in.Body.Document)
			}
			if violations == nil {
				violations = []string{}
			}
			return out(api.SchemaValidateResult{Valid: len(violations) == 0, Errors: violations}), nil
		}, maxBody(4<<20), describe("Draft 2020-12 by default. Schemas must be self-contained: references to files or URLs are refused."))

	type listIn struct {
		PageIn
		FieldSet
		ProjectID string `query:"project_id" format:"uuid"`
	}
	regFieldList(s, http.MethodGet, "/test-cases", "list-test-cases", tag, "List saved test cases", read,
		func(ctx context.Context, in *listIn) (*Out[api.Page[api.TestCase]], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			pg, err := s.store.ListTestCases(ctx, ws, in.ProjectID, in.params())
			if err != nil {
				return nil, s.mapStoreErr(err, "test cases")
			}
			caseIDs := make([]string, len(pg.Items))
			for i, t := range pg.Items {
				caseIDs[i] = t.ID
			}
			last, err := s.store.LastTestRuns(ctx, ws, caseIDs, false, mustPrincipal(ctx).HasScope("mocks:read"))
			if err != nil {
				return nil, s.mapStoreErr(err, "test runs")
			}
			for i := range pg.Items {
				if r := last[pg.Items[i].ID]; r != nil {
					pg.Items[i].LastRun = &r.TestRun
				}
				s.displayTestCase(ctx, ws, &pg.Items[i])
			}
			return out(pg), nil
		})

	type createIn struct {
		Body api.TestCaseInput
	}
	regAtomic(s, http.MethodPost, "/test-cases", "create-test-case", tag, "Save a test case", write,
		func(ctx context.Context, in *createIn) (*Out[api.TestCase], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			n, err := s.store.CountTestCases(ctx, ws)
			if err != nil {
				return nil, s.mapStoreErr(err, "test cases")
			}
			if n >= 1000 {
				return nil, errLimit("The workspace has the maximum number of test cases (1000).")
			}
			b := in.Body
			if err := s.checkProject(ctx, ws, b.ProjectID); err != nil {
				return nil, err
			}
			t := &api.TestCase{ProjectID: b.ProjectID, Name: strings.TrimSpace(b.Name), Description: b.Description, Target: b.Target,
				Request: b.Request, Signing: b.Signing, Assertions: b.Assertions}
			if err := s.validateTestCase(ctx, ws, t); err != nil {
				return nil, err
			}
			sensitive, err := s.splitSensitiveTestHeaders(ctx, ws, t, nil)
			if err != nil {
				return nil, err
			}
			created, err := s.store.CreateTestCase(ctx, ws, t, sensitive)
			if err != nil {
				return nil, s.mapStoreErr(err, "test case")
			}
			s.displayTestCase(ctx, ws, created)
			return out(*created), nil
		}, status(http.StatusCreated), maxBody(8<<20), idempotent(), describe("Credential headers and the headers that the target endpoint redacts are stored encrypted and are returned masked, with sensitive true."))

	type getIn struct {
		IDIn
		Reveal bool `query:"reveal" doc:"Return the original request, assertions and latest run. Requires the member role and events:reveal. Captured sources require events:read. Original or unclassified inputs and protected history also require diagnostics:original. Audited."`
	}
	regRead(s, http.MethodGet, "/test-cases/{id}", "get-test-case", tag, "Get a test case", read,
		func(ctx context.Context, in *getIn) (*Out[api.TestCase], error) {
			p := mustPrincipal(ctx)
			ws := p.WorkspaceID
			t, err := s.store.GetTestCase(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The test case")
			}
			protectedRun, err := s.lastTestRun(ctx, ws, t, in.Reveal && p.HasScope("diagnostics:original"))
			if err != nil {
				return nil, s.mapStoreErr(err, "The last test run")
			}
			if in.Reveal {
				if t.SourceEventID != nil && !p.HasScope("events:read") {
					return nil, errForbidden("Revealing a request copied from an event requires events:read.")
				}
				if !canReveal(p) {
					return nil, newError(http.StatusForbidden, "reveal_not_permitted", "Revealing stored credential headers requires the member role and the events:reveal scope.")
				}
				if err := s.checkTestSource(ctx, t, protectedRun || protectedTestInput(t)); err != nil {
					return nil, err
				}
				if err := s.openTestCaseHeaders(ctx, ws, t, nil); err != nil {
					return nil, s.mapStoreErr(err, "The stored credential headers")
				}
				if err := s.audit(ctx, "test_case.reveal", "test_case", t.ID, nil); err != nil {
					return nil, err
				}
				return out(*t), nil
			}
			s.displayTestCase(ctx, ws, t)
			return out(*t), nil
		})

	type patchIn struct {
		EditID
		Body api.TestCasePatch
	}
	regPatch(s, http.MethodPatch, "/test-cases/{id}", "update-test-case", tag, "Update a test case", write,
		func(ctx context.Context, in *patchIn) (*Out[api.TestCase], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			t, err := s.store.GetTestCase(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The test case")
			}
			b := in.Body
			var displayedHeaders []api.Header
			if b.Request != nil {
				shown := *t
				shown.Request.Headers = append([]api.Header(nil), t.Request.Headers...)
				s.displayTestCase(ctx, ws, &shown)
				if shown.BodyRedacted && b.Request.Body == shown.Request.Body && b.Request.BodyEncoding == shown.Request.BodyEncoding {
					b.Request.Body = t.Request.Body
					b.Request.BodyEncoding = t.Request.BodyEncoding
				}
				if b.Request.Query == shown.Request.Query {
					b.Request.Query = t.Request.Query
				}
				for i, h := range shown.Request.Headers {
					if h.Sensitive && !t.Request.Headers[i].Sensitive {
						displayedHeaders = append(displayedHeaders, t.Request.Headers[i])
					}
				}
			}
			if b.Name != nil {
				t.Name = strings.TrimSpace(*b.Name)
			}
			if b.Description != nil {
				t.Description = *b.Description
			}
			if b.Target != nil {
				t.Target = *b.Target
			}
			if b.Request != nil {
				t.Request = *b.Request
			}
			if b.Signing != nil {
				t.Signing = b.Signing
				if b.Signing.Provider == "none" && !b.Signing.UseEndpointPolicy {
					t.Signing = nil
				}
			}
			if b.Assertions != nil {
				t.Assertions = *b.Assertions
			}
			if err := s.validateTestCase(ctx, ws, t); err != nil {
				return nil, err
			}
			prior, err := s.store.TestCaseSensitiveHeaders(ctx, ws, t.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The test case")
			}
			sensitive, err := s.splitSensitiveTestHeaders(ctx, ws, t, append(prior, displayedHeaders...))
			if err != nil {
				return nil, err
			}
			updated, err := s.store.UpdateTestCase(ctx, ws, t, sensitive, b)
			if err != nil {
				return nil, s.mapStoreErr(err, "The test case")
			}
			if _, err := s.lastTestRun(ctx, ws, updated, false); err != nil {
				return nil, s.mapStoreErr(err, "The last test run")
			}
			s.displayTestCase(ctx, ws, updated)
			return out(*updated), nil
		}, maxBody(8<<20), describe("A masked header value (sensitive true) keeps the stored value. A new value replaces it."))

	regDelete(s, http.MethodDelete, "/test-cases/{id}", "delete-test-case", tag, "Delete a test case and its run history", write,
		func(ctx context.Context, in *EditID) (*struct{}, error) {
			return nil, s.mapStoreErr(s.store.DeleteTestCase(ctx, mustPrincipal(ctx).WorkspaceID, in.ID), "The test case")
		}, status(http.StatusNoContent))

	type fromEventIn struct {
		IDIn
		Body api.TestFromEventInput
	}
	regAtomic(s, http.MethodPost, "/events/{id}/test-case", "create-test-case-from-event", tag, "Create a reproducible test case from a captured event", write,
		func(ctx context.Context, in *fromEventIn) (*Out[api.TestCase], error) {
			p := mustPrincipal(ctx)
			ws := p.WorkspaceID
			if in.Body.IncludeSensitiveHeaders && !canReveal(p) {
				return nil, newError(http.StatusForbidden, "reveal_not_permitted", "Copying credential headers requires the member role and the events:reveal scope.")
			}
			if !p.HasScope("events:read") {
				return nil, errForbidden("Reading the source event requires events:read.")
			}
			ev, err := s.store.GetEvent(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The event")
			}
			if !in.Body.IncludeSensitiveHeaders {
				if err := s.projectEvent(ctx, ev); err != nil {
					return nil, err
				}
			}
			t := &api.TestCase{Name: strings.TrimSpace(in.Body.Name), SourceEventID: &ev.ID, CaptureInput: "projected",
				Description: "Created from event " + ev.ID + " received at " + ev.ReceivedAt.UTC().Format(time.RFC3339) + "."}
			if in.Body.IncludeSensitiveHeaders {
				t.CaptureInput = "original"
			}
			if t.Name == "" {
				t.Name = ev.Method + " " + ev.Path + " (" + ev.ReceivedAt.UTC().Format("2006-01-02 15:04") + ")"
			}
			var endpoint *api.Endpoint
			switch {
			case in.Body.Target != nil:
				t.Target = *in.Body.Target
			case ev.EndpointID != nil:
				t.Target = api.TestTarget{Type: "endpoint", ID: *ev.EndpointID}
			case ev.MockID != nil:
				t.Target = api.TestTarget{Type: "mock", ID: *ev.MockID}
			}
			if ev.EndpointID != nil {
				endpoint, err = s.store.GetEndpoint(ctx, ws, *ev.EndpointID)
				if err != nil {
					return nil, s.mapStoreErr(err, "The source endpoint")
				}
			}
			drop := map[string]bool{}
			for k := range signatureHeaders {
				drop[k] = true
			}
			signed := endpoint != nil && endpoint.Verification.Provider != "" && endpoint.Verification.Provider != signature.None
			if signed && endpoint.Verification.HMAC != nil {
				drop[http.CanonicalHeaderKey(endpoint.Verification.HMAC.Header)] = true
				if th := endpoint.Verification.HMAC.TimestampHeader; th != "" {
					drop[http.CanonicalHeaderKey(th)] = true
				}
			}
			query := ev.Query
			redacted := map[string]bool{}
			if endpoint != nil {
				for _, name := range endpoint.Redaction.Headers {
					redacted[http.CanonicalHeaderKey(strings.TrimSpace(name))] = true
				}
			}
			if !in.Body.IncludeSensitiveHeaders {
				query = redact.RawQuery(query)
			}
			t.Request = api.TestRequest{Method: ev.Method, Path: ev.Path, Query: query}
			var sensitive []api.Header
			for _, h := range ev.Headers {
				canon := http.CanonicalHeaderKey(h.Name)
				if outbound.IsHopHeader(canon) || drop[canon] || strings.HasPrefix(canon, "X-Forwarded-") || canon == "X-Real-Ip" || canon == "Forwarded" ||
					canon == "Accept-Encoding" || strings.HasPrefix(canon, "X-Wrongendpoint-") {
					continue
				}
				if delivery.IsSensitiveHeader(h.Name) || redacted[canon] {
					if !in.Body.IncludeSensitiveHeaders {
						continue
					}
					sensitive = append(sensitive, api.Header{Name: canon, Value: h.Value})
					t.Request.Headers = append(t.Request.Headers, api.Header{Name: canon, Value: api.SensitiveValueMask, Sensitive: true})
					continue
				}
				t.Request.Headers = append(t.Request.Headers, api.Header{Name: canon, Value: h.Value})
			}
			if utf8.Valid(ev.Body) {
				t.Request.Body = string(ev.Body)
			} else {
				t.Request.Body, t.Request.BodyEncoding = base64.StdEncoding.EncodeToString(ev.Body), "base64"
			}
			if t.Target.Type == "endpoint" {
				// Shared expectations describe the target policy, independently of
				// the source event's hidden values and runtime diagnostic outcome.
				targetEndpoint := endpoint
				if targetEndpoint == nil || targetEndpoint.ID != t.Target.ID {
					targetEndpoint, err = s.store.GetEndpoint(ctx, ws, t.Target.ID)
					if err != nil {
						return nil, s.mapStoreErr(err, "The target endpoint")
					}
				}
				t.Assertions = append(t.Assertions, api.Assertion{Type: "status", Op: "equals", Value: strconv.Itoa(targetEndpoint.ResponseStatus)})
				if signed && ev.EndpointID != nil && t.Target.ID == *ev.EndpointID {
					t.Signing = &api.SigningSpec{Provider: endpoint.Verification.Provider, UseEndpointPolicy: true}
					t.Assertions = append(t.Assertions, api.Assertion{Type: "verification", Op: "equals", Value: "valid"})
				}
				if targetEndpoint.RequestSchema != nil {
					t.Assertions = append(t.Assertions, api.Assertion{Type: "schema_valid"})
				}
			} else {
				t.Assertions = append(t.Assertions, api.Assertion{Type: "status", Op: "equals", Value: "2xx"})
			}
			if err := s.validateTestCase(ctx, ws, t); err != nil {
				return nil, err
			}
			sensitive, err = s.splitSensitiveTestHeaders(ctx, ws, t, sensitive)
			if err != nil {
				return nil, err
			}
			created, err := s.store.CreateTestCase(ctx, ws, t, sensitive)
			if err != nil {
				return nil, s.mapStoreErr(err, "test case")
			}
			if in.Body.IncludeSensitiveHeaders {
				if err := s.audit(ctx, "event.reveal", "event", ev.ID, map[string]any{"via": "test_case", "test_case_id": created.ID}); err != nil {
					return nil, err
				}
			}
			s.displayTestCase(ctx, ws, created)
			return out(*created), nil
		}, status(http.StatusCreated), describe("Saves a test request from the visible event. With include_sensitive_headers, the request uses the original capture. Provider signature headers are dropped and regenerated at run time with the endpoint's policy, so the test does not expire. Credential headers, the headers that the endpoint redacts and the values of credential-like query parameters are left out unless include_sensitive_headers is set. With it, those headers are stored encrypted and are returned masked. Generated assertions describe the target endpoint policy. Running a case saved with original input requires audited source and original diagnostic access."))

	type runIn struct {
		IDIn
		Key  string `header:"Idempotency-Key" maxLength:"200" doc:"Recovery key for a destination test. Required with trigger_workflow."`
		Body struct {
			Secret          string `json:"secret,omitempty" maxLength:"1024" doc:"Signing secret for this run only. It is not stored."`
			TriggerWorkflow bool   `json:"trigger_workflow,omitempty" doc:"Allow configured internal workflow triggers. Requires workflows:trigger-internal."`
		}
	}
	reg(s, http.MethodPost, "/test-cases/{id}/run", "run-test-case", tag, "Run a test case", write,
		func(ctx context.Context, in *runIn) (*Out[any], error) {
			p := mustPrincipal(ctx)
			if in.Body.TriggerWorkflow {
				if err := workflowGrant(p, "workflows:trigger-internal"); err != nil {
					return nil, err
				}
			}
			if in.Body.TriggerWorkflow && strings.TrimSpace(in.Key) == "" {
				return nil, errBadRequest("An Idempotency-Key is required when a saved test triggers a workflow.")
			}
			if !in.Body.TriggerWorkflow && !testRunLimiter.Allow(p.WorkspaceID) {
				return nil, newError(http.StatusTooManyRequests, "", "Too many test runs. Wait a moment.")
			}
			t, err := s.store.GetTestCase(ctx, p.WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The test case")
			}
			if in.Body.TriggerWorkflow && t.Target.Type != "endpoint" {
				return nil, errInvalid("trigger_workflow", "Internal workflow triggers require an endpoint test target.")
			}
			if in.Body.TriggerWorkflow {
				run, err := s.runWorkflowTestCase(ctx, p, t, in.Body.Secret, in.Key)
				if err != nil {
					return nil, err
				}
				return out[any](run), nil
			}
			execution, err := s.runTestCase(ctx, p, t, in.Body.Secret, in.Key, false)
			if err != nil {
				return nil, err
			}
			if execution.recovery != nil {
				return out[any](execution.recovery), nil
			}
			return out[any](execution.run), nil
		}, describe("Endpoint and mock targets are exercised in-process through the real ingest or mock pipeline. Destination targets are requested through the outbound network policy and require a verified destination. Responses to credential-bearing destination requests are protected and their assertions are skipped. Reusing a destination test's Idempotency-Key recovers the owner's saved result with tests:read and applicable history grants. The owner receives only the receiver operation if the result is missing or they lack tests:read. Tests with a url target run only from the CLI. An endpoint test that enables trigger_workflow requires Idempotency-Key. Recovery of its saved result requires tests:read and current history access."),
		func(op *huma.Operation) {
			schemas := s.OpenAPI().Components.Schemas
			op.Responses = map[string]*huma.Response{
				"200": {
					Description: "A test result or the matched receiver operation when its result is missing or the owner lacks tests:read.",
					Content: map[string]*huma.MediaType{"application/json": {Schema: &huma.Schema{OneOf: []*huma.Schema{
						schemas.Schema(reflect.TypeFor[api.TestRun](), true, ""),
						schemas.Schema(reflect.TypeFor[api.TestRunRecovery](), true, ""),
					}}}},
				},
			}
		})

	type suiteIn struct {
		Body api.TestSuiteInput
	}
	reg(s, http.MethodPost, "/test-runs", "run-test-suite", tag, "Run several test cases", write,
		func(ctx context.Context, in *suiteIn) (*Out[api.TestSuiteResult], error) {
			p := mustPrincipal(ctx)
			var cases []api.TestCase
			load := func(ctx context.Context) error {
				if len(in.Body.TestCaseIDs) > 0 {
					for _, id := range in.Body.TestCaseIDs {
						if !ids.Valid(id) {
							return errInvalid("test_case_ids", "test_case_ids contains an invalid identifier.")
						}
						t, err := s.store.GetTestCase(ctx, p.WorkspaceID, id)
						if err != nil {
							return s.mapStoreErr(err, "Test case "+id)
						}
						cases = append(cases, *t)
					}
				} else {
					pg, err := s.store.ListTestCases(ctx, p.WorkspaceID, in.Body.ProjectID, store.PageParams{Limit: 200})
					if err != nil {
						return s.mapStoreErr(err, "test cases")
					}
					cases = pg.Items
					for i, j := 0, len(cases)-1; i < j; i, j = i+1, j-1 {
						cases[i], cases[j] = cases[j], cases[i]
					}
				}
				return nil
			}
			if _, bound := approvalBudget(ctx); bound {
				if len(in.Body.TestCaseIDs) == 0 {
					return nil, errInvalid("test_case_ids", "An approved suite requires an explicit case set.")
				}
				if err := s.store.Atomic(ctx, func(c context.Context) error {
					if err := s.consumeApproval(c); err != nil {
						return err
					}
					limit, _ := approvalBudget(c)
					if len(in.Body.TestCaseIDs) > limit {
						return errForbidden("The test suite exceeds the approval budget.")
					}
					return load(c)
				}); err != nil {
					return nil, s.mapStoreErr(err, "approval")
				}
			} else if err := load(ctx); err != nil {
				return nil, err
			}
			start := time.Now()
			res := api.TestSuiteResult{Runs: []api.TestRun{}, Total: len(cases), Status: "passed"}
			runIDs := make([]string, 0, len(cases))
			var originals []string
			var protectedReceiver bool
			for i := range cases {
				if cases[i].Target.Type == "url" {
					res.Total--
					continue
				}
				if !testRunLimiter.Allow(p.WorkspaceID) {
					return nil, newError(http.StatusTooManyRequests, "", "Too many test runs. Wait a moment.")
				}
				if ctx.Err() != nil {
					return nil, s.mapStoreErr(ctx.Err(), "The test suite")
				}
				if err := s.checkDispatchAuthority(ctx); err != nil {
					return nil, err
				}
				execution, err := s.runTestCase(ctx, p, &cases[i], "", "", false)
				if err != nil {
					return nil, err
				}
				if execution.recovery != nil {
					res.Recoveries = append(res.Recoveries, *execution.recovery)
					continue
				}
				run := execution.run
				if !slices.Contains(runIDs, run.ID) {
					runIDs = append(runIDs, run.ID)
					if protectedTestInput(&cases[i]) {
						originals = append(originals, run.ID)
					}
				}
				if run.ResponseProtected {
					protectedReceiver = true
				}
				res.Runs = append(res.Runs, *run)
				switch run.Status {
				case "passed":
					res.Passed++
				case "failed":
					res.Failed++
				default:
					res.Errors++
				}
			}
			if res.Failed+res.Errors > 0 {
				res.Status = "failed"
			} else if len(res.Recoveries) > 0 {
				res.Status = "incomplete"
			}
			if !protectedReceiver && len(res.Recoveries) == 0 {
				res.DurationMs = int(time.Since(start).Milliseconds())
			}
			if err := s.authorizeTestResults(ctx, runIDs, originals); err != nil {
				return nil, err
			}
			return out(res), nil
		}, describe("Runs the listed test cases in order (or every test case of the workspace or project, oldest first) and returns a machine-readable summary for CI. Test cases with a url target are skipped; run them with the CLI."))

	type listRunsIn struct {
		Reveal bool `query:"reveal" doc:"Include original-capture diagnostics for a specific test_case_id. Requires audited source and original diagnostic access."`
		PageIn
		TestCaseID string `query:"test_case_id" format:"uuid"`
		Status     string `query:"status" enum:"passed,failed,error"`
	}
	reg(s, http.MethodGet, "/test-runs", "list-test-runs", tag, "List test execution history", read,
		func(ctx context.Context, in *listRunsIn) (*Out[api.Page[api.TestRun]], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			if in.Reveal {
				if in.TestCaseID == "" {
					return nil, errInvalid("test_case_id", "Choose the test case whose history to reveal.")
				}
				tc, err := s.store.GetTestCase(ctx, ws, in.TestCaseID)
				if err != nil {
					return nil, s.mapStoreErr(err, "The test case")
				}
				if err := s.authorizeCaptureHistory(ctx, tc); err != nil {
					return nil, err
				}
			}
			pg, err := s.store.ListTestRuns(ctx, ws, in.TestCaseID, in.Status, in.params(), in.Reveal, mustPrincipal(ctx).HasScope("mocks:read"))
			if err != nil {
				return nil, s.mapStoreErr(err, "test runs")
			}
			return out(pg), nil
		})

	reg(s, http.MethodGet, "/test-runs/{id}", "get-test-run", tag, "Get a test run", read,
		func(ctx context.Context, in *IDIn) (*Out[api.TestRun], error) {
			r, err := s.readTestRun(ctx, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The test run")
			}
			return out(*r), nil
		})

	type reportIn struct {
		Body api.TestRunReport
	}
	reg(s, http.MethodPost, "/test-runs/report", "report-test-run", tag, "Record a test run executed by the CLI", write,
		func(ctx context.Context, in *reportIn) (*Out[api.TestRun], error) {
			p := mustPrincipal(ctx)
			t, err := s.store.GetTestCase(ctx, p.WorkspaceID, in.Body.TestCaseID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The test case")
			}
			b := in.Body
			if b.Response != nil && len(b.Response.Body.Data) > 128<<10 {
				b.Response.Body.Data, b.Response.Body.Truncated = b.Response.Body.Data[:128<<10], true
			}
			run, err := s.store.InsertTestRun(ctx, p.WorkspaceID, &api.TestRun{TestCaseID: &t.ID, TestName: t.Name, Status: b.Status, Runner: "cli",
				TargetLabel: b.TargetLabel, DurationMs: b.DurationMs, Results: b.Results, Response: b.Response, Error: b.Error, ActorLabel: p.Label()}, nil)
			if err != nil {
				return nil, s.mapStoreErr(err, "test run")
			}
			return out(*run), nil
		}, status(http.StatusCreated), maxBody(2<<20), describe("Used by `wrongendpoint test run` to store local results. For capture-derived cases, the server cannot verify the local input policy. Read these results through audited history with test_case_id and reveal=true."))
}
