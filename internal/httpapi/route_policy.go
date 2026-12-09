package httpapi

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/outbound"
)

// RoutePolicy binds each raw handler to a caller and an allowed action.
// Huma operations and the stream enforce their resource grants inside the API handler.
type RoutePolicy struct {
	Origin, Credentials, Caller, Action, Cache, Response, Log string
}

func appPolicy(action string) RoutePolicy {
	cache := "no-store"
	if action == "spa" {
		cache = "static-assets-only"
	}
	return RoutePolicy{Origin: "app", Credentials: "platform", Caller: "application", Action: action, Cache: cache, Response: "trusted", Log: "route-only"}
}

func publicPolicy(action string) RoutePolicy {
	return RoutePolicy{"data", "strip", "public", action, "no-store", "sandbox", "route-only"}
}

var proxyPolicy = RoutePolicy{"data", "authenticate-strip", "bearer", "proxy", "no-store", "sandbox", "route-only"}

var probePolicy = RoutePolicy{"any", "strip", "public", "probe", "no-store", "status", "route-only"}
var closedPolicy = RoutePolicy{"data", "strip", "internal-return", "deny", "no-store", "sandbox", "route-only"}
var returnPolicy = RoutePolicy{"data", "strip", "internal-return", "self-return", "no-store", "sandbox", "route-only"}

func (p RoutePolicy) valid() bool {
	switch p.Action {
	case "api", "guide", "metrics", "spa":
		return p == appPolicy(p.Action)
	case "capture", "mock", "demo-sink", "heartbeat", "status-page":
		return p == publicPolicy(p.Action)
	}
	return p == proxyPolicy || p == probePolicy || p == closedPolicy || p == returnPolicy
}

type registeredRoute struct {
	http.Handler
	policy RoutePolicy
}

// RouteMux requires the policy at the same registration site as the handler.
type RouteMux struct{ mux http.ServeMux }

func (m *RouteMux) Handle(pattern string, p RoutePolicy, h http.Handler) {
	// Bind data routes for all verbs. A method-specific miss would otherwise
	// select the SPA on shared origins. The data handler owns method checks.
	if !p.valid() || h == nil || (p.Origin == "data" && !strings.HasPrefix(pattern, "/")) {
		panic("missing or unsupported HTTP route policy for " + pattern)
	}
	// A ServeMux pattern may have a method and host before its path.
	if i := strings.IndexByte(pattern, '/'); i >= 0 {
		path, _ := url.PathUnescape(pattern[i:])
		if internalPath(path) && p != closedPolicy && (p != returnPolicy || path != config.SelfReturnPath+"{endpoint}") {
			panic("reserved internal route: " + pattern)
		}
	}
	if p == probePolicy && pattern != "GET /healthz" && pattern != "GET /readyz" {
		panic("unknown probe route: " + pattern)
	}
	m.mux.Handle(pattern, &registeredRoute{h, p})
}

func internalPath(path string) bool {
	return path == "/internal" || strings.HasPrefix(path, "/internal/")
}

func (m *RouteMux) resolve(r *http.Request) (*registeredRoute, string) {
	h, pattern := m.mux.Handler(r)
	route, ok := h.(*registeredRoute)
	if !ok || (internalPath(r.URL.Path) && route.policy != closedPolicy && route.policy != returnPolicy) {
		// A wildcard or host-specific extension must never reopen the reserved namespace.
		// Mux-generated canonicalization redirects can echo capability paths and queries.
		return nil, ""
	}
	if r.URL.RawPath != "" {
		// A slash escaped inside a segment must not change which policy applies.
		decoded, u := *r, *r.URL
		u.RawPath = ""
		decoded.URL = &u
		other, _ := m.mux.Handler(&decoded)
		if other != route {
			return nil, ""
		}
	}
	return route, pattern
}

func (p RoutePolicy) allowsHost(cfg *config.Config, host string) bool {
	// Container health checks use the local listener independently of the external names.
	if p.Origin == "any" {
		return true
	}
	if p == returnPolicy {
		return cfg.SelfReturnHost(host, "")
	}
	return (p.Origin != "data" && config.MatchesAuthority(cfg.BaseURL, host)) ||
		(p.Origin != "app" && config.MatchesAuthority(cfg.IngestBaseURL, host))
}

func stripPlatformHeaders(credentials config.DataCredentials, headers http.Header) (omitted int) {
	for name, lines := range headers {
		kept := lines[:0]
		for _, value := range lines {
			clean, ok := credentials.PublicHeader(name, value)
			if !ok || clean != value {
				omitted++
			}
			if ok {
				kept = append(kept, clean)
			}
		}
		clear(lines[len(kept):])
		if len(kept) == 0 {
			delete(headers, name)
		} else {
			headers[name] = kept
		}
	}
	return omitted
}

func legacyReturn(r *http.Request) bool {
	// Never use a public hop count as authority or start a fresh capture after
	// stripping it. The designated internal-return namespace is still closed.
	return len(r.Header.Values(delivery.HeaderHops)) != 0 || len(r.Header.Values(outbound.HeaderSelfReturn)) != 0
}
