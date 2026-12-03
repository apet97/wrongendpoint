package integration

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/wrongendpoint/wrongendpoint/internal/testutil"
)

// invite creates an invitation and registers a new user with it.
func invite(t testing.TB, env *testutil.Env, owner *testutil.Client, email, role string) *testutil.Client {
	t.Helper()
	inv := owner.Post("/workspace/invitations", map[string]any{"email": email, "role": role}).Want(201).Map()
	c := env.NewClient()
	c.Get("/invitations/" + inv["token"].(string)).Want(200)
	c.Post("/auth/register", map[string]any{"email": email, "name": role, "password": "another long password", "invitation_token": inv["token"]}).Want(200)
	c.Workspace = owner.Workspace
	return c
}

func TestSetupLoginAndSessions(t *testing.T) {
	env := testutil.Start(t, testutil.Options{})
	anon := env.NewClient()
	if inst := anon.Get("/instance").Want(200).Map(); inst["setup_required"] != true {
		t.Fatalf("fresh instance must require setup: %v", inst)
	}
	anon.Get("/auth/me").Want(401)
	bad := map[string]any{"setup_token": "wrong", "email": "a@example.com", "name": "A", "password": "correct horse battery"}
	anon.Post("/auth/setup", bad).Want(403)
	bad["setup_token"], bad["password"] = env.Cfg.SetupToken, "short"
	anon.Post("/auth/setup", bad).Want(422)

	owner := env.Setup()
	if inst := anon.Get("/instance").Want(200).Map(); inst["setup_required"] != false {
		t.Fatal("setup must be closed after the first account")
	}
	// Setup cannot be repeated, even with the right token.
	again := env.NewClient()
	if code := again.Post("/auth/setup", map[string]any{"setup_token": env.Cfg.SetupToken, "email": "evil@example.com", "name": "E", "password": "correct horse battery"}).Want(409).Code(); code != "already_set_up" {
		t.Fatalf("second setup: %s", code)
	}
	// Registration without an invitation is closed in invite mode.
	again.Post("/auth/register", map[string]any{"email": "x@example.com", "name": "X", "password": "correct horse battery"}).Want(403)

	// Wrong password and unknown user are indistinguishable.
	c := env.NewClient()
	r1 := c.Post("/auth/login", map[string]any{"email": "owner@example.com", "password": "wrong password!"}).Want(401)
	r2 := c.Post("/auth/login", map[string]any{"email": "nobody@example.com", "password": "wrong password!"}).Want(401)
	if r1.Code() != "invalid_credentials" || r2.Code() != r1.Code() || r1.Str("detail") != r2.Str("detail") {
		t.Fatal("login errors must not reveal whether the account exists")
	}
	login := c.Post("/auth/login", map[string]any{"email": "OWNER@example.com", "password": "correct horse battery"}).Want(200)
	cookie := login.Header.Get("Set-Cookie")
	if !strings.Contains(cookie, "HttpOnly") || !strings.Contains(cookie, "SameSite=Lax") || !strings.Contains(cookie, "Path=/") {
		t.Fatalf("session cookie attributes: %s", cookie)
	}
	c.Workspace = owner.Workspace
	sessions := c.Get("/auth/sessions").Want(200).List()
	if len(sessions) != 2 {
		t.Fatalf("want 2 sessions, got %d", len(sessions))
	}
	// Changing the password signs out the other session.
	c.Patch("/auth/me", map[string]any{"current_password": "nope nope nope", "new_password": "a brand new password"}).Want(403)
	c.Patch("/auth/me", map[string]any{"current_password": "correct horse battery", "new_password": "a brand new password"}).Want(200)
	owner.Get("/auth/me").Want(401)
	c.Get("/auth/me").Want(200)
	c.Post("/auth/logout", nil).Want(204)
	c.Get("/auth/me").Want(401)

	// Workspace operations need the workspace header; a foreign or unknown workspace is "not found".
	c.Post("/auth/login", map[string]any{"email": "owner@example.com", "password": "a brand new password"}).Want(200)
	c.Workspace = ""
	if code := c.Get("/endpoints").Want(400).Code(); code != "workspace_required" {
		t.Fatalf("missing workspace: %s", code)
	}
	c.Workspace = "01900000-0000-7000-8000-000000000000"
	c.Get("/endpoints").Want(404)
}

