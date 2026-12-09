package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/schema"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testkit"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func (s *Server) registerTestMatrices(read, write auth.Permission) {
	const tag = "Testing"
	const path = "/test-suites/{id}"
	type revisionIn struct {
		IDIn
		Revision int64 `query:"revision" minimum:"0"`
	}
	reg(s, http.MethodGet, "/test-suites", "list-test-suites", tag, "List saved integration suites", read,
		func(ctx context.Context, in *PageIn) (*Out[api.Page[api.TestSuite]], error) {
			items, err := s.store.Suites(ctx, mustPrincipal(ctx).WorkspaceID, in.params())
			return out(items), s.mapStoreErr(err, "integration suites")
		})
	reg(s, http.MethodGet, path, "get-test-suite", tag, "Read a suite revision", read,
		func(ctx context.Context, in *revisionIn) (*Out[api.TestSuite], error) {
			version, err := s.store.SuiteVersion(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.Revision)
			if err != nil {
				return nil, s.mapStoreErr(err, "integration suite")
			}
			return out(version.Suite()), nil
		})
	save := func(ctx context.Context, id string, revision int64, body api.TestSuiteDefinition) (*Out[api.TestSuite], error) {
		p := mustPrincipal(ctx)
		body.Name = strings.TrimSpace(body.Name)
		if body.Name == "" {
			return nil, errInvalid("name", "Enter a suite name.")
		}
		raw, _ := json.Marshal(body)
		if len(raw) > 96<<10 || s.cfg.DataCredentials().ContainsOutputCredential(string(raw)) {
			return nil, errInvalid("suite", "Suite definitions are limited to 96 KiB and cannot contain installation credentials.")
		}
		if _, err := testkit.CompileSuite(body); err != nil {
			return nil, errInvalid("cases", err.Error())
		}
		pins, err := s.suitePins(ctx, p, body)
		if err != nil {
			return nil, err
		}
		item, err := s.store.SaveSuite(ctx, p.WorkspaceID, id, revision, body, pins)
		if err != nil {
			return nil, s.featureError(err, "integration suite")
		}
		if err := s.audit(ctx, "test_suite.save", "test_suite", item.ID, map[string]any{"revision": item.Revision}); err != nil {
			return nil, err
		}
		return out(*item), nil
	}
	regAtomic(s, http.MethodPost, "/test-suites", "create-test-suite", tag, "Save an integration suite", write,
		func(ctx context.Context, in *struct{ Body api.TestSuiteDefinition }) (*Out[api.TestSuite], error) {
			return save(ctx, "", 0, in.Body)
		}, status(http.StatusCreated), maxBody(128<<10))
	regAtomic(s, http.MethodPut, path, "revise-test-suite", tag, "Publish an integration suite revision", write,
		func(ctx context.Context, in *struct {
			IDIn
			Revision int64 `query:"revision" required:"true" minimum:"1"`
			Body     api.TestSuiteDefinition
		}) (*Out[api.TestSuite], error) {
			return save(ctx, in.ID, in.Revision, in.Body)
		}, maxBody(128<<10))
	reg(s, http.MethodPost, path+"/runs", "run-test-matrix", tag, "Queue a pinned integration suite", write,
		func(ctx context.Context, in *struct {
			IDIn
			Key  string `header:"Idempotency-Key" required:"true" minLength:"16" maxLength:"200"`
			Body struct {
				Revision int64 `json:"revision" minimum:"1"`
			}
		}) (*Out[api.TestMatrixRun], error) {
			row, err := s.runTestMatrix(ctx, mustPrincipal(ctx), in.ID, in.Body.Revision, in.Key)
			if err != nil {
				return nil, err
			}
			return out(*row), nil
		}, describe("The receipt returns immediately. Poll get-test-matrix for the terminal result. Suites use the saved query projection, and each parameter row starts from fresh strict mock fixture state. Endpoint signing is diagnostic. Retries with the same key return the recorded run."))
	reg(s, http.MethodGet, "/test-suite-runs/{id}", "get-test-matrix", tag, "Read retained case results", read,
		func(ctx context.Context, in *IDIn) (*Out[api.TestMatrixRun], error) {
			p := mustPrincipal(ctx)
			row, err := s.store.MatrixRun(ctx, p.WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "integration suite run")
			}
			version, err := s.store.SuiteVersion(ctx, p.WorkspaceID, row.SuiteID, row.Revision)
			if err != nil {
				return nil, s.mapStoreErr(err, "integration suite revision")
			}
			if err := suiteFixtureRead(p, version); err != nil {
				return nil, err
			}
			return out(*row), nil
		})
	reg(s, http.MethodGet, path+"/snapshots", "list-suite-snapshots", tag, "Read approved fixture snapshots", read,
		func(ctx context.Context, in *revisionIn) (*Out[[]api.SuiteSnapshot], error) {
			p := mustPrincipal(ctx)
			if !p.HasScope("mocks:read") {
				return nil, errForbidden("Fixture snapshots require mocks:read.")
			}
			version, err := s.store.SuiteVersion(ctx, p.WorkspaceID, in.ID, in.Revision)
			if err != nil {
				return nil, s.mapStoreErr(err, "integration suite")
			}
			rows, err := s.store.SuiteSnapshots(ctx, p.WorkspaceID, in.ID, version.Revision)
			return out(rows), s.mapStoreErr(err, "suite snapshots")
		})
	regAtomic(s, http.MethodPost, path+"/snapshots", "approve-suite-snapshot", tag, "Approve an observed fixture snapshot",
		perm(api.RoleAdmin, "tests:write"), func(ctx context.Context, in *struct {
			IDIn
			Body api.SuiteSnapshotApproval
		}) (*Out[api.SuiteSnapshot], error) {
			row, err := s.approveSuiteSnapshot(ctx, in.ID, in.Body)
			if err != nil {
				return nil, err
			}
			return out(*row), nil
		})
}

