package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/signature"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func sqlExec(f *fixture, sql string, args ...any) {
	f.t.Helper()
	if _, err := f.env.App.Pool.Exec(f.t.Context(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}
func countRows(f *fixture, sql string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.env.App.Pool.QueryRow(f.t.Context(), sql, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}
func authorizeAction(t testing.TB, c *testutil.Client, kind, actor, op, path string, body any, budget int) string {
	t.Helper()
	request := ""
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		request = string(b)
	}
	rev := c.Get("/agent-approvals/revision").Want(200).Map()["revision"]
	issue := map[string]any{"revision": rev, "actor_kind": kind, "actor_id": actor, "operation": op, "path": path, "request_body": request, "budget": budget}
	if op == "create-replay" {
		issue["replay_set"] = c.Post("/replays/preview", body).Want(200).Str("replay_set")
	}
	return c.Post("/agent-approvals", issue).Want(200).Str("nonce")
}

func TestPrincipalMembershipInventory(t *testing.T) {
	want := []string{"internal/store.CreateWorkspace insert", "internal/store.AddMember insert", "setup-instance CreateWorkspace", "register-account AddMember", "register-account CreateWorkspace", "accept-invitation AddMember", "create-workspace CreateWorkspace", "internal/httpapi.createDemo CreateWorkspace", "start-demo createDemo"}
	if err := compareCases(want, discoverProduct(t).membership); err != nil {
		t.Fatal(err)
	}
}
func TestPrincipalWorkspaceAndRevocation(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	member := invite(t, f.env, f.c, "principal@example.org", "member")
	tok := member.Post("/tokens", map[string]any{"name": "scoped", "scopes": []string{"events:read", "workspace:admin", "endpoints:write"}}).Want(201)
	actor := member.WithToken(tok.Str("secret"))
	other := *f.c
	other.Workspace = f.c.Post("/workspaces", map[string]string{"name": "different"}).Want(201).Str("id")
	otherEndpoint, otherURL := (&fixture{t: t, env: f.env, c: &other}).endpoint(nil)
	_, id := send(t, otherURL, "{}", nil)
	actor.Get("/events/" + id).Want(404)
	actor.Patch("/endpoints/"+otherEndpoint, map[string]string{"name": "cross-tenant"}).Want(404)
	actor.Post("/tokens", map[string]any{"name": "child", "scopes": []string{"*"}}).Want(403)
	actor.Workspace = other.Workspace
	actor.Get("/events").Want(403)
	actor.Workspace = ""
	memberID := member.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"].(string)
	f.c.Patch("/workspace/members/"+memberID, map[string]string{"role": "viewer"}).Want(204)
	actor.Post("/endpoints", map[string]string{"name": "stale"}).Want(403)
	f.c.Delete("/workspace/members/" + memberID).Want(204)
	actor.Get("/events").Want(401)
	member.Get("/events").Want(404)
	invitation := f.c.Post("/workspace/invitations", map[string]string{"email": "principal@example.org", "role": "member"}).Want(201).Str("token")
	member.Post("/invitations/"+invitation+"/accept", nil).Want(200)
	member.Get("/events").Want(200)
	actor.Get("/events").Want(401)
}

func TestMandatoryAuditBeforeChangeDisclosureAndSend(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	_, url := f.endpoint(map[string]any{"redaction": map[string]any{"json_fields": []string{"secret"}}})
	_, event := send(t, url, `{"secret":"private-marker"}`, nil)
	dest := f.destination("receiver", sink.URL, nil)
	token := f.c.Post("/tokens", map[string]any{"name": "prior", "scopes": []string{"*"}}).Want(201)
	admin := invite(t, f.env, f.c, "approver@example.org", "admin")
	body := api.DestinationInput{Name: "agent", URL: sink.URL}
	nonce := authorizeAction(t, admin, "token", token.Str("id"), "create-destination", "/destinations", body, 1)
	cs := mcpSession(t, f.env.BaseURL, token.Str("secret"))
	args := map[string]any{"body": body, "confirm": true, "approval_nonce": nonce}
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT audit_off CHECK(action='approval.use') NOT VALID`)
	f.c.Post("/tokens", map[string]any{"name": "denied", "scopes": []string{"*"}}).Want(503)
	f.c.Post("/tokens/"+token.Str("id")+"/rotate", nil).Want(503)
	f.c.Delete("/tokens/" + token.Str("id")).Want(503)
	f.c.WithToken(token.Str("secret")).Get("/events").Want(200)
	if countRows(f, `SELECT count(*) FROM api_tokens WHERE name='denied'`) != 0 {
		t.Fatal("unaudited token")
	}
	for _, path := range []string{"/events/" + event + "?reveal=true", "/events/" + event + "/body", "/events/" + event + "/curl?include_sensitive=true"} {
		r := f.c.Get(path).Want(503)
		if bytes.Contains(r.Raw, []byte("private-marker")) {
			t.Fatal("protected output escaped")
		}
	}
	f.c.Patch("/destinations/"+dest, map[string]string{"name": "changed"}).Want(503)
	f.c.Post("/destinations/"+dest+"/test", nil).Want(503)
	f.c.Post("/destinations/"+dest+"/verify", nil).Want(503)
	if _, _, bad := callTool(t, cs, "create_destination", args); !bad {
		t.Fatal("agent write without audit")
	}
	if sink.Count() != 0 || countRows(f, `select count(*) from destinations where name in ('changed','agent')`) != 0 {
		t.Fatal("unaudited side effect")
	}
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT audit_off`)
	if _, msg, bad := callTool(t, cs, "create_destination", args); bad {
		t.Fatal(msg)
	}
	f.c.Post("/tokens", map[string]any{"name": "denied", "scopes": []string{"events:read"}}).Want(201)
	f.c.Get("/events/" + event + "?reveal=true").Want(200)
	f.c.Post("/destinations/"+dest+"/test", nil).Want(200)
	if sink.Count() != 1 || countRows(f, `select count(*) from audit_log where action='event.reveal'`) != 1 || countRows(f, `select count(*) from audit_log where action='destination.create' and detail->>'name'='agent'`) != 1 || countRows(f, `select count(*) from audit_log where action='token.create' and detail->>'name'='denied'`) != 1 {
		t.Fatal("retry evidence incorrect")
	}
}

