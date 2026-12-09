package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

var ErrConnectorBinding = errors.New("the connector binding, proof or credential is unavailable")

const connectorBindingCols = "id,name,action,version,expires_at,revoked_at"

func (s *Store) ListConnectorBindings(ctx context.Context, ws string, actions []string, params PageParams) (api.Page[api.ConnectorBinding], error) {
	limit := params.limit()
	// Fetch at most one page per granted action using the action index. This
	// avoids scanning retained bindings for other actions to fill a sparse page.
	query := `SELECT b.* FROM unnest($2::text[]) AS allowed(action) CROSS JOIN LATERAL (
		SELECT ` + connectorBindingCols + ` FROM connector_bindings
		WHERE workspace_id=$1 AND action=allowed.action`
	args := []any{ws, actions, limit + 1}
	if params.Cursor != "" {
		query += ` AND id<$4`
		args = append(args, params.Cursor)
	}
	rows, err := queryAll[api.ConnectorBinding](ctx, s.DB(ctx), query+`
		ORDER BY id DESC LIMIT $3) b ORDER BY b.id DESC LIMIT $3`, args...)
	return page(rows, limit, func(b api.ConnectorBinding) string { return b.ID }), err
}

func (s *Store) CreateConnectorBinding(ctx context.Context, b connectors.Binding) (*api.ConnectorBinding, error) {
	if err := s.checkExecution(ctx, s.DB(ctx)); err != nil {
		return nil, err
	}
	if err := s.connectorCapacity(ctx, b); err != nil {
		return nil, err
	}
	row, err := queryOne[api.ConnectorBinding](ctx, s.DB(ctx), `INSERT INTO connector_bindings
		(workspace_id,id,action,version,name,generation,issuer,document,expires_at)
		SELECT $1,$2,$3,$4,$5,$6,$7,$8,$9 FROM execution_cutover
		WHERE $6=CASE phase WHEN 'legacy' THEN bootstrap_generation WHEN 'active' THEN generation END
		  AND $9>clock_timestamp() AND $9<=clock_timestamp()+interval '720 hours'
		ON CONFLICT (workspace_id,id) DO NOTHING
		RETURNING `+connectorBindingCols, b.WorkspaceID, b.ID, b.Action, b.Version, b.Name, b.Generation, s.attestationIssuer, b, b.ExpiresAt)
	if errors.Is(err, ErrNotFound) {
		return nil, ErrConnectorBinding
	}
	return row, err
}

func (s *Store) connectorCapacity(ctx context.Context, b connectors.Binding) error {
	tx, ok := s.DB(ctx).(pgx.Tx)
	if !ok {
		return errors.New("connector enrollment requires a transaction")
	}
	if err := lockWorkspaceResource(ctx, tx, b.WorkspaceID, "connector_bindings"); err != nil {
		return err
	}
	var allowed bool
	if err := tx.QueryRow(ctx, `SELECT count(*) < 200 FROM connector_bindings b
		WHERE b.workspace_id=$1 AND b.revoked_at IS NULL AND b.expires_at>clock_timestamp() AND b.generation=$2 AND b.issuer=$3
		  AND (NOT (b.document ? 'secret_id') OR EXISTS (
			SELECT FROM environment_secrets sec WHERE sec.workspace_id=b.workspace_id
			  AND sec.id=(b.document->>'secret_id')::uuid AND sec.environment_id=(b.document->>'environment_id')::uuid
			  AND sec.revision=(b.document->>'secret_revision')::bigint AND sec.revoked_at IS NULL))`,
		b.WorkspaceID, b.Generation, s.attestationIssuer).Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		return ErrProfileLimit
	}
	return nil
}

func (s *Store) RevokeConnectorBinding(ctx context.Context, ws, id string) error {
	return affected(s.DB(ctx).Exec(ctx, `UPDATE connector_bindings SET revoked_at=clock_timestamp()
		WHERE workspace_id=$1 AND id=$2 AND revoked_at IS NULL`, ws, id))
}

func (s *Store) connectorBindingForDispatch(ctx context.Context, ws, id string) (connectors.Binding, error) {
	var b connectors.Binding
	err := s.DB(ctx).QueryRow(ctx, `SELECT b.document FROM connector_bindings b CROSS JOIN execution_cutover c
		WHERE b.workspace_id=$1 AND b.id=$2 AND b.issuer=$3 AND b.revoked_at IS NULL AND b.expires_at>clock_timestamp()
		AND b.generation=CASE c.phase WHEN 'legacy' THEN c.bootstrap_generation WHEN 'active' THEN c.generation END
		FOR SHARE OF b`, ws, id, s.attestationIssuer).Scan(&b)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrConnectorBinding
	}
	return b, err
}