func TestRolesTokensAndAudit(t *testing.T) {
	env := testutil.Start(t, testutil.Options{})
	owner := env.Setup()
	admin := invite(t, env, owner, "admin@example.com", "admin")
	member := invite(t, env, owner, "member@example.com", "member")
	viewer := invite(t, env, owner, "viewer@example.com", "viewer")

	// Viewer: read only.
	viewer.Get("/endpoints").Want(200)
	if code := viewer.Post("/endpoints", map[string]any{"name": "x"}).Want(403).Code(); code != "insufficient_role" {
		t.Fatalf("viewer write: %s", code)
	}
	viewer.Get("/audit-log").Want(403)
	viewer.Get("/workspace/invitations").Want(403)
	// Member: can build, cannot administer.
	ep := member.Post("/endpoints", map[string]any{"name": "member endpoint"}).Want(201).Str("id")
	member.Delete("/endpoints/" + ep).Want(403)
	member.Post("/workspace/invitations", map[string]any{"email": "z@example.com", "role": "viewer"}).Want(403)
	member.Patch("/workspace", map[string]any{"name": "Hacked"}).Want(403)
	member.Get("/export").Want(403)
	// Admin: can administer but not touch owners, promote to admin, or raise quotas.
	admin.Delete("/endpoints/" + ep).Want(204)
	members := admin.Get("/workspace/members").Want(200).List()
	idOf := map[string]string{}
	for _, m := range members {
		idOf[m["role"].(string)] = m["user_id"].(string)
	}
	admin.Patch("/workspace/members/"+idOf["owner"], map[string]any{"role": "viewer"}).Want(403)
	admin.Patch("/workspace/members/"+idOf["member"], map[string]any{"role": "admin"}).Want(403)
	admin.Patch("/workspace/members/"+idOf["viewer"], map[string]any{"role": "member"}).Want(204)
	admin.Post("/workspace/invitations", map[string]any{"email": "a2@example.com", "role": "admin"}).Want(403)
	admin.Patch("/workspace", map[string]any{"max_events": 999999999}).Want(403)
	admin.Patch("/workspace", map[string]any{"retention_days": 7}).Want(200)
	admin.Delete("/workspace?confirm=Acme").Want(403)
	// Owner: the last owner cannot be demoted or removed.
	if code := owner.Patch("/workspace/members/"+idOf["owner"], map[string]any{"role": "admin"}).Want(409).Code(); code != "last_owner" {
		t.Fatalf("last owner: %s", code)
	}
	owner.Delete("/workspace/members/" + idOf["owner"]).Want(409)
	owner.Patch("/workspace/members/"+idOf["member"], map[string]any{"role": "admin"}).Want(204)
	owner.Patch("/workspace/members/"+idOf["member"], map[string]any{"role": "member"}).Want(204)

	// Tokens: scopes limit the token; the role of its owner limits it further.
	tok := member.Post("/tokens", map[string]any{"name": "ci", "scopes": []string{"endpoints:read", "endpoints:write"}}).Want(201).Map()
	secret := tok["secret"].(string)
	if !strings.HasPrefix(secret, "we_") || tok["prefix"] == secret {
		t.Fatalf("token: %v", tok)
	}
	api := owner.WithToken(secret)
	api.Get("/endpoints").Want(200)
	created := api.Post("/endpoints", map[string]any{"name": "from token"}).Want(201).Str("id")
	if code := api.Get("/events").Want(403).Code(); code != "insufficient_scope" {
		t.Fatalf("missing scope: %s", code)
	}
	api.Delete("/endpoints/" + created).Want(403) // needs admin role; the token owner is a member
	api.Get("/auth/me").Want(403)                 // account operations need a session
	api.Post("/tokens", map[string]any{"name": "x", "scopes": []string{"*"}}).Want(403)
	// The secret is never returned again.
	for _, tk := range member.Get("/tokens").Want(200).List() {
		if _, has := tk["secret"]; has {
			t.Fatal("token secret returned by list")
		}
	}
	// Members see their own tokens only; admins see all.
	if n := len(viewer.Get("/tokens").Want(200).List()); n != 0 {
		t.Fatalf("another member's tokens are visible: %d", n)
	}
	if n := len(admin.Get("/tokens").Want(200).List()); n != 1 {
		t.Fatalf("admin must see all tokens: %d", n)
	}
	viewer.Delete("/tokens/" + tok["id"].(string)).Want(404)
	// Rotation invalidates the old secret immediately.
	rotated := member.Post("/tokens/"+tok["id"].(string)+"/rotate", nil).Want(200).Str("secret")
	api.Get("/endpoints").Want(401)
	api2 := owner.WithToken(rotated)
	api2.Get("/endpoints").Want(200)
	// Demoting the owner of the token shrinks what the token can do.
	owner.Patch("/workspace/members/"+idOf["member"], map[string]any{"role": "viewer"}).Want(204)
	api2.Get("/endpoints").Want(200)
	api2.Post("/endpoints", map[string]any{"name": "nope"}).Want(403)
	// Removing the member kills the token.
	owner.Delete("/workspace/members/" + idOf["member"]).Want(204)
	api2.Get("/endpoints").Want(401)
	member.Get("/endpoints").Want(404) // no longer a member: the workspace does not exist for them
	// Invalid tokens.
	owner.WithToken("we_not_a_real_token").Get("/endpoints").Want(401)
	owner.WithToken("garbage").Get("/endpoints").Want(401)
	// A token cannot be pointed at another workspace.
	wild := owner.Post("/tokens", map[string]any{"name": "wild", "scopes": []string{"*"}, "expires_in_days": 1}).Want(201).Str("secret")
	other := owner.WithToken(wild)
	other.Workspace = "01900000-0000-7000-8000-000000000000"
	other.Get("/endpoints").Want(403)
	owner.Post("/tokens", map[string]any{"name": "bad", "scopes": []string{"root"}}).Want(422)

	// Audit log records the administrative history with actors.
	entries := owner.Get("/audit-log?limit=200").Want(200).Items()
	seen := map[string]bool{}
	for _, e := range entries {
		seen[e["action"].(string)] = true
		if e["actor_label"] == "" || e["request_id"] == "" {
			t.Errorf("audit entry without actor or request id: %v", e)
		}
	}
	for _, want := range []string{"workspace.create", "invitation.create", "invitation.accept", "member.update", "member.remove", "token.create", "token.rotate", "endpoint.create", "endpoint.delete", "workspace.update"} {
		if !seen[want] {
			t.Errorf("audit log lacks %s (have %v)", want, seen)
		}
	}
	if n := len(owner.Get("/audit-log?action=token.").Want(200).Items()); n < 3 {
		t.Errorf("audit filter by action prefix: %d", n)
	}
}

