package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/internal/connectors/brokers"
	"github.com/apet97/wrongendpoint/internal/connectors/chat"
	"github.com/apet97/wrongendpoint/internal/connectors/mail"
	"github.com/apet97/wrongendpoint/internal/connectors/storage"
	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5/pgconn"
)

func (s *Server) connectorDriver(action string) (connectors.Driver, bool) {
	for _, d := range s.connectorDrivers {
		if d.ID == action {
			return d, true
		}
	}
	return connectors.Driver{}, false
}

func connectorAllowed(p *auth.Principal, d connectors.Driver) bool {
	return !p.IsDemo && p.HasScope(d.Scope)
}

func connectorMayInvoke(p *auth.Principal, d connectors.Driver) bool {
	return connectorAllowed(p, d) && p.HasScope("connectors:invoke") && !p.ApprovalRequired &&
		(!d.RequiresCredential || p.HasScope("auth-profiles:use"))
}

func (s *Server) connectorTargetAllowed(b connectors.Binding, d connectors.Driver) bool {
	peer := b.Addr()
	if !peer.IsValid() || len(b.Target) > 2048 || !d.ValidateBinding(b, s.outbound.Policy()) {
		return false
	}
	u, err := url.Parse(b.Target)
	if err != nil {
		return false
	}
	return s.applicationTargetAllowed(u, peer)
}

// Check both the canonical origin and the actual bound socket. Callers
// evaluating a hostname before resolution also check the final numeric peer.
func (s *Server) applicationTargetAllowed(u *url.URL, peer netip.Addr) bool {
	targetPort, ok := outbound.URLPort(u)
	if !ok {
		return false
	}
	if peer.IsValid() && targetPort == s.listenerAddr.Port() {
		listener := s.listenerAddr.Addr()
		if listener.Unmap().WithZone("") == peer.Unmap() || (listener.IsUnspecified() && outbound.IsLocalPeer(peer)) {
			return false
		}
	}
	host := outbound.CanonicalHost(u.Hostname())
	protected := func(origin *url.URL) bool {
		if origin == nil {
			return false
		}
		port, ok := outbound.URLPort(origin)
		return ok && port == targetPort && host == outbound.CanonicalHost(origin.Hostname())
	}
	if protected(s.cfg.BaseURL) || protected(s.cfg.IngestBaseURL) {
		return false
	}
	for _, origin := range s.cfg.SelfReturnOrigins {
		if protected(origin) {
			return false
		}
	}
	listenHost, rawPort, err := net.SplitHostPort(s.cfg.ListenAddr)
	listenPort, ok := outbound.TCPPort(rawPort)
	if err != nil || !ok || targetPort != listenPort {
		return true
	}
	listenHost = outbound.CanonicalHost(listenHost)
	listener, _ := netip.ParseAddr(listenHost)
	if host == listenHost || listener.Unmap() == peer.Unmap() {
		return false
	}
	if listenHost == "localhost" {
		return !peer.IsLoopback()
	}
	if peer.IsValid() && (listenHost == "" || listener.IsUnspecified()) {
		return !outbound.IsLocalPeer(peer)
	}
	return true
}

