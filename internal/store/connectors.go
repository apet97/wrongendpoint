package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/apet97/wrongendpoint/internal/connectors"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

var ErrConnectorBinding = errors.New("the connector binding, proof or credential is unavailable")

const connectorBindingCols = "id,name,action,version,expires_at,revoked_at"

func (s *Store) ListConnectorBindings(ctx context.Context, ws string, actions []string) ([]api.ConnectorBinding, error) {
	return queryAll[api.ConnectorBinding](ctx, s.DB(ctx), `SELECT `+connectorBindingCols+`
		FROM connector_bindings WHERE workspace_id=$1 AND action=ANY($2) ORDER BY name,id`, ws, actions)
}

func (s *Store) CreateConnectorBinding(ctx context.Context, b connectors.Binding) (*api.ConnectorBinding, error) {
	if err := s.checkExecution(ctx, s.DB(ctx)); err != nil {
		return nil, err
	}
	if err := s.profileCapacity(ctx, b.WorkspaceID, "connector_bindings"); err != nil {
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
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	cfg := conn.Config()
	if b.Action == "postgres.insert" && b.Resource == cfg.Database {
		return false
	}
	remote := conn.PgConn().Conn().RemoteAddr()
	host, remotePort, err := net.SplitHostPort(remote.String())
	if err == nil {
		addr, parseErr := netip.ParseAddr(host)
		if parseErr != nil {
			return false
		}
		if remotePort == port && addr.Unmap() == b.Addr().Unmap() {
			return false
		}
	}
	// Check configured aliases and fallback hosts as well as the live peer.
	sameHost := func(host string, p uint16) bool {
		if port != strconv.Itoa(int(p)) {
			return false
		}
		if host == "localhost" || strings.HasPrefix(host, "/") {
			return b.Addr().IsLoopback()
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			return ip.Unmap() == b.Addr().Unmap()
		}
		return strings.EqualFold(strings.TrimSuffix(host, "."), strings.TrimSuffix(u.Hostname(), "."))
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

const connectorReceiptCols = `d.id, d.connector_id AS binding_id, b.action, b.version, d.created_at,
	a.id AS transmission_id, CASE d.status WHEN 'held' THEN 'held'
	WHEN 'succeeded' THEN 'acknowledged' WHEN 'cancelled' THEN 'cancelled'
	WHEN 'dead' THEN CASE WHEN d.last_error_kind='unroutable' THEN 'unroutable' ELSE 'rejected' END
	ELSE 'pending' END AS status`
const connectorReceiptFrom = ` FROM deliveries d JOIN connector_bindings b ON (b.workspace_id,b.id)=(d.workspace_id,d.connector_id)
	LEFT JOIN delivery_attempts a ON (a.workspace_id,a.delivery_id,a.attempt)=(d.workspace_id,d.id,1) AND a.transmission_reserved_at IS NOT NULL`

func (s *Store) ListConnectorReceipts(ctx context.Context, ws, id, actorKind, actorID string, admin bool, params PageParams) (api.Page[api.ConnectorReceipt], error) {
	limit := params.limit()
	rows, err := queryAll[api.ConnectorReceipt](ctx, s.DB(ctx), `SELECT `+connectorReceiptCols+connectorReceiptFrom+
		` WHERE d.workspace_id=$1 AND d.connector_id=$2
		AND ($5 OR (d.synchronous_actor_kind=$3 AND d.synchronous_actor_id=$4))
		AND ($6::uuid IS NULL OR d.id<$6) ORDER BY d.id DESC LIMIT $7`, ws, id, actorKind, actorID, admin, nullable(params.Cursor), limit+1)
	return page(rows, limit, func(r api.ConnectorReceipt) string { return r.ID }), err
}

func (s *Store) ConnectorReceipt(ctx context.Context, ws, id string) (*api.ConnectorReceipt, error) {
	return queryOne[api.ConnectorReceipt](ctx, s.DB(ctx), `SELECT `+connectorReceiptCols+connectorReceiptFrom+
		` WHERE d.workspace_id=$1 AND d.id=$2`, ws, id)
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
