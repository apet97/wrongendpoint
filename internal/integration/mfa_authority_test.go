package integration

import (
	"context"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"testing"
)

func TestMFAResetRespectsAccountAuthority(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	admin := invite(t, f.env, f.c, "mfa-admin@example.org", "admin")
	member := invite(t, f.env, f.c, "reset-me@example.org", "member")
	owner := f.c.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"].(string)
	id := member.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"].(string)
	reset := "/workspace/members/" + id + "/reset-mfa"
	admin.Post(reset, nil).Want(403)
	enrollFixture(t, admin)
	enrollFixture(t, member)
	admin.Patch("/workspace", map[string]any{"require_mfa": true}).Want(403)
	admin.Post("/workspace/members/"+owner+"/reset-mfa", nil).Want(403)
	token := admin.Post("/tokens", map[string]any{"name": "not a factor", "scopes": []string{"*"}}).Want(201).Str("secret")
	admin.WithToken(token).Post(reset, nil).Want(403)
	ws := f.c.Post("/workspaces", map[string]any{"name": "private workspace"}).Want(201).Str("id")
	if _, err := f.env.App.Pool.Exec(context.Background(), `insert into memberships(workspace_id,user_id,role) values($1,$2,'owner')`, ws, id); err != nil {
		t.Fatal(err)
	}
	admin.Post(reset, nil).Want(403)
	if member.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["mfa_enabled"] != true {
		t.Fatal("another workspace lost its owner's authenticator")
	}
	member.Workspace = ws
	member.Delete("/workspace?confirm=private%20workspace").Want(204)
	admin.Post(reset, nil).Want(204)
	member.Get("/auth/me").Want(401)
	var n int
	if err := f.env.App.Pool.QueryRow(context.Background(), `select count(*) from audit_log where action='member.mfa_reset' and target_id=$1`, id).Scan(&n); err != nil || n != 1 {
		t.Fatal("reset audit", n, err)
	}
}