func (s *Server) registerConnectors() {
	s.connectorDrivers = []connectors.Driver{
		connectors.HTTPAction(), connectors.PostgresAction(func() pgconn.Config {
			return s.store.Pool.Config().ConnConfig.Config
		}),
		brokers.Kafka(), brokers.NATS(), brokers.MQTT(), brokers.AMQP(),
		storage.S3(), mail.SMTP(),
		chat.Slack(), chat.Pumble(), chat.Teams(), chat.Discord(),
	}
	const tag = "Connectors"
	read := perm(api.RoleMember, "connectors:read")
	manage := perm(api.RoleAdmin, "connectors:manage")
	invoke := perm(api.RoleMember, "connectors:invoke")
	reg(s, http.MethodGet, "/connector-actions", "list-connector-actions", tag, "Discover permitted connector action versions", read,
		func(ctx context.Context, _ *struct{}) (*Out[[]api.ConnectorAction], error) {
			p := mustPrincipal(ctx)
			actions := []api.ConnectorAction{}
			for _, d := range s.connectorDrivers {
				if connectorMayInvoke(p, d) {
					actions = append(actions, d.ConnectorAction)
				}
			}
			return out(actions), nil
		})
	reg(s, http.MethodGet, "/connectors", "list-connectors", tag, "List connector bindings", read,
		func(ctx context.Context, in *PageIn) (*Out[api.Page[api.ConnectorBinding]], error) {
			p := mustPrincipal(ctx)
			allowed := []string{}
			for _, d := range s.connectorDrivers {
				if connectorAllowed(p, d) {
					allowed = append(allowed, d.ID)
				}
			}
			rows, err := s.store.ListConnectorBindings(ctx, p.WorkspaceID, allowed, in.params())
			return out(rows), s.mapStoreErr(err, "connector bindings")
		})
	reg(s, http.MethodGet, "/connectors/{id}", "get-connector", tag, "Get a connector binding", read,
		func(ctx context.Context, in *IDIn) (*Out[api.ConnectorBinding], error) {
			row, err := s.connectorReadBinding(ctx, in.ID)
			if err != nil {
				return nil, err
			}
			return out(*row), nil
		})
	type enrollment struct {
		Body struct {
			Evidence string `json:"evidence" minLength:"1" maxLength:"16384" doc:"Operator-signed connector.binding document."`
		}
	}
	regAtomic(s, http.MethodPost, "/connectors", "enroll-connector", tag, "Enroll an operator-approved connector binding", manage,
		func(ctx context.Context, in *enrollment) (*Out[api.ConnectorBinding], error) {
			p := mustPrincipal(ctx)
			var b connectors.Binding
			if p.IsDemo || !p.HasScope("connectors:read") {
				return nil, errForbidden("Connector enrollment requires connector read access.")
			}
			if db.VerifySignedDocument([]byte(in.Body.Evidence), s.cfg.DestinationAttestationKey, &b) != nil ||
				b.Purpose != "connector.binding" || b.WorkspaceID != p.WorkspaceID || !ids.Valid(b.ID) ||
				!ids.Valid(b.Generation) || b.RevokedAt != nil || strings.TrimSpace(b.Name) != b.Name || len(b.Name) < 1 || len(b.Name) > 100 ||
				len(b.Resource) > 1024 || len(b.Qualifier) > 1024 ||
				(b.SecretID == "" && (b.EnvironmentID != "" || b.SecretRevision != 0)) ||
				(b.SecretID != "" && (!ids.Valid(b.SecretID) || !ids.Valid(b.EnvironmentID) || b.SecretRevision < 1)) {
				return nil, errInvalid("evidence", "Supply an operator-signed binding for this workspace.")
			}
			d, ok := s.connectorDriver(b.Action)
			if !ok || b.Version != d.Version || !connectorAllowed(p, d) || !s.connectorTargetAllowed(b, d) {
				return nil, errInvalid("evidence", "The binding does not match a permitted action and target.")
			}
			if b.SecretID != "" && !p.HasScope("auth-profiles:use") {
				return nil, errForbidden("The binding requires credential-use authority.")
			}
			credential, err := s.store.ConnectorCredential(ctx, b)
			if err != nil {
				return nil, s.connectorError(err)
			}
			if !d.CheckCredential(b, credential, s.outbound.Policy()) {
				return nil, s.connectorError(store.ErrConnectorBinding)
			}
			row, err := s.store.CreateConnectorBinding(ctx, b)
			if err != nil {
				return nil, s.connectorError(err)
			}
			if err := s.audit(ctx, "connector.enroll", "connector", row.ID, map[string]any{"action": row.Action, "version": row.Version}); err != nil {
				return nil, err
			}
			return out(*row), nil
		}, status(http.StatusCreated), maxBody(24<<10))
	regAtomic(s, http.MethodDelete, "/connectors/{id}", "revoke-connector", tag, "Revoke a connector binding", manage,
		func(ctx context.Context, in *IDIn) (*struct{}, error) {
			if _, err := s.connectorReadBinding(ctx, in.ID); err != nil {
				return nil, err
			}
			p := mustPrincipal(ctx)
			if err := s.store.RevokeConnectorBinding(ctx, p.WorkspaceID, in.ID); err != nil {
				return nil, s.connectorError(err)
			}
			return nil, s.audit(ctx, "connector.revoke", "connector", in.ID, nil)
		}, status(http.StatusNoContent))
	type historyIn struct {
		IDIn
		PageIn
	}
	reg(s, http.MethodGet, "/connectors/{id}/invocations", "list-connector-invocations", tag, "List protected connector receipts", read,
		func(ctx context.Context, in *historyIn) (*Out[api.Page[api.ConnectorReceipt]], error) {
			if _, err := s.connectorReadBinding(ctx, in.ID); err != nil {
				return nil, err
			}
			p := mustPrincipal(ctx)
			rows, err := s.store.ListConnectorReceipts(ctx, p.WorkspaceID, in.ID, string(p.Kind), p.ActorID(),
				auth.RoleAtLeast(p.Role, api.RoleAdmin), in.PageIn.params())
			return out(rows), s.connectorError(err)
		})
	type reconcileConnectorIn struct {
		IDIn
		InvocationID string `path:"invocation_id" format:"uuid"`
		Body         struct {
			Evidence string `json:"evidence" minLength:"1" maxLength:"16384" doc:"Independent signed connector.settlement evidence."`
		}
	}
	regAtomic(s, http.MethodPost, "/connectors/{id}/invocations/{invocation_id}/reconcile", "reconcile-connector-invocation", tag,
		"Settle a held connector invocation with independent evidence", perm(api.RoleAdmin, "effects:reconcile"),
		func(ctx context.Context, in *reconcileConnectorIn) (*Out[api.ConnectorReceipt], error) {
			binding, err := s.connectorReadBinding(ctx, in.ID)
			if err != nil {
				return nil, err
			}
			p := mustPrincipal(ctx)
			var r store.ConnectorSettlement
			if db.VerifySignedDocument([]byte(in.Body.Evidence), s.cfg.EffectReceiptKey, &r) != nil ||
				r.Purpose != "connector.settlement" || r.WorkspaceID != p.WorkspaceID || r.BindingID != binding.ID ||
				r.InvocationID != in.InvocationID || !ids.Valid(r.TransmissionID) || !ids.Valid(r.Generation) ||
				r.Action != binding.Action || r.Version != binding.Version ||
				(r.Disposition != "applied" && r.Disposition != "no_effect") {
				return nil, errInvalid("evidence", "Supply independent evidence for this exact connector invocation.")
			}
			receipt, err := s.store.ReconcileConnector(ctx, r)
			if err != nil {
				return nil, s.connectorError(err)
			}
			if err := s.audit(ctx, "connector.reconcile", "connector", binding.ID, map[string]any{
				"invocation_id": r.InvocationID, "transmission_id": r.TransmissionID, "decision": r.Disposition,
				"action": binding.Action, "version": binding.Version,
			}); err != nil {
				return nil, err
			}
			return out(*receipt), nil
		}, maxBody(24<<10), describe("Accepts signed applied or no-effect evidence. Settlement never authorizes a transmission."))

	type runIn struct {
		IDIn
		Key  string `header:"Idempotency-Key" required:"true" minLength:"1" maxLength:"200"`
		Body api.ConnectorInvocation
	}
	reg(s, http.MethodPost, "/connectors/{id}/invocations", "invoke-connector", tag, "Invoke an approved connector once", invoke,
		func(ctx context.Context, in *runIn) (*Out[api.ConnectorReceipt], error) {
			audit := func(ctx context.Context, operation string) error {
				return s.audit(ctx, "connector.invoke", "connector", in.ID, map[string]any{
					"invocation_id": operation, "action": in.Body.Action, "version": in.Body.Version,
				})
			}
			receipt, err := s.invokeConnector(ctx, in.ID, in.Key, in.Body, audit)
			if err != nil {
				return nil, err
			}
			return out(*receipt), nil
		}, status(http.StatusOK), maxBody(416<<10))
}