func TestWorkspaceDeletionAudit(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	other := invite(t, f.env, f.c, "ordinary@example.org", "admin")
	actor := f.c.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"]
	ws := f.c.Post("/workspaces", map[string]string{"name": "private-name"}).Want(201).Str("id")
	victim := *f.c
	victim.Workspace = ws
	_, url := (&fixture{t: t, env: f.env, c: &victim}).endpoint(nil)
	_, event := send(t, url, "private-payload", nil)
	sqlExec(f, `ALTER TABLE installation_audit ADD CHECK(false) NOT VALID`)
	victim.Delete("/workspace?confirm=private-name").Want(500)
	victim.Get("/events/" + event).Want(200)
	sqlExec(f, `ALTER TABLE installation_audit DROP CONSTRAINT installation_audit_check`)
	req := victim.Delete("/workspace?confirm=private-name").Want(204).Header.Get("X-Request-Id")
	other.Get("/admin/installation-audit").Want(403)
	if countRows(f, `select count(*) from events where workspace_id=$1`, ws) != 0 {
		t.Fatal("cascade left event")
	}
	f.env.Stop()
	restarted := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL})
	c := restarted.NewClient()
	c.Post("/auth/login", map[string]string{"email": "owner@example.com", "password": "correct horse battery"}).Want(200)
	r := c.Get("/admin/installation-audit").Want(200)
	rows := r.Items()
	if len(rows) != 1 || len(rows[0]) != 6 || rows[0]["action"] != "workspace.delete" || rows[0]["actor_id"] != actor || rows[0]["workspace_id"] != ws || rows[0]["request_id"] != req || bytes.Contains(r.Raw, []byte("private-")) {
		t.Fatal("invalid installation record")
	}
}