// ConnectorCredential uses the same sealed owner and rotation path as auth
// profiles. The containing transaction holds the current revision through the
// reservation. It also rejects endpoints on the active platform DB socket.
func (s *Store) ConnectorCredential(ctx context.Context, b connectors.Binding) (*api.DestinationAuth, error) {
	tx, ok := s.DB(ctx).(pgx.Tx)
	if !ok {
		return nil, errors.New("connector credential requires a transaction")
	}
	if !externalDatabasePeer(tx.Conn(), b) {
		return nil, ErrConnectorBinding
	}
	if b.SecretID == "" {
		return nil, nil
	}
	var authType string
	var ct []byte
	err := tx.QueryRow(ctx, `SELECT auth_type,ciphertext FROM environment_secrets
		WHERE workspace_id=$1 AND environment_id=$2 AND id=$3 AND revision=$4 AND revoked_at IS NULL
		FOR SHARE`, b.WorkspaceID, b.EnvironmentID, b.SecretID, b.SecretRevision).Scan(&authType, &ct)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrConnectorBinding
	}
	if err != nil {
		return nil, err
	}
	raw, err := s.Box.Open(ct, environmentSecretContext(b.WorkspaceID, b.SecretID))
	if err != nil {
		return nil, ErrConnectorBinding
	}
	defer clear(raw)
	var auth api.DestinationAuth
	if json.Unmarshal(raw, &auth) != nil || auth.Type != authType {
		return nil, ErrConnectorBinding
	}
	return &auth, nil
}

func externalDatabasePeer(conn *pgx.Conn, b connectors.Binding) bool {
	u, err := url.Parse(b.Target)
	if err != nil {
		return false
	}
	port, ok := outbound.URLPort(u)
	if !ok {
		return false
	}
	cfg := conn.Config()
	if b.Action == "postgres.insert" && b.Resource == cfg.Database {
		return false
	}
	remote := conn.PgConn().Conn().RemoteAddr()
	if remote.Network() != "unix" {
		actual, err := netip.ParseAddrPort(remote.String())
		if err != nil || netip.AddrPortFrom(actual.Addr().Unmap().WithZone(""), actual.Port()) == netip.AddrPortFrom(b.Addr().Unmap(), port) {
			return false
		}
	}
	// Check configured aliases and fallback hosts as well as the live peer.
	sameHost := func(host string, p uint16) bool {
		if port != p {
			return false
		}
		host = outbound.CanonicalHost(host)
		if strings.HasPrefix(host, "/") {
			return outbound.IsLocalPeer(b.Addr())
		}
		if host == "localhost" {
			return b.Addr().Unmap().IsLoopback()
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			return ip.Unmap() == b.Addr().Unmap()
		}
		return host == outbound.CanonicalHost(u.Hostname())
	}
	if sameHost(cfg.Host, cfg.Port) {
		return false
	}
	for _, fallback := range cfg.Fallbacks {
		if sameHost(fallback.Host, fallback.Port) {
			return false
		}
	}
	return true
}

const connectorReceiptCols = `d.id, d.connector_id AS binding_id, b.action, b.version, coalesce(d.synchronous_generation,d.automation_generation) AS generation, d.created_at,
	a.id AS transmission_id, CASE d.status WHEN 'held' THEN 'held'
	WHEN 'succeeded' THEN 'acknowledged' WHEN 'cancelled' THEN CASE WHEN d.last_error_kind='action_denied' THEN 'denied' ELSE 'cancelled' END
	WHEN 'dead' THEN CASE WHEN d.last_error_kind='unroutable' THEN 'unroutable' ELSE 'rejected' END
	ELSE 'pending' END AS status`
const connectorReceiptFrom = ` FROM deliveries d JOIN connector_bindings b ON (b.workspace_id,b.id)=(d.workspace_id,d.connector_id)
	LEFT JOIN delivery_attempts a ON (a.workspace_id,a.delivery_id,a.attempt)=(d.workspace_id,d.id,1) AND a.transmission_reserved_at IS NOT NULL`

