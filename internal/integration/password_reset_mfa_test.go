package integration

import (
	"context"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"net/url"
	"testing"
)

func TestResetPreservesMFAAndRequiresRecentAdministrator(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	member := invite(t, f.env, f.c, "mfa-reset-target@example.org", "member")
	_, codes := enrollFixture(t, member)
	anon := f.env.NewClient()
	credentials := map[string]string{"email": "mfa-reset-target@example.org", "password": "another long password"}
	old := anon.Post("/auth/login", credentials).Want(401).Str("challenge")
	path := "/admin/password-reset-links"
	input := map[string]string{"email": credentials["email"]}
	link, e := url.Parse(f.c.Post(path, input).Want(201).Str("url"))
	if e != nil {
		t.Fatal(e)
	}
	credentials["password"] = "changed password for MFA member"
	anon.Post("/auth/reset-password", map[string]string{"token": link.Fragment, "password": credentials["password"]}).Want(204)
	anon.Post("/auth/mfa/complete", map[string]any{"challenge": old, "code": codes[0]}).Want(401)
	newChallenge := anon.Post("/auth/login", credentials).Want(401).Str("challenge")
	anon.Post("/auth/mfa/complete", map[string]any{"challenge": newChallenge, "code": codes[0]}).Want(200)
	if _, e = f.env.App.Pool.Exec(context.Background(), `update sessions set created_at=now()-interval '11 minutes' where user_id=(select id from users where is_instance_admin)`); e != nil {
		t.Fatal(e)
	}
	if code := f.c.Post(path, input).Want(403).Str("code"); code != "fresh_session_required" {
		t.Fatal(code)
	}
}