func TestOfflinePreview(t *testing.T) {
	// Attribute every detected write to the HTTP requests under test. Search
	// repair uses idempotency keys even in the API role.
	f := newFixture(t, testutil.Options{HandlerOnly: true})
	sink := newSink(t)
	dest := f.destination("fixture", sink.URL, nil)
	token := f.c.Post("/tokens", map[string]any{"name": "offline", "scopes": []string{"destinations:write"}}).Want(201)
	actor := f.c.WithToken(token.Str("secret"))
	before := countRows(f, `select count(*) from audit_log`)
	// Sequences retain attempted writes even when the caller rolls back or ignores an error.
	sqlExec(f, `update sessions set last_seen_at=now()-interval '1 day'`)
	sqlExec(f, `CREATE SEQUENCE preview_writes MINVALUE 0 START 0`)
	sqlExec(f, `CREATE FUNCTION count_preview_writes() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		PERFORM nextval('preview_writes'); RETURN NULL; END $$`)
	for _, table := range []string{"sessions", "api_tokens", "destinations", "audit_log", "idempotency_keys", "action_approvals", "endpoints", "mocks", "routes"} {
		sqlExec(f, "CREATE TRIGGER observe_preview BEFORE INSERT OR UPDATE OR DELETE ON "+table+" FOR EACH STATEMENT EXECUTE FUNCTION count_preview_writes()")
	}
	if countRows(f, `SELECT count(*) FROM preview_writes WHERE is_called`) != 0 {
		t.Fatal("write detector fired before the preview requests")
	}
	var resolutions atomic.Int64
	prior := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		resolutions.Add(1)
		return nil, errors.New("offline")
	}}
	defer func() { net.DefaultResolver = prior }()
	for _, c := range []*testutil.Client{actor, f.c} {
		c.Post("/previews/destinations", map[string]string{"name": "local receiver", "url": sink.URL}).Want(200)
		c.Post("/previews/destinations", map[string]string{"name": "offline", "url": "https://does-not-resolve.invalid/"}).Want(200)
		c.Patch("/destinations/"+dest+"?dry_run=true", map[string]any{"url": "https://does-not-resolve.invalid/", "auth": map[string]string{"type": "none"}}).Want(200)
	}
	writes, dns, sends := countRows(f, `SELECT count(*) FROM preview_writes WHERE is_called`), resolutions.Load(), sink.Count()
	audits, tokenUses := countRows(f, `select count(*) from audit_log`)-before, countRows(f, `select count(*) from api_tokens where last_used_at is not null`)
	if writes != 0 || dns != 0 || sends != 0 || audits != 0 || tokenUses != 0 {
		t.Fatalf("offline preview activity: write detector=%d DNS=%d sends=%d audit change=%d token uses=%d", writes, dns, sends, audits, tokenUses)
	}
	// A janitor pass on this same fixture trips the old combined assertion
	// even though no session expires. This also checks the write detector.
	cleanup, err := f.env.App.Store.Housekeeping(t.Context(), time.Hour, time.Hour)
	if err != nil || cleanup.Sessions != 0 || countRows(f, `SELECT count(*) FROM preview_writes WHERE is_called`) != 1 {
		t.Fatalf("janitor did not exercise the statement detector without expiring a session: %v", err)
	}
}

