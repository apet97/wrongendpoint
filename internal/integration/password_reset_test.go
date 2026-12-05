package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/testutil"
)

func TestPasswordResetOnlySetupAccountAndOnce(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	admin := invite(t, f.env, f.c, "workspace-admin@example.org", "admin")
	target := invite(t, f.env, f.c, "target@example.org", "member")
	token := target.Post("/tokens", map[string]any{"name": "old token", "scopes": []string{"events:read"}}).Want(201).Str("secret")
	path := "/admin/password-reset-links"
	admin.Post(path, map[string]string{"email": "owner@example.com"}).Want(403)
	admin.Get(path).Want(403)
	if strings.Contains(string(admin.Get("/me/permissions").Want(200).Raw), "create-password-reset-link") {
		t.Fatal("workspace admin was offered instance admin operation")
	}
	adminToken := f.c.Post("/tokens", map[string]any{"name": "root automation", "scopes": []string{"*"}}).Want(201).Str("secret")
	f.c.WithToken(adminToken).Post(path, map[string]string{"email": "target@example.org"}).Want(403)
	ctx := context.Background()
	issue := func() (string, string) {
		t.Helper()
		r := f.c.Post(path, map[string]string{"email": "target@example.org"}).Want(201)
		u, e := url.Parse(r.Str("url"))
		if e != nil || u.RawQuery != "" || u.Fragment == "" || u.Path != "/reset-password" {
			t.Fatal("reset secret must be a URL fragment")
		}
		var hash []byte
		var ttl time.Duration
		var secs float64
		if e = f.env.App.Pool.QueryRow(ctx, `select token_hash,extract(epoch from expires_at-created_at)::float8 from password_reset_links where id=$1`, r.Str("id")).Scan(&hash, &secs); e != nil {
			t.Fatal(e)
		}
		ttl = time.Duration(secs) * time.Second
		want := sha256.Sum256([]byte(u.Fragment))
		if !bytes.Equal(hash, want[:]) || ttl != time.Hour {
			t.Fatal("invalid link lifetime or hash")
		}
		return u.Fragment, r.Str("id")
	}
	use := func(c *testutil.Client, key string) *testutil.Resp {
		return c.Post("/auth/reset-password", map[string]string{"token": key, "password": "new password for fixture"})
	}
	anon := f.env.NewClient()
	old, _ := issue()
	key, id := issue()
	use(anon, old).Want(400)
	if strings.Contains(string(f.c.Get(path).Want(200).Raw), key) {
		t.Fatal("history exposed token")
	}
	ch := make(chan int, 2)
	for range 2 {
		go func() { ch <- use(anon, key).Status }()
	}
	statuses := []int{<-ch, <-ch}
	slices.Sort(statuses)
	if !slices.Equal(statuses, []int{204, 400}) {
		t.Fatal("expected only one redemption", statuses)
	}
	use(anon, key).Want(400)
	target.Get("/auth/me").Want(401)
	target.WithToken(token).Get("/events").Want(401)
	anon.Post("/auth/login", map[string]string{"email": "target@example.org", "password": "another long password"}).Want(401)
	anon.Post("/auth/login", map[string]string{"email": "target@example.org", "password": "new password for fixture"}).Want(200)
	rows := f.c.Get(path).Want(200).List()
	if len(rows) != 2 || rows[0]["id"] != id || rows[0]["used_at"] == nil || rows[0]["issued_by"] == nil || rows[0]["use_request_id"] == nil || rows[1]["revoked_at"] == nil {
		t.Fatal("missing issue, replacement or use audit")
	}
	key, id = issue()
	if _, e := f.env.App.Pool.Exec(ctx, `update password_reset_links set expires_at=now()-interval '1 second' where id=$1`, id); e != nil {
		t.Fatal(e)
	}
	use(anon, key).Want(400)
}