func (s *Server) suitePins(ctx context.Context, p *auth.Principal, def api.TestSuiteDefinition) ([]store.SuiteCasePin, error) {
	if err := workflowGrant(p, "tests:read"); err != nil {
		return nil, err
	}
	pins := make([]store.SuiteCasePin, 0, len(def.Cases))
	for _, c := range def.Cases {
		tc, headerRevision, err := s.store.PinSuiteCase(ctx, p.WorkspaceID, c.TestCaseID)
		if err != nil {
			return nil, s.mapStoreErr(err, "saved case")
		}
		if def.ProjectID != "" && (tc.ProjectID == nil || *tc.ProjectID != def.ProjectID) {
			return nil, errInvalid("project_id", "Select cases from the suite's test project.")
		}
		for _, a := range tc.Assertions {
			if a.Type == "response_time" {
				return nil, errInvalid("cases", "Versioned suites require assertions independent of wall-clock duration.")
			}
		}
		if err := s.suiteCaseGrant(ctx, p, tc, c); err != nil {
			return nil, err
		}
		raw, _ := json.Marshal(tc)
		if tc.Signing != nil && tc.Signing.Secret != "" || s.cfg.DataCredentials().ContainsOutputCredential(string(raw)) {
			return nil, errInvalid("cases", "Suite revisions require stored signing references and cannot retain installation credentials.")
		}
		var pin store.SuiteCasePin
		if c.FixtureID != "" {
			fixture, err := s.store.SuiteMockPin(ctx, p.WorkspaceID, tc.Target.ID, c.FixtureID)
			if err != nil {
				return nil, s.mapStoreErr(err, "strict mock fixture")
			}
			pin = *fixture
		}
		pin.Case, pin.HeaderRevision, pin.UpdatedAt = tc, headerRevision, tc.UpdatedAt
		pins = append(pins, pin)
	}
	return pins, nil
}