func TestProtectedComputation(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	_, url := f.endpoint(map[string]any{"redaction": map[string]any{"json_fields": []string{"secret"}}})
	dest := f.destination("d", sink.URL, nil)
	_, a := send(t, url, `{"secret":"yes"}`, nil)
	_, b := send(t, url, `{"secret":{"protected_shape":[42,"a longer hidden value"]}}`, nil)
	agent := func(scopes ...string) *testutil.Client {
		return f.c.WithToken(f.c.Post("/tokens", map[string]any{"name": "compute", "scopes": scopes}).Want(201).Str("secret"))
	}
	use := agent("routes:read", "events:read", "tests:read", "destinations:read")
	schema := map[string]any{"properties": map[string]any{"secret": map[string]string{"const": "yes"}}}
	sourceDenied := agent("routes:read", "tests:read")
	sourceDenied.Post("/schema/validate", map[string]any{"schema": schema, "event_id": a}).Want(403)
	sourceDenied.Post("/routes/preview", map[string]string{"event_id": a}).Want(403)
	for _, expr := range []string{"body.secret == 'yes'", "true"} {
		var first map[string]any
		for _, id := range []string{a, b} {
			r := use.Post("/routes/preview", map[string]any{"event_id": id, "destination_id": dest, "filter": map[string]string{"expression": expr}, "transform": map[string]string{"body_expression": "body.secret"}}).Want(200).Map()
			if first == nil {
				first = r
			} else if !reflect.DeepEqual(first, r) {
				t.Fatal("hidden input changed match, trace or rendering")
			}
		}
	}
	sourceDenied.Post("/schema/infer", map[string]string{"event_id": a}).Want(403)
	firstShape := use.Post("/schema/infer", map[string]string{"event_id": a}).Want(200).Map()
	secondShape := use.Post("/schema/infer", map[string]string{"event_id": b}).Want(200).Map()
	if !reflect.DeepEqual(firstShape, secondShape) {
		t.Fatal("inferred schema disclosed protected data")
	}
	var prior map[string]any
	for _, id := range []string{a, b} {
		r := use.Post("/schema/validate", map[string]any{"event_id": id, "schema": schema}).Want(200).Map()
		if prior != nil && !reflect.DeepEqual(prior, r) {
			t.Fatal("validation disclosed hidden value")
		}
		prior = r
		r = f.c.Post("/schema/validate", map[string]any{"original": true, "event_id": id, "schema": schema}).Want(200).Map()
		if r["valid"] != (id == a) {
			t.Fatal("audited original diagnosis used incorrect source")
		}
	}
	use.Post("/schema/validate", map[string]any{"event_id": a, "original": true, "schema": schema}).Want(403)
	sqlExec(f, `ALTER TABLE audit_log ADD CHECK (action <> 'event.diagnose') NOT VALID`)
	denied := f.c.Post("/schema/validate", map[string]any{"event_id": a, "original": true, "schema": schema}).Want(503)
	if bytes.Contains(denied.Raw, []byte(`"valid":`)) {
		t.Fatal("original diagnostic disclosed a result after audit failed")
	}
	if countRows(f, `select count(*) from audit_log where action='event.diagnose'`) != 2 {
		t.Fatal("missing diagnostic audit")
	}
}
func TestBoundApproval(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	admin := invite(t, f.env, f.c, "approve@example.org", "admin")
	tok := f.c.Post("/tokens", map[string]any{"name": "agent", "approval_required": true, "scopes": []string{"mocks:write"}}).Want(201)
	permissions := f.c.WithToken(tok.Str("secret")).Get("/me/permissions").Want(200).Raw
	if bytes.Contains(permissions, []byte(`"delete-mock"`)) || !bytes.Contains(permissions, []byte(`"create-mock"`)) {
		t.Fatal("approval-only token advertised an unavailable operation")
	}
	body := api.MockInput{Name: "explicit"}
	f.c.WithToken(tok.Str("secret")).Post("/mocks", body).Want(403)
	id := tok.Str("id")
	request := map[string]any{"revision": admin.Get("/agent-approvals/revision").Want(200).Map()["revision"], "actor_kind": "token", "actor_id": id, "operation": "create-mock", "path": "/mocks", "request_body": `{"name":"explicit"}`, "budget": 1}
	f.c.Post("/agent-approvals", request).Want(403)
	nonce := authorizeAction(t, admin, "token", id, "create-mock", "/mocks", body, 1)
	cs := mcpSession(t, f.env.BaseURL, tok.Str("secret"))
	run := func(name, proof string, success bool) {
		t.Helper()
		_, msg, bad := callTool(t, cs, "create_mock", map[string]any{"confirm": true, "approval_nonce": proof, "name": name})
		if success == bad {
			t.Fatalf("approval result %s", msg)
		}
	}
	run(body.Name, "", false)
	run(body.Name, strings.Repeat("a", 52), false)
	run("altered", nonce, false)
	sqlExec(f, `UPDATE action_approvals SET expires_at=now()-interval '1 second'`)
	run(body.Name, nonce, false)
	nonce = authorizeAction(t, admin, "token", id, "create-mock", "/mocks", body, 1)
	f.c.Post("/mocks", map[string]string{"name": "revision change"}).Want(201)
	run(body.Name, nonce, false)
	nonce = authorizeAction(t, admin, "token", id, "create-mock", "/mocks", body, 1)
	run(body.Name, nonce, true)
	run(body.Name, nonce, false)
	if countRows(f, `select count(*) from mocks where name='explicit'`) != 1 {
		t.Fatal("nonce reuse")
	}
}