func (s *Store) ListConnectorReceipts(ctx context.Context, ws, id, actorKind, actorID string, admin, protectedWorkflowResults bool, params PageParams) (api.Page[api.ConnectorReceipt], error) {
	limit := params.limit()
	rows, err := queryAll[api.ConnectorReceipt](ctx, s.DB(ctx), `SELECT `+connectorReceiptCols+connectorReceiptFrom+
		` WHERE d.workspace_id=$1 AND d.connector_id=$2
		AND ($5 OR (d.synchronous_actor_kind=$3 AND d.synchronous_actor_id=$4) OR EXISTS (
			SELECT FROM workflow_steps st JOIN workflow_runs r ON (r.workspace_id,r.id)=(st.workspace_id,st.run_id)
			WHERE (st.workspace_id,st.delivery_id)=(d.workspace_id,d.id) AND r.actor_kind=$3 AND r.actor_id=$4))
		AND ($8 OR d.trigger<>'workflow' OR NOT (b.document ? 'secret_id') OR a.id IS NULL)
        AND ($6::uuid IS NULL OR d.id<$6) ORDER BY d.id DESC LIMIT $7`, ws, id, actorKind, actorID, admin, nullable(params.Cursor), limit+1, protectedWorkflowResults)
	return page(rows, limit, func(r api.ConnectorReceipt) string { return r.ID }), err
}

func (s *Store) ConnectorReceipt(ctx context.Context, ws, id string) (*api.ConnectorReceipt, error) {
	return queryOne[api.ConnectorReceipt](ctx, s.DB(ctx), `SELECT `+connectorReceiptCols+connectorReceiptFrom+
		` WHERE d.workspace_id=$1 AND d.id=$2`, ws, id)
}

// ConnectorSettlement describes signed receiver evidence without payloads
// or authority to acquire another lease.
type ConnectorSettlement struct {
	Purpose        string    `json:"purpose"`
	WorkspaceID    string    `json:"workspace_id"`
	BindingID      string    `json:"binding_id"`
	InvocationID   string    `json:"invocation_id"`
	TransmissionID string    `json:"transmission_id"`
	Generation     string    `json:"generation"`
	Action         string    `json:"action"`
	Version        int       `json:"version"`
	Disposition    string    `json:"disposition"`
	ExpiresAt      time.Time `json:"expires_at"`
}

func (s *Store) ReconcileConnector(ctx context.Context, r ConnectorSettlement) (*api.ConnectorReceipt, error) {
	tx, ok := s.DB(ctx).(pgx.Tx)
	if !ok {
		return nil, errors.New("connector reconciliation requires an audit transaction")
	}
	if err := s.checkExecution(ctx, tx); err != nil {
		return nil, err
	}
	var next string
	switch r.Disposition {
	case "applied":
		next = "succeeded"
	case "no_effect":
		next = "cancelled"
	default:
		return nil, ErrConflict
	}
	tag, err := tx.Exec(ctx, `UPDATE deliveries d SET status=$9, completed_at=clock_timestamp(),
		updated_at=clock_timestamp(), last_error='', last_error_kind=''
		FROM connector_bindings b, delivery_attempts a
		WHERE d.workspace_id=$1 AND d.connector_id=$2 AND d.id=$3 AND d.status='held'
		  AND (d.trigger='synchronous' AND d.synchronous_action='connector.invoke' AND d.synchronous_generation=$5
		     OR d.trigger='workflow' AND d.automation_generation=$5)
		  AND (b.workspace_id,b.id)=(d.workspace_id,d.connector_id) AND b.action=$6 AND b.version=$7
		  AND (a.workspace_id,a.delivery_id,a.attempt)=(d.workspace_id,d.id,1)
		  AND a.id=$4 AND a.transmission_reserved_at IS NOT NULL
		  AND clock_timestamp()<$8 AND $8<=clock_timestamp()+interval '15 minutes'`,
		r.WorkspaceID, r.BindingID, r.InvocationID, r.TransmissionID, r.Generation, r.Action, r.Version, r.ExpiresAt, next)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() != 1 {
		return nil, ErrConflict
	}
	if err := s.resumeSettledWorkflowConnector(ctx, tx, r.WorkspaceID, r.InvocationID); err != nil {
		return nil, err
	}
	return s.ConnectorReceipt(ctx, r.WorkspaceID, r.InvocationID)
}

func (s *Store) GetConnectorBinding(ctx context.Context, ws, id string) (*api.ConnectorBinding, error) {
	return queryOne[api.ConnectorBinding](ctx, s.DB(ctx), `SELECT `+connectorBindingCols+
		` FROM connector_bindings WHERE workspace_id=$1 AND id=$2`, ws, id)
}

