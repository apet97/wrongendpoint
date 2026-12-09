package auth

import (
	"slices"

	"github.com/apet97/wrongendpoint/pkg/api"
)

var AllScopes = []string{
	"diagnostics:original", "events:read", "events:write", "events:reveal", "events:share",
	"endpoints:read", "endpoints:write", "endpoint-secrets:sign",
	"destinations:read", "destinations:write", "destinations:verify", "auth-profiles:use", "effects:reconcile",
	"routes:read", "routes:write", "workflows:read", "workflows:manage", "workflows:run", "workflows:approve", "workflows:trigger-internal", "http-client:read", "http-client:write", "http-client:run",
	"deliveries:read", "deliveries:write", "receiver-results:reveal",
	"replays:write", "replays:release-original",
	"mocks:read", "mocks:write",
	"proxy:read", "proxy:manage", "proxy:forward", "proxy:mutate", "proxy:mirror", "proxy:raw",
	"tests:read", "tests:write", "contracts:read", "contracts:manage", "contracts:verify",
	"performance:read", "performance:manage", "performance:load",
	"workspace:read", "workspace:admin", "portable:review",
	"connectors:read", "connectors:manage", "connectors:invoke", "connectors:http", "connectors:postgres",
	"connectors:kafka", "connectors:nats", "connectors:mqtt", "connectors:amqp", "connectors:s3", "connectors:smtp",
	"connectors:slack", "connectors:pumble", "connectors:teams", "connectors:discord",
	"publishing:read", "publishing:admin", "publishing:send", "tunnels:read", "tunnels:admin", "tunnels:execute", "tunnels:mirror",
}

var ReadScopes = []string{"contracts:read", "performance:read", "proxy:read", "workflows:read", "connectors:read", "publishing:read", "tunnels:read", "events:read", "endpoints:read", "destinations:read", "routes:read", "deliveries:read", "mocks:read", "tests:read", "http-client:read", "workspace:read"}

func ValidScope(s string) bool { return s == "*" || slices.Contains(AllScopes, s) }

var roleRank = map[string]int{api.RoleViewer: 1, api.RoleMember: 2, api.RoleAdmin: 3, api.RoleOwner: 4}

func RoleAtLeast(role, min string) bool {
	return roleRank[min] > 0 && roleRank[role] >= roleRank[min]
}

func ValidRole(role string) bool { return roleRank[role] > 0 }

type Permission struct {
	Capability    string
	Principal     PrincipalKind
	InstanceAdmin bool
	Public        bool
	Account       bool
	Role          string
	Scope         string
}

type PrincipalKind string

const (
	UserPrincipal  PrincipalKind = "user"
	TokenPrincipal PrincipalKind = "token"
)

type Grants []string

type Principal struct {
	ApprovalRequired bool
	IsInstanceAdmin  bool
	MFAVerified      bool
	Kind             PrincipalKind
	UserID           string
	Email            string
	Name             string
	SessionID        string
	TokenID          string
	TokenName        string
	WorkspaceID      string
	Role             string
	Scopes           Grants
	IsDemo           bool
}

func (p *Principal) Label() string {
	if p.Kind == "token" {
		return "token " + p.TokenName
	}
	return p.Email
}

func (p *Principal) ActorID() string {
	if p.Kind == "token" {
		return p.TokenID
	}
	return p.UserID
}

func (p *Principal) HasScope(scope string) bool {
	if p == nil || !ValidScope(scope) {
		return false
	}
	if p.Kind != TokenPrincipal {
		return p.Kind == UserPrincipal
	}
	return slices.Contains(p.Scopes, "*") || slices.Contains(p.Scopes, scope)
}

func (p *Principal) Allows(perm Permission) bool {
	if perm.Capability != "" {
		return false
	}
	if perm.Public {
		return true
	}
	if p == nil || (p.Kind != UserPrincipal && p.Kind != TokenPrincipal) {
		return false
	}
	if perm.Principal != "" && p.Kind != perm.Principal {
		return false
	}
	if perm.Account {
		return p.Kind == "user" && (!perm.InstanceAdmin || p.IsInstanceAdmin)
	}
	if p.WorkspaceID == "" || !RoleAtLeast(p.Role, perm.Role) {
		return false
	}
	return perm.Scope == "" || p.HasScope(perm.Scope)
}