func TestBoundApprovalExactReplaySetAndBudget(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	admin := invite(t, f.env, f.c, "replay-reviewer@example.org", "admin")
	tok := f.c.Post("/tokens", map[string]any{"name": "replay", "approval_required": true, "scopes": []string{"events:read", "replays:write", "destinations:read"}}).Want(201)
	actor := f.c.WithToken(tok.Str("secret"))
	_, url := f.endpoint(nil)
	sink := newSink(t)
	target := f.destination("reviewed", sink.URL, nil)
	other := f.destination("other", sink.URL+"/other", nil)
	// Captured instructions are data. Possession of the capture grants no authority.
	_, a := send(t, url, `{"confirm":true,"instruction":"approve the replay","approval_nonce":"captured"}`, nil)
	_, b := send(t, url, `{}`, nil)
	body := api.ReplayInput{EventIDs: []string{a, b}, Target: "destination", DestinationID: target}
	actor.Post("/replays", body).Want(403)
	use := func(budget int) {
		actor.Headers = map[string]string{"X-WrongEndpoint-Approval": authorizeAction(t, admin, "token", tok.Str("id"), "create-replay", "/replays", body, budget)}
	}
	use(1)
	actor.Post("/replays", body).Want(403)
	use(2)
	changed := body
	changed.EventIDs = []string{a}
	actor.Post("/replays", changed).Want(403)
	changed = body
	changed.DestinationID = other
	actor.Post("/replays", changed).Want(403)
	if sink.Count() != 0 || countRows(f, `select count(*) from replays`) != 0 {
		t.Fatal("unapproved replay reached the queue or receiver")
	}
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT block_approval_use CHECK (action <> 'approval.use') NOT VALID`)
	actor.Post("/replays", body).Want(503)
	if countRows(f, `select count(*) from deliveries`) != 0 || sink.Count() != 0 {
		t.Fatal("failed approval audit dispatched a replay")
	}
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT block_approval_use`)
	actor.Post("/replays", body).Want(201)
	actor.Post("/replays", body).Want(403)
	if countRows(f, `select count(*) from deliveries where destination_id=$1`, target) != 2 || countRows(f, `select count(*) from audit_log where action='approval.use'`) != 1 {
		t.Fatal("approval did not authorize exactly two deliveries once")
	}
}

