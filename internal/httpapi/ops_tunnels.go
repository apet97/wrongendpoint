package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

type TunnelBindingPath struct {
	IDIn
	BindingID string `path:"binding_id" format:"uuid"`
}

type TunnelJobPath struct {
	IDIn
	JobID string `path:"job_id" format:"uuid"`
}

type tunnelPageIn struct {
	IDIn
	PageIn
}

func (s *Server) registerTunnels() {
	const tag = "Named tunnels"
	const path = "/tunnels/{id}"
	const binding = path + "/bindings/{binding_id}"
	admin := perm(api.RoleAdmin, "tunnels:admin")
	read := perm(api.RoleViewer, "tunnels:read")
	reg(s, http.MethodGet, "/tunnels", "list-named-tunnels", tag, "List named tunnels and their leases", read,
		func(ctx context.Context, in *PageIn) (*Out[api.Page[api.NamedTunnel]], error) {
			rows, err := s.store.NamedTunnels(ctx, mustPrincipal(ctx).WorkspaceID, in.params())
			return out(rows), s.featureError(err, "tunnels")
		})
	type createIn struct{ Body NamedInput }
	regAtomic(s, http.MethodPost, "/tunnels", "create-named-tunnel", tag, "Create a named tunnel", admin,
		func(ctx context.Context, in *createIn) (*Out[api.NamedTunnel], error) {
			p := mustPrincipal(ctx)
			if err := featureMutation(p); err != nil {
				return nil, err
			}
			name := strings.TrimSpace(in.Body.Name)
			if name == "" {
				return nil, errInvalid("name", "Enter a tunnel name.")
			}
			row, err := s.store.CreateNamedTunnel(ctx, p.WorkspaceID, name)
			if err != nil {
				return nil, s.featureError(err, "tunnel")
			}
			return out(*row), s.audit(ctx, "tunnel.create", "tunnel", row.ID, nil)
		}, status(http.StatusCreated))
	regAtomic(s, http.MethodPost, path+"/enrollment", "issue-tunnel-enrollment", tag, "Issue or replace a named tunnel enrollment credential", admin,
		func(ctx context.Context, in *IDIn) (*Out[api.CapabilityIssue], error) {
			p := mustPrincipal(ctx)
			if err := featureMutation(p); err != nil {
				return nil, err
			}
			issue, err := s.store.IssueTunnelEnrollment(ctx, p.WorkspaceID, in.ID)
			if err != nil {
				return nil, s.featureError(err, "tunnel")
			}
			return out(issue), s.audit(ctx, "tunnel.enrollment_issue", "tunnel", in.ID, nil)
		})
	regAtomic(s, http.MethodDelete, path+"/enrollment", "revoke-tunnel-enrollment", tag, "Revoke enrollment and the current named session", admin,
		func(ctx context.Context, in *IDIn) (*struct{}, error) {
			p := mustPrincipal(ctx)
			if err := featureMutation(p); err != nil {
				return nil, err
			}
			if err := s.store.RevokeNamedTunnel(ctx, p.WorkspaceID, in.ID); err != nil {
				return nil, s.featureError(err, "tunnel")
			}
			return nil, s.audit(ctx, "tunnel.revoke", "tunnel", in.ID, nil)
		}, status(http.StatusNoContent))
	reg(s, http.MethodGet, path+"/bindings", "list-tunnel-bindings", tag, "List approved local service bindings", read,
		func(ctx context.Context, in *tunnelPageIn) (*Out[api.Page[api.TunnelBinding]], error) {
			rows, err := s.store.TunnelBindings(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.params())
			return out(rows), s.featureError(err, "tunnel bindings")
		})
	type bindingIn struct {
		IDIn
		Body struct {
			NamedInput
			LocalURL       string   `json:"local_url" maxLength:"2048"`
			Method         string   `json:"method" enum:"GET,HEAD,POST,PUT,PATCH,DELETE"`
			Action         string   `json:"action" enum:"execute,mirror,return"`
			SourceID       string   `json:"source_id" format:"uuid"`
			AllowedHeaders []string `json:"allowed_headers,omitempty" maxItems:"32"`
		}
	}
	regAtomic(s, http.MethodPost, path+"/bindings", "create-tunnel-binding", tag, "Approve a fixed local service for a saved test or capture endpoint", admin,
		func(ctx context.Context, in *bindingIn) (*Out[api.TunnelBinding], error) {
			p := mustPrincipal(ctx)
			if err := featureMutation(p); err != nil {
				return nil, err
			}
			b := in.Body
			name := strings.TrimSpace(b.Name)
			if name == "" {
				return nil, errInvalid("name", "Enter a service binding name.")
			}
			u, err := url.Parse(b.LocalURL)
			if err != nil || s.cfg.DataCredentials().ProtectedTarget(u) {
				return nil, errInvalid("local_url", "Supply a URL without installation credentials.")
			}
			if b.Action == "return" {
				if !p.HasScope("endpoints:write") || !p.HasScope("events:read") {
					return nil, errForbidden("Enrolling a self-return requires endpoint write and event read access.")
				}
				target := s.cfg.SelfReturnEndpoint(b.LocalURL)
				if target == "" {
					return nil, errInvalid("local_url", "Choose the designated return URL of an enrolled installation origin.")
				}
				if _, err := s.store.GetEndpoint(ctx, p.WorkspaceID, target); err != nil {
					return nil, s.featureError(err, "return endpoint")
				}
			} else if _, err := outbound.AgentServicePolicy(b.LocalURL); err != nil {
				return nil, errInvalid("local_url", "Use an exact numeric loopback URL with a port and path.")
			}
			headers, err := outbound.AgentConsentHeaders(b.AllowedHeaders)
			if err != nil || (b.Action == "return" && len(headers) > 0) {
				return nil, errInvalid("allowed_headers", "Choose only application headers for a local service. Returns use content type only.")
			}
			var sourceRevision *time.Time
			switch b.Action {
			case "execute":
				if !p.HasScope("tests:read") {
					return nil, errForbidden("Binding a saved test requires tests:read.")
				}
				tc, err := s.store.GetTestCase(ctx, p.WorkspaceID, b.SourceID)
				if err != nil {
					return nil, s.featureError(err, "test case")
				}
				if tc.SourceEventID != nil || tc.Signing != nil || tc.Target.Type != "url" || tc.Target.URL != b.LocalURL || tc.Request.Method != b.Method || tc.Request.Query != "" || (tc.Request.Path != "" && tc.Request.Path != "/") {
					return nil, errInvalid("source_id", "Choose a saved URL test with the same URL and method.")
				}
				sourceRevision = &tc.UpdatedAt
			case "mirror", "return":
				if !p.HasScope("endpoints:read") {
					return nil, errForbidden("Binding a mirror requires endpoints:read.")
				}
				if _, err := s.store.GetEndpoint(ctx, p.WorkspaceID, b.SourceID); err != nil {
					return nil, s.featureError(err, "endpoint")
				}
			}
			row, err := s.store.CreateTunnelBinding(ctx, p.WorkspaceID, in.ID, api.TunnelBinding{
				Name: name, LocalURL: b.LocalURL, Method: b.Method, Action: b.Action, SourceID: b.SourceID, SourceRevision: sourceRevision, AllowedHeaders: headers})
			if err != nil {
				return nil, s.featureError(err, "tunnel binding")
			}
			return out(*row), s.audit(ctx, "tunnel.binding_create", "tunnel_binding", row.ID, map[string]any{"action": row.Action, "source_id": row.SourceID})
		}, status(http.StatusCreated))
	regAtomic(s, http.MethodDelete, binding, "revoke-tunnel-binding", tag, "Revoke a local service binding and cancel queued work for it", admin,
		func(ctx context.Context, in *TunnelBindingPath) (*struct{}, error) {
			p := mustPrincipal(ctx)
			if err := featureMutation(p); err != nil {
				return nil, err
			}
			if err := s.store.RevokeTunnelBinding(ctx, p.WorkspaceID, in.ID, in.BindingID); err != nil {
				return nil, s.featureError(err, "binding")
			}
			return nil, s.audit(ctx, "tunnel.binding_revoke", "tunnel_binding", in.BindingID, nil)
		}, status(http.StatusNoContent))
	reg(s, http.MethodGet, path+"/jobs", "list-tunnel-jobs", tag, "List local execution and mirror receipts", read,
		func(ctx context.Context, in *tunnelPageIn) (*Out[api.Page[api.TunnelJob]], error) {
			rows, err := s.store.TunnelJobs(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.params())
			return out(rows), s.featureError(err, "tunnel jobs")
		})
	type jobIn struct {
		TunnelBindingPath
		Key  string `header:"Idempotency-Key" required:"true" minLength:"1" maxLength:"200"`
		Body struct {
			EventID string `json:"event_id,omitempty" format:"uuid"`
		}
	}
	regAtomic(s, http.MethodPost, binding+"/execute", "start-tunnel-execution", tag, "Queue the bound saved test case", perm(api.RoleMember, "tunnels:execute"),
		func(ctx context.Context, in *jobIn) (*Out[api.TunnelJob], error) {
			return s.startTunnelJob(ctx, in.ID, in.BindingID, "execute", in.Body.EventID, in.Key)
		}, status(http.StatusCreated))
	regAtomic(s, http.MethodPost, binding+"/mirror", "start-tunnel-mirror", tag, "Queue a projected capture from the bound endpoint", perm(api.RoleMember, "tunnels:mirror"),
		func(ctx context.Context, in *jobIn) (*Out[api.TunnelJob], error) {
			return s.startTunnelJob(ctx, in.ID, in.BindingID, "mirror", in.Body.EventID, in.Key)
		}, status(http.StatusCreated))
	regAtomic(s, http.MethodPost, binding+"/return", "start-tunnel-return", tag, "Queue a single enrolled return of a projected capture", perm(api.RoleMember, "tunnels:mirror"),
		func(ctx context.Context, in *jobIn) (*Out[api.TunnelJob], error) {
			return s.startTunnelJob(ctx, in.ID, in.BindingID, "return", in.Body.EventID, in.Key)
		}, status(http.StatusCreated))
	regAtomic(s, http.MethodDelete, path+"/jobs/{job_id}", "cancel-tunnel-job", tag, "Cancel a local job before its transmission is reserved", admin,
		func(ctx context.Context, in *TunnelJobPath) (*struct{}, error) {
			p := mustPrincipal(ctx)
			if err := featureMutation(p); err != nil {
				return nil, err
			}
			if err := s.store.CancelTunnelJob(ctx, p.WorkspaceID, in.ID, in.JobID); err != nil {
				return nil, s.featureError(err, "pending job")
			}
			return nil, s.audit(ctx, "tunnel.job_cancel", "tunnel_job", in.JobID, nil)
		}, status(http.StatusNoContent))
	regAtomic(s, http.MethodPost, path+"/jobs/{job_id}/abandon", "abandon-tunnel-hold", tag, "Close a held tunnel job with unknown outcome", admin,
		func(ctx context.Context, in *TunnelJobPath) (*struct{}, error) {
			p := mustPrincipal(ctx)
			if err := featureMutation(p); err != nil {
				return nil, err
			}
			if !p.HasScope("effects:reconcile") {
				return nil, errForbidden("Closing a held effect requires effects:reconcile.")
			}
			attempt, err := s.store.AbandonTunnelHold(ctx, p.WorkspaceID, in.ID, in.JobID)
			if err != nil {
				return nil, s.featureError(err, "held tunnel job")
			}
			return nil, s.audit(ctx, "tunnel.hold_abandon", "tunnel_job", in.JobID, map[string]any{"attempt_id": attempt, "outcome": "unknown"})
		}, status(http.StatusNoContent))

	s.registerTunnelAgent()
}

