package auth

import (
	"slices"

	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

// Scopes limit what an API token may do. A token's effective permissions are the
// intersection of its scopes and the current role of the user who owns it.
var AllScopes = []string{
	"events:read", "events:write", "events:reveal",
	"endpoints:read", "endpoints:write",
	"destinations:read", "destinations:write",
	"routes:read", "routes:write",
	"deliveries:read", "deliveries:write",
	"replays:write",
	"mocks:read", "mocks:write",
	"tests:read", "tests:write",
	"workspace:read", "workspace:admin",
}

// ReadScopes is the preset for read-only tokens.
var ReadScopes = []string{"events:read", "endpoints:read", "destinations:read", "routes:read", "deliveries:read", "mocks:read", "tests:read", "workspace:read"}

// ValidScope reports whether s is a known scope or the wildcard.
func ValidScope(s string) bool { return s == "*" || slices.Contains(AllScopes, s) }

var roleRank = map[string]int{api.RoleViewer: 1, api.RoleMember: 2, api.RoleAdmin: 3, api.RoleOwner: 4}

// RoleAtLeast reports whether role has at least the privileges of min.
func RoleAtLeast(role, min string) bool {
	return roleRank[role] > 0 && roleRank[role] >= roleRank[min]
}

// ValidRole reports whether role is a known role.
func ValidRole(role string) bool { return roleRank[role] > 0 }

// Permission is the requirement of one API operation.
type Permission struct {
	// Public operations need no authentication.
	Public bool
	// Account operations need an authenticated user session but no workspace.
	Account bool
	// Role is the minimum workspace role.
	Role string
	// Scope is the token scope that grants the operation.
	Scope string
}

// Principal is the authenticated caller of a request.
type Principal struct {
	Kind        string // user | token
	UserID      string
	Email       string
	Name        string
	SessionID   string
	TokenID     string
	TokenName   string
	WorkspaceID string
	Role        string
	Scopes      []string // nil for sessions (all scopes)
	IsDemo      bool
}

// Label is a short human-readable description for audit entries.
func (p *Principal) Label() string {
	if p.Kind == "token" {
		return "token " + p.TokenName
	}
	return p.Email
}

// ActorID returns the identifier recorded in audit entries.
func (p *Principal) ActorID() string {
	if p.Kind == "token" {
		return p.TokenID
	}
	return p.UserID
}

// HasScope reports whether the principal's credential carries a scope.
func (p *Principal) HasScope(scope string) bool {
	if p.Kind != "token" {
		return true
	}
	return slices.Contains(p.Scopes, "*") || slices.Contains(p.Scopes, scope)
}

// Allows reports whether the principal satisfies a workspace permission.
func (p *Principal) Allows(perm Permission) bool {
	if perm.Public {
		return true
	}
	if perm.Account {
		return p.Kind == "user"
	}
	if p.WorkspaceID == "" || !RoleAtLeast(p.Role, perm.Role) {
		return false
	}
	return perm.Scope == "" || p.HasScope(perm.Scope)
}