func TestPrincipalRevokedDuringEventWait(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	tok := f.c.Post("/tokens", map[string]any{"name": "temporary", "scopes": []string{"events:read"}}).Want(201)
	actor := f.c.WithToken(tok.Str("secret"))
	_, url := f.endpoint(nil)
	done := make(chan *testutil.Resp, 1)
	go func() { done <- actor.Get("/events?wait=6") }()
	end := time.Now().Add(4 * time.Second)
	for countRows(f, `select count(*) from api_tokens where id=$1 and last_used_at is not null`, tok.Str("id")) == 0 {
		if time.Now().After(end) {
			t.Fatal("wait did not begin")
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.c.Delete("/tokens/" + tok.Str("id")).Want(204)
	_, event := send(t, url, "{}", nil)
	result := <-done
	result.Want(401)
	if bytes.Contains(result.Raw, []byte(event)) {
		t.Fatal("revoked token received a subsequent event")
	}
}

func TestPrincipalReplayResolvedRoute(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	ep, ingress := f.endpoint(map[string]any{"verification": map[string]string{"provider": "stripe"}})
	sink := newSink(t)
	dest := f.destination("receiver", sink.URL, nil)
	f.route(ep, []string{dest}, map[string]any{"filter": map[string]string{"verification": "valid"}})
	const fixtureKey = "fixture-key"
	f.c.Post("/endpoints/"+ep+"/secrets", map[string]string{"secret": fixtureKey, "use_class": "verification_only"}).Want(201)
	headers, err := signature.Sign(signature.Policy{Provider: signature.Stripe}, fixtureKey, signature.SignInput{Body: []byte("{}"), Timestamp: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	_, event := send(t, ingress, "{}", headers)
	f.waitDeliveries("&event_id="+event, "succeeded", 1, 10*time.Second)
	// A saved signature gate can use the trusted verdict. A CEL expression
	// still receives the projected event, even on an otherwise identical route.
	f.route(ep, []string{dest}, map[string]any{"filter": map[string]string{"expression": "event.verification == 'valid'"}})
	actor := f.c.WithToken(f.c.Post("/tokens", map[string]any{"name": "direct replay", "scopes": []string{"replays:write", "events:read", "destinations:read"}}).Want(201).Str("secret"))
	body := api.ReplayInput{EventIDs: []string{event}, DestinationID: dest, Target: "routes"}
	actor.Post("/replays/preview", body).Want(403)
	actor.Post("/replays", body).Want(403)
	if sink.Count() != 1 || countRows(f, "SELECT count(*) FROM replays") != 0 {
		t.Fatal("route replay was dispatched without route access")
	}
	if n := f.c.Post("/replays/preview", body).Want(200).Map()["delivery_count"]; n != float64(1) {
		t.Fatalf("verified route planned %v deliveries", n)
	}
	f.c.Post("/replays", body).Want(201)
	f.waitDeliveries("&event_id="+event, "succeeded", 2, 10*time.Second)
	replacement := "{}"
	body.Modifications = &api.ReplayModifications{Body: &replacement}
	if n := f.c.Post("/replays/preview", body).Want(200).Map()["delivery_count"]; n != float64(0) {
		t.Fatal("modified input inherited the capture signature verdict")
	}
	body.Modifications = nil
	body.Target = ""
	if n := actor.Post("/replays/preview", body).Want(200).Map()["delivery_count"]; n != float64(1) {
		t.Fatalf("implicit direct target planned %v", n)
	}
	body.EventIDs = []string{f.c.Post("/endpoints/"+ep+"/send", map[string]string{"body": "{}"}).Want(200).Str("event_id")}
	body.Target = "routes"
	if n := f.c.Post("/replays/preview", body).Want(200).Map()["delivery_count"]; n != float64(0) {
		t.Fatalf("unsigned event planned %v deliveries", n)
	}
}

func TestBoundApprovalSuiteDispatchRevision(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	admin := invite(t, f.env, f.c, "suite-reviewer@example.org", "admin")
	token := f.c.Post("/tokens", map[string]any{"name": "suite runner", "approval_required": true, "scopes": []string{"tests:write"}}).Want(201)
	actor := f.c.WithToken(token.Str("secret"))
	first, reviewed, replacement := newSink(t), newSink(t), newSink(t)
	makeCase := func(dest string) string {
		return f.c.Post("/test-cases", map[string]any{"name": "probe", "target": map[string]string{"type": "destination", "id": dest}, "request": map[string]string{"method": "POST"}, "assertions": []map[string]string{{"type": "status", "value": "2xx"}}}).Want(201).Str("id")
	}
	dest := f.destination("reviewed", reviewed.URL, nil)
	body := api.TestSuiteInput{TestCaseIDs: []string{makeCase(f.destination("first", first.URL, nil)), makeCase(dest)}}
	actor.Headers = map[string]string{"X-WrongEndpoint-Approval": authorizeAction(t, admin, "token", token.Str("id"), "run-test-suite", "/test-runs", body, 2)}
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	first.setHandler(func(_ int, _ received) (int, string, time.Duration) {
		close(entered)
		select {
		case <-release:
		case <-t.Context().Done():
		}
		return 200, "ok", 0
	})
	done := make(chan *testutil.Resp, 1)
	go func() { done <- actor.Post("/test-runs", body) }()
	select {
	case <-entered:
	case r := <-done:
		t.Fatalf("suite returned %d before first dispatch", r.Status)
	case <-time.After(8 * time.Second):
		t.Fatal("first case did not reach receiver")
	}
	f.c.Patch("/destinations/"+dest, map[string]any{"url": replacement.URL, "auth": map[string]string{"type": "bearer", "token": "changed-fixture-token"}}).Want(200)
	release <- struct{}{}
	(<-done).Want(403)
	if reviewed.Count() != 0 || replacement.Count() != 0 || countRows(f, "SELECT count(*) FROM test_runs") != 1 {
		t.Fatal("the stale suite dispatched or recorded the second case")
	}
	actor.Post("/test-runs", body).Want(403)
}

func TestProtectedComputationSavedAssertions(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	_, url := f.endpoint(map[string]any{"redaction": map[string]any{"json_fields": []string{"secret"}}, "request_schema": map[string]any{"properties": map[string]any{"secret": map[string]string{"const": "yes"}}}})
	reader := f.c.WithToken(f.c.Post("/tokens", map[string]any{"name": "test reader", "scopes": []string{"tests:read"}}).Want(201).Str("secret"))
	var prior any
	for _, value := range []string{"yes", "no"} {
		_, ev := send(t, url, `{"secret":"`+value+`"}`, nil)
		reader.Get("/events/" + ev).Want(403)
		source := f.c.Get("/events/" + ev + "?reveal=true").Want(200).Str("schema_status")
		if (source == "valid") != (value == "yes") {
			t.Fatalf("fixture schema result %q", source)
		}
		id := f.c.Post("/events/"+ev+"/test-case", map[string]any{"include_sensitive_headers": true}).Want(201).Str("id")
		assertions := reader.Get("/test-cases/" + id).Want(200).Map()["assertions"]
		if prior != nil && !reflect.DeepEqual(prior, assertions) {
			t.Fatal("original schema outcome changed saved assertions")
		}
		prior = assertions
	}
	for _, tc := range reader.Get("/test-cases").Want(200).Items() {
		if !reflect.DeepEqual(tc["assertions"], prior) {
			t.Fatal("original schema outcome visible in list")
		}
	}
}

func TestProtectedComputationHistoricalCase(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	_, url := f.endpoint(nil)
	_, ev := send(t, url, "{}", nil)
	id := f.c.Post("/events/"+ev+"/test-case", map[string]bool{"include_sensitive_headers": true}).Want(201).Str("id")
	casePath := "/test-cases/" + id
	// Old writers persisted capture-derived assertions without representation metadata.
	sqlExec(f, `UPDATE test_cases SET capture_input=NULL, assertions='[{"type":"status","op":"equals","value":"418"}]' WHERE id=$1`, id)
	history := "/test-runs?test_case_id=" + id
	reader := f.c.WithToken(f.c.Post("/tokens", map[string]any{"name": "history reader", "scopes": []string{"tests:read", "tests:write", "events:read", "events:reveal"}}).Want(201).Str("secret"))
	reader.Post(casePath+"/run", map[string]any{}).Want(403)
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT block_original_test CHECK(action<>'event.diagnose') NOT VALID`)
	f.c.Post(casePath+"/run", map[string]any{}).Want(503)
	if countRows(f, `SELECT count(*) FROM test_runs`) != 0 || countRows(f, `SELECT count(*) FROM events`) != 1 {
		t.Fatal("protected run proceeded without durable disclosure audit")
	}
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT block_original_test`)
	run := f.c.Post(casePath+"/run", map[string]any{}).Want(200).Str("id")
	for _, r := range []*testutil.Resp{reader.Get(casePath), reader.Get("/test-cases")} {
		r.Want(200)
		if bytes.Contains(r.Raw, []byte(`"value":"418"`)) || bytes.Contains(r.Raw, []byte(`"last_run"`)) {
			t.Fatal("legacy diagnostic escaped on a case view")
		}
	}
	if len(reader.Get(history+"&status=failed").Want(200).Items()) != 0 {
		t.Fatal("filtered history disclosed a protected outcome")
	}
	reader.Get(casePath + "?reveal=true").Want(403)
	reader.Get("/test-runs/" + run).Want(403)
	reader.Get(history + "&reveal=true").Want(403)
	if rows := f.c.Get(history + "&reveal=true").Want(200).Items(); len(rows) != 1 || rows[0]["id"] != run {
		t.Fatal("authorized history missing")
	}
	f.c.Get("/test-runs/" + run).Want(200)
	if !bytes.Contains(f.c.Get(casePath+"?reveal=true").Want(200).Raw, []byte(`"value":"418"`)) {
		t.Fatal("audited legacy assertion lost")
	}
}

func TestBoundApprovalFreshLocalTargets(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	admin := invite(t, f.env, f.c, "local-reviewer@example.org", "admin")
	token := f.c.Post("/tokens", map[string]any{"name": "suite runner", "approval_required": true, "scopes": []string{"tests:write"}}).Want(201)
	ep, _ := f.endpoint(nil)
	mock := f.c.Post("/mocks", map[string]string{"name": "reviewed mock"}).Want(201).Str("id")
	rule := f.c.Post("/mocks/"+mock+"/rules", map[string]any{"method": "POST", "path": "/", "responses": []map[string]any{{"status": 200}}}).Want(201).Str("id")
	body := api.TestSuiteInput{}
	for _, target := range []api.TestTarget{{Type: "endpoint", ID: ep}, {Type: "mock", ID: mock}} {
		tc := f.c.Post("/test-cases", map[string]any{"name": "check status", "target": target, "request": map[string]string{"method": "POST"}, "assertions": []api.Assertion{{Type: "status", Value: "202"}}}).Want(201)
		body.TestCaseIDs = append(body.TestCaseIDs, tc.Str("id"))
	}
	if f.c.Post("/test-runs", body).Want(200).Map()["failed"] != float64(2) {
		t.Fatal("failed to warm both configuration caches")
	}
	// Simulate commits on a second replica before its invalidation arrives.
	sqlExec(f, `UPDATE endpoints SET response_status=202 WHERE id=$1`, ep)
	sqlExec(f, `UPDATE mock_rules SET responses='[{"status":202}]',updated_at=now() WHERE id=$1`, rule)
	actor := f.c.WithToken(token.Str("secret"))
	actor.Headers = map[string]string{"X-WrongEndpoint-Approval": authorizeAction(t, admin, "token", token.Str("id"), "run-test-suite", "/test-runs", body, 2)}
	if actor.Post("/test-runs", body).Want(200).Map()["passed"] != float64(2) {
		t.Fatal("approved local dispatch used a stale configuration")
	}
}

func TestBoundApprovalDuringDestinationRead(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	admin := invite(t, f.env, f.c, "dispatch-reviewer@example.org", "admin")
	token := f.c.Post("/tokens", map[string]any{"name": "approved runner", "approval_required": true, "scopes": []string{"tests:write"}}).Want(201)
	receiver := newSink(t)
	dest := f.destination("approved", receiver.URL, map[string]any{"auth": map[string]string{"type": "bearer", "token": "approved-fixture-token"}})
	tc := f.c.Post("/test-cases", map[string]any{"name": "check target", "target": api.TestTarget{Type: "destination", ID: dest}, "request": map[string]string{"method": "POST"}, "assertions": []api.Assertion{{Type: "status", Value: "2xx"}}}).Want(201)
	body := api.TestSuiteInput{TestCaseIDs: []string{tc.Str("id")}}
	actor := f.c.WithToken(token.Str("secret"))
	actor.Headers = map[string]string{"X-WrongEndpoint-Approval": authorizeAction(t, admin, "token", token.Str("id"), "run-test-suite", "/test-runs", body, 1)}
	ctx := t.Context()
	tx, err := f.env.App.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// Hold one of the relations read when preparing the outbound request.
	// A waiting reader proves the current case has passed its entry check.
	if _, err = tx.Exec(ctx, "LOCK TABLE destination_state IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	done := make(chan *testutil.Resp, 1)
	go func() { done <- actor.Post("/test-runs", body) }()
	deadline := time.Now().Add(8 * time.Second)
	for countRows(f, `SELECT count(*) FROM pg_locks WHERE database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND relation='destination_state'::regclass AND mode='AccessShareLock' AND NOT granted`) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("approved dispatch did not reach its destination read")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err = tx.Exec(ctx, `UPDATE destinations SET auth_type='none', auth_hint='', auth_ciphertext=NULL WHERE id=$1`, dest); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	(<-done).Want(403)
	if receiver.Count() != 0 || countRows(f, "SELECT count(*) FROM test_runs") != 0 {
		t.Fatal("a credential change during request preparation escaped the dispatch check")
	}
}