func (s *Server) suiteCaseGrant(ctx context.Context, p *auth.Principal, tc *api.TestCase, spec api.SuiteCase) error {
	if tc.SourceEventID != nil {
		return errInvalid("cases", "Versioned suites require authored cases with independent request inputs.")
	}
	switch tc.Target.Type {
	case "mock":
		if spec.FixtureID == "" || tc.Signing != nil || hasSuiteCredentialHeaders(tc.Request.Headers) {
			return errInvalid("fixture_id", "Mock cases require a named strict fixture and an unsigned request without credential headers.")
		}
		return workflowGrant(p, "mocks:read", "mocks:write")
	case "endpoint", "destination":
		if spec.FixtureID != "" || spec.Extract != "" || spec.Snapshot || spec.Assert != "" || tc.Target.Type == "destination" && spec.Body != "" {
			return errInvalid("cases", "Snapshots, result chaining and strict response expressions require a mock fixture.")
		}
		if tc.Target.Type == "destination" {
			if err := workflowGrant(p, "destinations:read"); err != nil {
				return err
			}
			d, err := s.store.GetDestination(ctx, p.WorkspaceID, tc.Target.ID, true)
			if err != nil {
				return s.mapStoreErr(err, "suite destination")
			}
			if !d.Verified || d.Paused || d.ArchivedAt != nil || d.VerificationMethod == "local_enrollment" {
				return errInvalid("cases", "A destination case requires active positive receiver proof.")
			}
		}
		return nil
	default:
		return errInvalid("cases", "Choose a saved endpoint, strict mock or destination test.")
	}
}

func hasSuiteCredentialHeaders(headers []api.Header) bool {
	for _, h := range headers {
		if h.Sensitive || sensitiveTestHeader(api.Redaction{}, h.Name) {
			return true
		}
	}
	return false
}

func suiteFixtureRead(p *auth.Principal, version *store.SuiteVersion) error {
	for _, pin := range version.Cases {
		if pin.Mock != nil && !p.HasScope("mocks:read") {
			return errForbidden("Fixture observations require mocks:read.")
		}
	}
	return nil
}

func (s *Server) runTestMatrix(ctx context.Context, p *auth.Principal, id string, rev int64, key string) (*api.TestMatrixRun, error) {
	if err := workflowGrant(p, "tests:read"); err != nil {
		return nil, err
	}
	ws := p.WorkspaceID
	ver, err := s.store.SuiteVersion(ctx, ws, id, rev)
	if err != nil {
		return nil, s.mapStoreErr(err, "integration suite")
	}
	if err := suiteFixtureRead(p, ver); err != nil {
		return nil, err
	}
	rows := ver.Definition.Rows
	if len(rows) == 0 {
		rows = []api.TestMatrixRow{{Name: "default"}}
	}
	var run *api.TestMatrixRun
	var fresh bool
	err = s.store.Atomic(ctx, func(ctx context.Context) error {
		var err error
		run, fresh, err = s.store.BeginMatrixRun(ctx, ws, id, store.ExecutionActor{Kind: string(p.Kind), ID: p.ActorID(), Session: p.SessionID}, key, rev, len(rows)*len(ver.Definition.Cases))
		if err != nil || !fresh {
			return err
		}
		return s.audit(ctx, "test_suite.run", "test_suite", id, map[string]any{"run_id": run.ID, "revision": rev, "cases": run.Total})
	})
	if errors.Is(err, store.ErrMatrixReportExpired) {
		return nil, errConflict("idempotency_response_unavailable", "The previous run report expired. This key is still bound to that run.")
	}
	if err != nil {
		return nil, s.featureError(err, "integration suite run")
	}
	return run, nil
}

