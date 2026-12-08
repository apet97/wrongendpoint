package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/internal/testutil/oidcfixture"
)

func TestOIDCEgressRejectsDiscoveredPeer(t *testing.T) {
	other := newSink(t)
	issuer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		issuerURL := "http://" + r.Host
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": issuerURL, "authorization_endpoint": issuerURL + "/authorize",
			"token_endpoint": other.URL + "/token", "jwks_uri": other.URL + "/keys",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	}))
	issuer.Start()
	defer issuer.Close()
	f := newFixture(t, testutil.Options{Config: func(c *config.Config) {
		c.OIDC = config.OIDCConfig{Issuer: issuer.URL, ClientID: "fixture", ClientSecret: "fixture"}
	}})
	if code := f.env.NewClient().Post("/auth/oidc/start", nil).Want(503).Code(); code != "oidc_unavailable" {
		t.Fatalf("discovered origin returned %s", code)
	}
	if other.Count() != 0 {
		t.Fatal("unapproved identity provider received traffic")
	}
}

func TestOIDCEgressHardDenyOverridesIssuerAllowance(t *testing.T) {
	issuer, err := oidcfixture.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer issuer.Close()
	loopback := netip.MustParsePrefix("127.0.0.0/8")
	f := newFixture(t, testutil.Options{Config: func(c *config.Config) {
		c.Outbound.DenyCIDRs = []netip.Prefix{loopback}
		c.OIDC = config.OIDCConfig{Issuer: issuer.URL, ClientID: "fixture-client", ClientSecret: "fixture-secret", AllowCIDRs: []netip.Prefix{loopback}}
	}})
	f.env.NewClient().Post("/auth/oidc/start", nil).Want(503)
	discovery, tokens, keys := issuer.Calls()
	if discovery+tokens+keys != 0 {
		t.Fatalf("denied issuer received %d connections", discovery+tokens+keys)
	}
}

func TestOIDCEgressApprovedIssuerRefreshesPublishedKeys(t *testing.T) {
	proxy := newSink(t)
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")
	f, issuer := oidcEnv(t, false)
	first := f.env.NewClient()
	first.Post("/auth/oidc/complete", approveOIDC(t, first)).Want(200)
	issuer.Set(oidcfixture.Options{Algorithm: "ES256", PublishedKey: true})
	second := f.env.NewClient()
	second.Post("/auth/oidc/complete", approveOIDC(t, second)).Want(200)
	discovery, tokens, keys := issuer.Calls()
	if discovery != 1 || tokens != 2 || keys != 2 || proxy.Count() != 0 {
		t.Fatalf("OIDC discovery=%d token sends=%d JWKS queries=%d proxy=%d", discovery, tokens, keys, proxy.Count())
	}
}

