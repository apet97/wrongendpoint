package auth

import (
	"strings"
	"testing"

	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestPassword(t *testing.T) {
	h, err := HashPassword("correct horse battery")
	if err != nil || !strings.HasPrefix(h, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Fatalf("hash: %s %v", h, err)
	}
	if !VerifyPassword(h, "correct horse battery") || VerifyPassword(h, "correct horse batterx") {
		t.Fatal("verification is wrong")
	}
	h2, _ := HashPassword("correct horse battery")
	if h == h2 {
		t.Fatal("salts must differ")
	}
	for _, bad := range []string{"", "plain", "$argon2id$v=19$m=99999999,t=2,p=1$AAAA$AAAA", "$argon2i$v=19$m=1,t=1,p=1$AAAA$AAAA"} {
		if VerifyPassword(bad, "anything") {
			t.Errorf("%q verified", bad)
		}
	}
	if ValidatePassword("short") == nil || ValidatePassword(strings.Repeat("a", 300)) == nil || ValidatePassword("long enough pw") != nil {
		t.Fatal("password policy")
	}
}

func TestPermissions(t *testing.T) {
	if !RoleAtLeast(api.RoleOwner, api.RoleAdmin) || RoleAtLeast(api.RoleViewer, api.RoleMember) || RoleAtLeast("root", api.RoleViewer) || RoleAtLeast("", api.RoleViewer) {
		t.Fatal("role ordering")
	}
	write := Permission{Role: api.RoleMember, Scope: "endpoints:write"}
	user := &Principal{Kind: "user", WorkspaceID: "ws", Role: api.RoleMember}
	viewer := &Principal{Kind: "user", WorkspaceID: "ws", Role: api.RoleViewer}
	scoped := &Principal{Kind: "token", WorkspaceID: "ws", Role: api.RoleAdmin, Scopes: []string{"endpoints:read"}}
	wild := &Principal{Kind: "token", WorkspaceID: "ws", Role: api.RoleMember, Scopes: []string{"*"}}
	demoted := &Principal{Kind: "token", WorkspaceID: "ws", Role: api.RoleViewer, Scopes: []string{"*"}}
	noWs := &Principal{Kind: "user", Role: api.RoleOwner}
	for name, c := range map[string]struct {
		p    *Principal
		want bool
	}{"member": {user, true}, "viewer": {viewer, false}, "token without scope": {scoped, false}, "wildcard token": {wild, true},
		"token of demoted user": {demoted, false}, "no workspace": {noWs, false}} {
		if c.p.Allows(write) != c.want {
			t.Errorf("%s: want %v", name, c.want)
		}
	}
	if !user.Allows(Permission{Account: true}) || wild.Allows(Permission{Account: true}) {
		t.Fatal("account operations are for user sessions only")
	}
	for _, s := range AllScopes {
		if !ValidScope(s) {
			t.Errorf("%s invalid", s)
		}
	}
	if ValidScope("root") || !ValidScope("*") {
		t.Fatal("scope validation")
	}
}

func TestPrincipalRejectsUnknownAuthority(t *testing.T) {
	for _, p := range []*Principal{nil, {}, {Kind: "unknown", WorkspaceID: "w", Role: "owner", Scopes: Grants{"*"}}} {
		if p.HasScope("events:read") || p.Allows(Permission{Role: "viewer"}) || p.Allows(Permission{Account: true}) {
			t.Fatal("unknown principal authorized")
		}
	}
	p := Principal{Kind: TokenPrincipal, WorkspaceID: "w", Role: "owner", Scopes: Grants{"*"}}
	if p.HasScope("made-up:grant") || p.Allows(Permission{Role: "unknown"}) {
		t.Fatal("unknown permission authorized")
	}
}