// RunTestMatrices runs in the worker role. An API request owns only admission;
// neither HTTP disconnect nor a duplicate start can execute the queue item twice.
func (s *Server) RunTestMatrices(ctx context.Context) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		work, err := s.store.ClaimMatrix(ctx)
		if err == nil {
			s.executeTestMatrix(ctx, *work)
			continue
		}
		if !errors.Is(err, store.ErrNotFound) && ctx.Err() == nil {
			s.log.Warn("claim integration suite", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) executeTestMatrix(ctx context.Context, work store.MatrixWork) {
	ctx, cancel := context.WithDeadline(ctx, work.Deadline)
	defer cancel()
	state := "incomplete"
	defer func() {
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if err := s.store.FinishMatrixRun(finish, work.WorkspaceID, work.ID, state); err != nil && !errors.Is(err, store.ErrNotFound) {
			s.log.Warn("finish integration suite", "run_id", work.ID, "error", err)
		}
	}()
	p, err := s.store.MatrixAuthority(ctx, work)
	if err != nil {
		return
	}
	ver, err := s.store.SuiteVersion(ctx, work.WorkspaceID, work.SuiteID, work.Revision)
	if err != nil || suiteFixtureRead(p, ver) != nil {
		return
	}
	recheck := func(ctx context.Context) error {
		live, err := s.store.MatrixAuthority(ctx, work)
		if err != nil {
			return err
		}
		if live.Role != p.Role || !slices.Equal(live.Scopes, p.Scopes) {
			return store.ErrExecutionApproval
		}
		return nil
	}
	ctx = context.WithValue(ctx, infoKey, &requestInfo{ID: work.ID,
		DataCredentials: s.cfg.DataCredentials()})
	ctx = context.WithValue(context.WithValue(ctx, principalKey, p), recheckKey, recheck)
	program, err := testkit.CompileSuite(ver.Definition)
	if err != nil {
		return
	}
	snapshots, err := s.store.SuiteSnapshots(ctx, work.WorkspaceID, work.SuiteID, work.Revision)
	if err != nil {
		return
	}
	snapshotByCase := make(map[[2]string]api.SuiteSnapshot, len(snapshots))
	for _, snap := range snapshots {
		snapshotByCase[[2]string{snap.Row, snap.Case}] = snap
	}
	rows := ver.Definition.Rows
	if len(rows) == 0 {
		rows = []api.TestMatrixRow{{Name: "default"}}
	}
	failed, incomplete := false, false
	for _, row := range rows {
		result, err := s.runTestMatrixRow(ctx, p, ver, work.ID, row, program, snapshotByCase)
		if err != nil {
			return
		}
		for _, c := range result {
			failed = failed || c.Status == "failed" || c.Status == "error"
			incomplete = incomplete || c.Status == "incomplete"
		}
	}
	if incomplete {
		return
	}
	state = "passed"
	if failed {
		state = "failed"
	}
}

func (s *Server) runTestMatrixRow(ctx context.Context, p *auth.Principal, ver *store.SuiteVersion, run string, row api.TestMatrixRow,
	program []testkit.SuiteProgram, snapshots map[[2]string]api.SuiteSnapshot) ([]api.SuiteCaseResult, error) {
	ws := p.WorkspaceID
	envs := map[[2]string]*store.MockEnvironment{}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		for key, env := range envs {
			_ = s.store.DeleteMockFixture(cleanup, ws, key[0], env.ID)
		}
	}()
	values := map[string]any{}
	pinned := map[string]any{"fixture": ver.Definition.Fixture, "parameters": row.Values, "results": values}
	results := make([]api.SuiteCaseResult, 0, len(program))
	for i, spec := range ver.Definition.Cases {
		if err := s.checkDispatchAuthority(ctx); err != nil {
			return nil, err
		}
		if !testRunLimiter.Allow(ws) {
			return nil, newError(http.StatusTooManyRequests, "", "Too many test runs. Wait a moment.")
		}
		result := api.SuiteCaseResult{Row: row.Name, Name: spec.Name, Status: "error"}
		pin := ver.Cases[i]
		tc, headerRevision, err := s.store.SuiteCase(ctx, ws, spec.TestCaseID, pin)
		switch {
		case err != nil:
			result.Failure = "The pinned saved case is unavailable. Publish a new suite revision."
		case tc.Signing != nil && tc.Signing.Secret != "" || s.suiteCaseGrant(ctx, p, tc, spec) != nil:
			result.Failure = "The case or fixture is unavailable to this actor."
		default:
			var token string
			if pin.Mock != nil {
				key := [2]string{tc.Target.ID, spec.FixtureID}
				env := envs[key]
				if env == nil {
					env, err = s.store.CreateSuiteMock(ctx, ws, tc.Target.ID, spec.FixtureID, pin)
					if err == nil {
						envs[key] = env
					}
				}
				if err != nil || env.Token == nil {
					result.Failure = "The pinned mock rules are unavailable. Publish a new suite revision."
					break
				}
				token = *env.Token
			}
			s.runMatrixCase(ctx, p, tc, spec, program[i], pinned, values, token, run, headerRevision, snapshots[[2]string{row.Name, spec.Name}], &result)
		}
		if err := s.store.RecordMatrixCase(ctx, ws, run, result); err != nil {
			return nil, s.mapStoreErr(err, "integration suite case")
		}
		results = append(results, result)
	}
	return results, nil
}