func oidcEnv(t *testing.T, signup bool) (*fixture, *oidcfixture.Issuer) {
	t.Helper()
	issuer, e := oidcfixture.Start()
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(issuer.Close)
	f := newFixture(t, testutil.Options{Config: func(c *config.Config) {
		c.Registration = "open"
		c.OIDC = config.OIDCConfig{Issuer: issuer.URL, ClientID: "fixture-client", ClientSecret: "fixture-secret", AllowSignup: signup}
	}})
	issuer.SetRedirect(f.env.BaseURL + "/oidc/callback")
	return f, issuer
}
func approveOIDC(t *testing.T, c *testutil.Client) map[string]string {
	t.Helper()
	r := c.Post("/auth/oidc/start", nil).Want(200)
	to, e := url.Parse(r.Str("authorization_url"))
	if e != nil {
		t.Fatal(e)
	}
	q := to.Query()
	if q.Get("code_challenge_method") != "S256" || len(q.Get("code_challenge")) < 40 || q.Get("state") == "" || q.Get("nonce") == "" {
		t.Fatal("incomplete authorization parameters")
	}
	resp, e := c.HTTP.Get(to.String())
	if e != nil {
		t.Fatal(e)
	}
	resp.Body.Close()
	if resp.StatusCode != 302 {
		t.Fatalf("issuer returned %d", resp.StatusCode)
	}
	callback, e := resp.Location()
	if e != nil {
		t.Fatal(e)
	}
	return map[string]string{"state": callback.Query().Get("state"), "code": callback.Query().Get("code")}
}
func TestOIDCLinksVerifiedEmailAndRequiresInvitation(t *testing.T) {
	f, issuer := oidcEnv(t, true)
	anon := f.env.NewClient()
	first := approveOIDC(t, anon)
	wrong := f.env.NewClient()
	wrong.Post("/auth/oidc/complete", first).Want(401)
	bad := map[string]string{"code": first["code"], "state": "wrong"}
	anon.Post("/auth/oidc/complete", bad).Want(401)
	user := anon.Post("/auth/oidc/complete", first).Want(200).Map()
	owner := f.c.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"]
	if user["user"].(map[string]any)["id"] != owner {
		t.Fatal("did not link to existing verified email")
	}
	anon.Post("/auth/oidc/complete", first).Want(401)
	issuer.Set(oidcfixture.Options{Email: "jit@example.org", Subject: "new-identity", Algorithm: "ES256"})
	jit := f.env.NewClient()
	me := jit.Post("/auth/oidc/complete", approveOIDC(t, jit)).Want(200).Map()
	if len(me["workspaces"].([]any)) != 0 || me["user"].(map[string]any)["is_instance_admin"] != false {
		t.Fatal("just-in-time account received uninvited access")
	}
	jit.Post("/workspaces", map[string]string{"name": "not invited"}).Want(403)
	inv := f.c.Post("/workspace/invitations", map[string]string{"email": "jit@example.org", "role": "viewer"}).Want(201).Str("token")
	jit.Post("/invitations/"+inv+"/accept", nil).Want(200)
	jit.Workspace = f.c.Workspace
	if role := jit.Get("/workspace").Want(200).Str("role"); role != "viewer" {
		t.Fatal("invitation role:", role)
	}
	issuer.Set(oidcfixture.Options{Email: "owner@example.com", Subject: "different-subject"})
	other := f.env.NewClient()
	other.Post("/auth/oidc/complete", approveOIDC(t, other)).Want(403)
	_, codes := enrollFixture(t, f.c)
	issuer.Set(oidcfixture.Options{})
	fresh := f.env.NewClient()
	r := fresh.Post("/auth/oidc/complete", approveOIDC(t, fresh)).Want(401)
	if r.Str("code") != "mfa_challenge_required" {
		t.Fatal("OIDC bypassed local MFA")
	}
	fresh.Get("/auth/me").Want(401)
	fresh.Post("/auth/mfa/complete", map[string]any{"challenge": r.Str("challenge"), "code": codes[0]}).Want(200)
	expired := f.env.NewClient()
	params := approveOIDC(t, expired)
	if _, err := f.env.App.Pool.Exec(context.Background(), `update oidc_logins set expires_at=now()-interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	expired.Post("/auth/oidc/complete", params).Want(401)
	expired.Get("/auth/me").Want(401)
}
func TestOIDCRejectsUnverifiedIdentities(t *testing.T) {
	for name, o := range map[string]oidcfixture.Options{"issuer": {Issuer: "https://other.invalid"}, "audience": {Audience: "other-client"}, "expiry": {Expired: true}, "nonce": {Nonce: "stale-nonce"}, "unverified-email": {Unverified: true}, "algorithm": {Algorithm: "HS256"}, "invalid-signature": {Algorithm: "ES256", OtherKey: true}, "signup-off": {Subject: "new-subject", Email: "unknown@example.org"}} {
		t.Run(name, func(t *testing.T) {
			f, issuer := oidcEnv(t, false)
			issuer.Set(o)
			c := f.env.NewClient()
			status := 401
			if name == "signup-off" {
				status = 403
			}
			c.Post("/auth/oidc/complete", approveOIDC(t, c)).Want(status)
			c.Get("/auth/me").Want(401)
			var users, links int
			if e := f.env.App.Pool.QueryRow(context.Background(), `select (select count(*) from users),(select count(*) from oidc_identities)`).Scan(&users, &links); e != nil || users != 1 || links != 0 {
				t.Fatal("rejected assertion changed accounts", users, links, e)
			}
		})
	}
}