// BeginConnectorTransmission binds an invocation, claim, audit and wire
// reservation in one transaction. validate performs only local preparation.
func (s *Store) BeginConnectorTransmission(ctx context.Context, start SynchronousStart, bindingID string, wireBytes int,
	validate func(context.Context, connectors.Binding) error, audit func(context.Context, string) error) (*ClaimedDelivery, string, *api.ConnectorReceipt, error) {
	owner, worker := ids.New(), "connector:"+ids.New()
	var claimed *ClaimedDelivery
	var receipt *api.ConnectorReceipt
	err := s.Atomic(ctx, func(ctx context.Context) error {
		tx := s.DB(ctx).(pgx.Tx)
		if err := s.checkExecution(ctx, tx); err != nil {
			return err
		}
		generation, existing, err := s.BeginIdempotent(ctx, start.StartIdentity)
		if err != nil {
			return err
		}
		if existing != nil {
			if existing.EffectID == nil || !bytes.Equal(existing.RequestHash, start.RequestHash) {
				return ErrEffectKeyConflict
			}
			receipt, err = s.ConnectorReceipt(ctx, start.WorkspaceID, *existing.EffectID)
			return err
		}
		b, err := s.connectorBindingForDispatch(ctx, start.WorkspaceID, bindingID)
		if err != nil {
			return err
		}
		if err := validate(ctx, b); err != nil {
			return err
		}
		slots, err := workspaceClaimSlots(ctx, tx, start.WorkspaceID)
		if err != nil {
			return err
		}
		if slots == 0 {
			return ErrDestinationCapacity
		}
		tag, err := tx.Exec(ctx, `INSERT INTO deliveries (id,workspace_id,connector_id,destination_version,trigger,status,
			max_attempts,next_attempt_at,deadline_at,synchronous_action,
			synchronous_actor_kind,synchronous_actor_id,synchronous_session_id,synchronous_scope,synchronous_generation)
			SELECT $1,b.workspace_id,b.id,b.version,'synchronous','pending',1,now(),b.expires_at,'connector.invoke',$4,$5,$6,$7,b.generation
			FROM connector_bindings b WHERE b.workspace_id=$2 AND b.id=$3 AND b.expires_at>clock_timestamp()`,
			owner, start.WorkspaceID, b.ID, start.ActorKind, start.ActorID, nullable(start.SessionID), start.Scope)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrConnectorBinding
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('wrongendpoint.effect_claim','1',true), set_config('wrongendpoint.reviewed_claim','1',true)`); err != nil {
			return err
		}
		claimed = &ClaimedDelivery{ID: owner, WorkspaceID: start.WorkspaceID, Trigger: "synchronous", SynchronousAction: "connector.invoke",
			Attempt: 1, MaxAttempts: 1, ConnectorID: b.ID, Dest: &ClaimDestination{DispatchVersion: int64(b.Version), TimeoutMs: int(connectors.Timeout.Milliseconds())}}
		if err := tx.QueryRow(ctx, `UPDATE deliveries SET status='running',attempt_count=1,lease_owner=$2,
			lease_expires_at=clock_timestamp()+interval '20 seconds',updated_at=now() WHERE id=$1 RETURNING lease_expires_at`,
			owner, worker).Scan(&claimed.LeaseExpiresAt); err != nil {
			return err
		}
		batch := &pgx.Batch{}
		queueClaimAttempt(batch, claimed, worker)
		if err := tx.SendBatch(ctx, batch).Close(); err != nil {
			return err
		}
		claimed.SendBy = claimed.LeaseExpiresAt.Add(-connectors.Timeout)
		if err := audit(ctx, owner); err != nil {
			return err
		}
		ok, err := s.reserveDeliveryTransmission(ctx, claimed, worker, true, nil, "", "", wireBytes)
		if err != nil {
			return err
		}
		if !ok {
			return ErrConnectorBinding
		}
		if err := s.LinkEffectStart(ctx, start.StartIdentity, generation, owner); err != nil {
			return err
		}
		receipt, err = s.ConnectorReceipt(ctx, start.WorkspaceID, owner)
		return err
	})
	return claimed, worker, receipt, err
}

func connectorReservationCurrent(ctx context.Context, tx pgx.Tx, c *ClaimedDelivery, window string) error {
	var live int
	err := tx.QueryRow(ctx, `SELECT 1 FROM connector_bindings b JOIN deliveries d
		ON (d.workspace_id,d.connector_id)=(b.workspace_id,b.id)
		WHERE d.workspace_id=$1 AND d.id=$2 AND b.revoked_at IS NULL
		AND b.expires_at>clock_timestamp()+$3::interval FOR SHARE OF b`, c.WorkspaceID, c.ID, window).Scan(&live)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConnectorBinding
	}
	return err
}