func (s *Server) runMatrixCase(ctx context.Context, p *auth.Principal, tc *api.TestCase, spec api.SuiteCase, program testkit.SuiteProgram,
	pinned, values map[string]any, token, matrixID, headerRevision string, snapshot api.SuiteSnapshot, result *api.SuiteCaseResult) {
	if program.Body != nil {
		body, err := testkit.SuiteBody(ctx, program.Body, pinned)
		if err != nil || len(body) > 64<<10 || s.cfg.DataCredentials().ContainsOutputCredential(body) {
			result.Failure = "The pinned inputs could not prepare the request."
			return
		}
		tc.Request.Body, tc.Request.BodyEncoding = body, "utf8"
	}
	var key string
	if tc.Target.Type == "destination" {
		key = "suite:" + digest([]byte(matrixID+"/"+result.Row+"/"+spec.Name))
	}
	execution, err := s.runTestCaseWithFixture(ctx, p, tc, "", key, false, testRunFixture{Token: token, PositiveProof: true, HeaderRevision: headerRevision, MatrixID: matrixID})
	if err != nil {
		result.Failure = "The test could not execute with current authority and receiver configuration."
		if key != "" {
			// A lost connection can hide a committed reservation. Keep the
			// matrix key bound even if the receiver result was never recorded.
			result.Status = "incomplete"
		}
		return
	}
	if execution.recovery != nil {
		result.Status, result.Failure = "incomplete", "The receiver operation has no authorized result."
		return
	}
	run := execution.run
	result.TestRunID, result.Status = &run.ID, run.Status
	if op := run.ReceiverOperation; op != nil && (op.Status == "held" || op.Status == "pending") {
		result.Status, result.Failure = "incomplete", "The receiver operation is unresolved."
		return
	}
	if run.ResponseProtected {
		result.Status, result.Failure = "error", "The receiver result is protected."
		if spec.Snapshot {
			result.Snapshot = "unavailable"
		}
		return
	}
	switch run.Status {
	case "error":
		result.Failure = "The test returned an error."
		return
	case "failed":
		result.Failure = "The saved case assertions failed."
	}
	if program.Assert != nil || spec.Extract != "" {
		if run.Response == nil || run.Response.Body.Truncated || run.Response.Body.Encoding != "utf8" {
			result.Status, result.Failure = "error", "A complete JSON fixture response is required."
			return
		}
		body, ok := rules.DecodeJSON([]byte(run.Response.Body.Data))
		if !ok {
			result.Status, result.Failure = "error", "A complete JSON fixture response is required."
			return
		}
		if program.Assert != nil {
			vars := testkit.SuiteVars(pinned)
			vars["body"] = body
			passed, err := program.Assert.EvalBool(ctx, vars)
			if err != nil || !passed {
				result.Status, result.Failure = "failed", "The strict fixture assertion failed."
			}
		}
		if spec.Extract != "" && result.Status == "passed" {
			value, found := rules.Lookup(body, program.Extract)
			encoded, err := schema.EncodeFormat("json", value)
			if !found || err != nil || len(encoded) > testkit.SuiteSnapshotBytes {
				result.Status, result.Failure = "error", "The selected fixture result is unavailable."
			} else {
				values[spec.Name] = value
			}
		}
	}
	if spec.Snapshot {
		result.SnapshotRevision, result.ExpectedSHA256 = snapshot.Revision, snapshot.SHA256
		_, actual, ok := testkit.CanonicalSuiteSnapshot(run)
		result.ActualSHA256 = actual
		switch {
		case !ok:
			result.Status, result.Snapshot, result.Failure = "error", "unavailable", "A complete bounded JSON fixture response is required."
		case snapshot.Revision == 0:
			result.Status, result.Snapshot, result.Failure = "failed", "missing", "The fixture response needs snapshot approval."
		case actual != snapshot.SHA256:
			result.Status, result.Snapshot, result.Failure = "failed", "different", "The fixture response differs from the approved snapshot."
		default:
			result.Snapshot = "match"
		}
	}
	if result.Status != "passed" {
		delete(values, spec.Name)
	}
}