func TestSingleUserMode(t *testing.T) {
	env := testutil.Start(t, testutil.Options{Config: func(c *testutilConfig) { c.SingleUser, c.Registration = true, "closed" }})
	owner := env.Setup()
	if inst := owner.Get("/instance").Want(200).Map(); inst["single_user"] != true || inst["registration"] != "closed" {
		t.Fatalf("instance: %v", inst)
	}
	owner.Post("/workspace/invitations", map[string]any{"email": "x@example.com", "role": "member"}).Want(403)
	env.NewClient().Post("/auth/register", map[string]any{"email": "x@example.com", "name": "X", "password": "correct horse battery"}).Want(403)
	// The single user is an instance administrator: they can create more workspaces and set quotas.
	owner.Post("/workspaces", map[string]any{"name": "Second"}).Want(201)
	owner.Patch("/workspace", map[string]any{"max_events": 5000}).Want(200)
}

// Cookie-authenticated state changes from another origin are refused; token requests and
// same-origin requests are not affected.
func TestCrossOriginProtection(t *testing.T) {
	env := testutil.Start(t, testutil.Options{})
	owner := env.Setup()
	post := func(headers map[string]string) int {
		c := *owner
		c.Headers = headers
		req, _ := http.NewRequest("POST", env.BaseURL+"/api/v1/endpoints", strings.NewReader(`{"name":"csrf"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-WrongEndpoint-Workspace", owner.Workspace)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := owner.HTTP.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body) //nolint:errcheck
		return resp.StatusCode
	}
	if s := post(map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}); s != 403 {
		t.Fatalf("cross-site POST with cookie: %d", s)
	}
	if s := post(map[string]string{"Origin": "https://evil.example"}); s != 403 {
		t.Fatalf("foreign Origin with cookie: %d", s)
	}
	if s := post(map[string]string{"Sec-Fetch-Site": "same-origin"}); s != 201 {
		t.Fatalf("same-origin POST: %d", s)
	}
	if s := post(map[string]string{"Origin": env.BaseURL}); s != 201 {
		t.Fatalf("own Origin: %d", s)
	}
	// Simple requests cannot carry JSON without a preflight, and unknown fields are rejected.
	owner.Post("/endpoints", `{"name":"x","is_admin":true}`).Want(422)
	// Security headers on API and application responses.
	resp, _ := http.Get(env.BaseURL + "/api/v1/instance")
	resp.Body.Close()
	for _, h := range []string{"Content-Security-Policy", "X-Content-Type-Options", "X-Frame-Options", "Referrer-Policy", "X-Request-Id"} {
		if resp.Header.Get(h) == "" {
			t.Errorf("missing %s", h)
		}
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Error("API responses must not be cached")
	}
}

func TestIdempotencyKeys(t *testing.T) {
	env := testutil.Start(t, testutil.Options{})
	c := env.Setup()
	c.Headers = map[string]string{"Idempotency-Key": "key-1"}
	first := c.Post("/endpoints", map[string]any{"name": "once"}).Want(201)
	second := c.Post("/endpoints", map[string]any{"name": "once"}).Want(201)
	if first.Str("id") != second.Str("id") || second.Header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("the stored response must be replayed: %s vs %s", first.Str("id"), second.Str("id"))
	}
	if code := c.Post("/endpoints", map[string]any{"name": "different"}).Want(409).Code(); code != "idempotency_key_reused" {
		t.Fatalf("key reuse: %s", code)
	}
	c.Headers = nil
	if n := len(c.Get("/endpoints").Want(200).Items()); n != 1 {
		t.Fatalf("want exactly one endpoint, got %d", n)
	}
	// Validation failures are replayed too; they are deterministic.
	c.Headers = map[string]string{"Idempotency-Key": "key-2"}
	c.Post("/endpoints", map[string]any{"name": ""}).Want(422)
	c.Post("/endpoints", map[string]any{"name": ""}).Want(422)
}

func TestProjectsOrganizeResources(t *testing.T) {
	env := testutil.Start(t, testutil.Options{})
	c := env.Setup()
	p1 := c.Post("/projects", map[string]any{"name": "Billing"}).Want(201).Str("id")
	c.Post("/projects", map[string]any{"name": "Billing"}).Want(409)
	p2 := c.Post("/projects", map[string]any{"name": "Growth"}).Want(201).Str("id")
	c.Post("/endpoints", map[string]any{"name": "a", "project_id": p1}).Want(201)
	e2 := c.Post("/endpoints", map[string]any{"name": "b", "project_id": p2}).Want(201).Str("id")
	c.Post("/endpoints", map[string]any{"name": "c"}).Want(201)
	c.Post("/endpoints", map[string]any{"name": "bad", "project_id": "01900000-0000-7000-8000-000000000000"}).Want(422)
	if n := len(c.Get("/endpoints?project_id=" + p1).Want(200).Items()); n != 1 {
		t.Fatalf("project filter: %d", n)
	}
	c.Patch("/projects/"+p2, map[string]any{"name": "Growth team"}).Want(200)
	c.Delete("/projects/" + p2).Want(204)
	if e := c.Get("/endpoints/" + e2).Want(200).Map(); e["project_id"] != nil {
		t.Fatalf("deleting a project must unassign its resources: %v", e["project_id"])
	}
	if n := len(c.Get("/projects").Want(200).List()); n != 1 {
		t.Fatalf("projects: %d", n)
	}
}