func (s *Server) connectorReadBinding(ctx context.Context, id string) (*api.ConnectorBinding, error) {
	p := mustPrincipal(ctx)
	row, err := s.store.GetConnectorBinding(ctx, p.WorkspaceID, id)
	if err != nil {
		return nil, s.connectorError(err)
	}
	d, ok := s.connectorDriver(row.Action)
	if !ok || !p.HasScope("connectors:read") || !connectorAllowed(p, d) {
		return nil, errNotFound("connector binding")
	}
	return row, nil
}

func (s *Server) invokeConnector(ctx context.Context, id, key string, in api.ConnectorInvocation, audit func(context.Context, string) error) (*api.ConnectorReceipt, error) {
	p := mustPrincipal(ctx)
	row, err := s.connectorReadBinding(ctx, id)
	if err != nil {
		return nil, err
	}
	d, _ := s.connectorDriver(row.Action)
	if !connectorMayInvoke(p, d) {
		return nil, errForbidden("Connector invocation requires the action and credential-use grants.")
	}
	if in.Action != row.Action || in.Version != row.Version || in.Version != d.Version {
		return nil, errInvalid("action", "Select the action and version of the binding.")
	}
	byteCount, err := connectors.InputBytes(d.ConnectorAction, in.Input)
	if err != nil {
		return nil, s.connectorError(err)
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, s.connectorError(err)
	}
	start := synchronousStart(p, key, "connectors:invoke", id+"\x00"+connectors.Digest(string(raw)), false)
	start.Key = "connector:" + connectors.Digest(key)
	var send connectors.Send
	var credential *api.DestinationAuth
	var expires time.Time
	validate := func(ctx context.Context, b connectors.Binding) error {
		if b.Action != in.Action || b.Version != in.Version || !s.connectorTargetAllowed(b, d) {
			return store.ErrConnectorBinding
		}
		if b.SecretID != "" && !p.HasScope("auth-profiles:use") {
			return errForbidden("The binding requires credential-use authority.")
		}
		var err error
		send, err = d.Prepare(b, in.Input)
		if err != nil {
			return err
		}
		credential, err = s.store.ConnectorCredential(ctx, b)
		if err != nil {
			return err
		}
		if !d.CheckCredential(b, credential, s.outbound.Policy()) {
			return store.ErrConnectorBinding
		}
		expires = b.ExpiresAt
		return nil
	}
	// Reserve a conservative ceiling for all supported encodings, including
	// JSON escaping, MIME encoding and protocol framing.
	claim, worker, receipt, err := s.store.BeginConnectorTransmission(ctx, start, id, 6*byteCount+8192+outbound.ConnectorResponseLimit, validate, audit)
	if err != nil {
		return nil, s.connectorError(err)
	}
	if claim == nil {
		return receipt, nil
	}
	started := time.Now()
	result := connectors.Rejected
	if started.Before(claim.SendBy) {
		deadline := started.Add(connectors.Timeout)
		for _, bound := range []time.Time{claim.LeaseExpiresAt, expires} {
			if bound.Before(deadline) {
				deadline = bound
			}
		}
		wire, cancel := context.WithDeadline(ctx, deadline)
		result = send(wire, s.outbound, credential)
		cancel()
	}
	outcome := store.AttemptOutcome{Status: "failed", NextStatus: "dead", ProtectedRequest: true, Duration: time.Since(started)}
	switch result {
	case connectors.Acknowledged:
		outcome.Status, outcome.NextStatus, receipt.Status = "succeeded", "succeeded", "acknowledged"
	case connectors.Rejected:
		outcome.ErrorKind, receipt.Status = "rejected", "rejected"
	case connectors.Unroutable:
		outcome.ErrorKind, receipt.Status = "unroutable", "unroutable"
	default:
		outcome.NextStatus, outcome.ErrorKind, receipt.Status = "held", "ambiguous", "held"
	}
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if applied, err := s.store.CompleteAttempt(settle, claim, worker, outcome); err != nil || !applied {
		receipt.Status = "pending"
	}
	return receipt, nil
}

func (s *Server) connectorError(err error) error {
	var problem *Error
	switch {
	case errors.As(err, &problem):
		return problem
	case errors.Is(err, connectors.ErrInput):
		return errInvalid("input", err.Error())
	case errors.Is(err, store.ErrConnectorBinding):
		return newError(http.StatusConflict, "conflict", err.Error())
	default:
		return s.mapStoreErr(err, "connector binding")
	}
}