func (s *Server) approveSuiteSnapshot(ctx context.Context, id string, in api.SuiteSnapshotApproval) (*api.SuiteSnapshot, error) {
	p := mustPrincipal(ctx)
	if err := workflowGrant(p, "tests:read", "mocks:read"); err != nil {
		return nil, err
	}
	ws := p.WorkspaceID
	run, err := s.store.MatrixRun(ctx, ws, in.RunID)
	if err != nil {
		return nil, s.mapStoreErr(err, "integration suite run")
	}
	if run.SuiteID != id || run.Status == "running" {
		return nil, errInvalid("run_id", "Choose a retained observation for this suite.")
	}
	for _, c := range run.Cases {
		if c.Row != in.Row || c.Name != in.Case || c.TestRunID == nil {
			continue
		}
		if c.ActualSHA256 == "" || c.ActualSHA256 != in.ObservedSHA256 || c.SnapshotRevision != in.ExpectedRevision {
			return nil, errConflict("precondition_failed", "The candidate or reviewed snapshot revision changed.")
		}
		observation, err := s.readTestRun(ctx, *c.TestRunID)
		if err != nil {
			return nil, s.mapStoreErr(err, "fixture observation")
		}
		document, sha, ok := testkit.CanonicalSuiteSnapshot(observation)
		if !ok || sha != in.ObservedSHA256 || s.cfg.DataCredentials().ContainsOutputCredential(document) {
			return nil, errInvalid("run_id", "The candidate is protected or no longer available.")
		}
		snapshot, err := s.store.SaveSuiteSnapshot(ctx, ws, id, run.Revision, c.Row, c.Name, document, sha, in.ExpectedRevision)
		if errors.Is(err, store.ErrConflict) {
			return nil, errConflict("precondition_failed", "Another reviewer changed the snapshot.")
		}
		if err != nil {
			return nil, s.mapStoreErr(err, "suite snapshot")
		}
		if err := s.audit(ctx, "test_suite.snapshot_approve", "test_suite", id, map[string]any{
			"run_id": in.RunID, "revision": run.Revision, "snapshot_revision": snapshot.Revision, "row": c.Row, "case": c.Name, "sha256": sha,
		}); err != nil {
			return nil, err
		}
		return snapshot, nil
	}
	return nil, errNotFound("A retained fixture observation")
}