func (s *Server) startTunnelJob(ctx context.Context, id, binding, action, event, key string) (*Out[api.TunnelJob], error) {
	p := mustPrincipal(ctx)
	if err := featureMutation(p); err != nil {
		return nil, err
	}
	if (action != "execute") != (event != "") {
		return nil, errInvalid("event_id", "A mirror requires an event ID. A saved execution uses the bound test.")
	}
	row, fresh, err := s.store.BeginTunnelJob(ctx, p.WorkspaceID, id, binding, action, event, key, executionActor(p))
	if err != nil {
		return nil, s.featureError(err, "tunnel job")
	}
	if fresh {
		if err := s.audit(ctx, "tunnel.job_start", "tunnel_job", row.ID, map[string]any{"action": action, "binding_id": binding}); err != nil {
			return nil, err
		}
	}
	return out(*row), nil
}

type TunnelCredential struct {
	Authorization string `header:"Authorization"`
}

func (s *Server) registerTunnelAgent() {
	const tag = "Tunnel agent"
	const path = "/tunnel-agent/{id}"
	type connectIn struct {
		IDIn
		TunnelCredential
		Body api.TunnelConnect
	}
	regAtomic(s, http.MethodPost, path+"/connect", "connect-tunnel-agent", tag, "Enroll a CLI with locally consented service bindings", auth.Permission{Capability: "tunnelEnrollment"},
		func(ctx context.Context, in *connectIn) (*Out[api.TunnelLease], error) {
			token, err := capability(in.Authorization, "Tunnel-Enrollment", "we_enroll_")
			if err != nil {
				return nil, err
			}
			a, lease, fresh, err := s.store.ConnectTunnel(ctx, in.ID, token, in.Body)
			if errors.Is(err, store.ErrNotFound) {
				return nil, newError(http.StatusUnauthorized, "invalid_capability", "Check the enrollment credential and service bindings.")
			}
			if err != nil {
				return nil, s.featureError(err, "tunnel enrollment")
			}
			if !fresh {
				return out(lease), nil
			}
			ctx = tunnelAuditContext(ctx, a)
			return out(lease), s.audit(ctx, "tunnel.connect", "tunnel", in.ID, map[string]any{"generation": lease.Generation})
		})
	type pollIn struct {
		IDIn
		TunnelCredential
		Body struct {
			Generation int64 `json:"generation" minimum:"1"`
		}
	}
	regAtomic(s, http.MethodPost, path+"/poll", "poll-tunnel-agent", tag, "Renew the current lease and reserve at most one local transmission", auth.Permission{Capability: "tunnelSession"},
		func(ctx context.Context, in *pollIn) (*Out[api.TunnelPoll], error) {
			a, err := s.tunnelAuthority(ctx, in.ID, in.Authorization, in.Body.Generation)
			if err != nil {
				return nil, err
			}
			d, err := s.store.PollTunnel(ctx, a, s.outbound.Policy())
			if err != nil {
				return nil, s.featureError(err, "tunnel dispatch")
			}
			if d != nil {
				if err := s.audit(tunnelAuditContext(ctx, a), "tunnel.dispatch", "tunnel_job", d.JobID, map[string]any{"attempt_id": d.AttemptID, "generation": a.Generation}); err != nil {
					return nil, err
				}
			}
			return out(api.TunnelPoll{Dispatch: d}), nil
		})
	type dispatchCheckIn struct {
		IDIn
		TunnelCredential
		Body api.TunnelDispatchCheck
	}
	regAtomic(s, http.MethodPost, path+"/dispatch-check", "check-tunnel-dispatch", tag, "Verify an issued transmission immediately before sending", auth.Permission{Capability: "tunnelSession"},
		func(ctx context.Context, in *dispatchCheckIn) (*struct{}, error) {
			a, err := s.tunnelAuthority(ctx, in.ID, in.Authorization, in.Body.Generation)
			if err != nil {
				return nil, err
			}
			return nil, s.featureError(s.store.CheckTunnelDispatch(ctx, a, in.Body), "tunnel dispatch")
		}, status(http.StatusNoContent))
	type reportIn struct {
		TunnelJobPath
		TunnelCredential
		Body api.TunnelResult
	}
	regAtomic(s, http.MethodPost, path+"/jobs/{job_id}/report", "report-tunnel-result", tag, "Settle a reserved transmission under its current named session", auth.Permission{Capability: "tunnelSession"},
		func(ctx context.Context, in *reportIn) (*struct{}, error) {
			a, err := s.tunnelAuthority(ctx, in.ID, in.Authorization, in.Body.Generation)
			if err != nil {
				return nil, err
			}
			if err := s.store.ReportTunnel(ctx, a, in.JobID, in.Body); err != nil {
				return nil, s.featureError(err, "tunnel receipt")
			}
			return nil, s.audit(tunnelAuditContext(ctx, a), "tunnel.settle", "tunnel_job", in.JobID, map[string]any{"attempt_id": in.Body.AttemptID})
		}, status(http.StatusNoContent))
}

func tunnelAuditContext(ctx context.Context, a *store.TunnelAuthority) context.Context {
	return context.WithValue(ctx, principalKey, &auth.Principal{Kind: "tunnel", UserID: a.ID, WorkspaceID: a.WorkspaceID, Email: "named tunnel"})
}

func (s *Server) tunnelAuthority(ctx context.Context, id, authorization string, generation int64) (*store.TunnelAuthority, error) {
	token, err := capability(authorization, "Tunnel-Session", "we_agent_")
	if err != nil {
		return nil, err
	}
	a, err := s.store.ActiveTunnel(ctx, id, token, generation)
	return a, s.featureError(err, "tunnel session")
}
