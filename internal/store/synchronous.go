package store

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

type SynchronousStart struct {
	StartIdentity
	ActorKind, ActorID, SessionID, Scope string
	FiringID                             string
	Reveal, UsesMapping                  bool
	ProxyWire                            *outbound.Request
	WireBytes                            int
	DispatchDeadline                     time.Time
	// Prepare runs inside the start transaction before the claim is reserved.
	Prepare func(context.Context, string) (context.Context, error)
	// Reserve runs after the shared transmission reservation, in the same transaction.
	Reserve    func(context.Context) error
	BeforeSend func(context.Context, string) error
}

const synchronousOperationCols = `d.id, d.synchronous_action AS action, d.synchronous_generation AS generation, d.created_at,
	a.id AS transmission_id, CASE d.status WHEN 'held' THEN 'held'
	WHEN 'pending' THEN 'pending' WHEN 'running' THEN 'pending'
	WHEN 'cancelled' THEN 'cancelled' ELSE 'settled' END AS status`
const synchronousOperationFrom = ` FROM deliveries d LEFT JOIN LATERAL (
	SELECT id FROM delivery_attempts WHERE workspace_id=d.workspace_id AND delivery_id=d.id AND transmission_reserved_at IS NOT NULL
	ORDER BY attempt DESC LIMIT 1
) a ON true`

// SynchronousOperation returns the receipt identity and disposition only.
func (s *Store) SynchronousOperation(ctx context.Context, ws, id string) (*api.ReceiverOperation, error) {
	return queryOne[api.ReceiverOperation](ctx, s.DB(ctx), `SELECT `+synchronousOperationCols+synchronousOperationFrom+
		` WHERE d.workspace_id=$1 AND d.id=$2 AND d.trigger='synchronous' AND d.connector_id IS NULL`, ws, id)
}

func (s *Store) HeldSynchronousOperations(ctx context.Context, ws string, params PageParams) (api.Page[api.ReceiverOperation], error) {
	limit := params.limit()
	rows, err := queryAll[api.ReceiverOperation](ctx, s.DB(ctx), `SELECT `+synchronousOperationCols+synchronousOperationFrom+
		` WHERE d.workspace_id=$1 AND d.trigger='synchronous' AND d.connector_id IS NULL AND d.status='held'
		AND ($2::uuid IS NULL OR d.id<$2) ORDER BY d.id DESC LIMIT $3`, ws, nullable(params.Cursor), limit+1)
	return page(rows, limit, func(op api.ReceiverOperation) string { return op.ID }), err
}

func (s *Store) LookupSynchronousStart(ctx context.Context, start StartIdentity) (*api.ReceiverOperation, error) {
	record, err := s.LookupStart(ctx, start)
	if err != nil || record == nil {
		return nil, err
	}
	if record.EffectID == nil || !bytes.Equal(record.RequestHash, start.RequestHash) {
		return nil, ErrEffectKeyConflict
	}
	return s.SynchronousOperation(ctx, start.WorkspaceID, *record.EffectID)
}

// BeginDestinationTransmission commits the start identity, shared claim and
// first reservation together. An already-bound start returns its disposition.
func (s *Store) BeginDestinationTransmission(ctx context.Context, start SynchronousStart, id string, version int64, target, method string, protected bool) (*ClaimedDelivery, string, *api.ReceiverOperation, error) {
	owner, worker := ids.New(), "sync:"+ids.New()
	action := "destination.test"
	if start.Scope == "http-client:run" {
		action = "http_client.run"
	}
	if start.Scope == "performance:load" {
		action = "performance.run"
	}
	if start.Scope == "contracts:verify" {
		action = "contract.verify"
	}
	if start.Scope == "proxy:forward" {
		action = "proxy.forward"
	}
	if start.Scope == "proxy:mirror" {
		action = "proxy.mirror"
	}
	if start.FiringID != "" {
		owner, action = start.FiringID, "alert.send"
	}
	var claimed *ClaimedDelivery
	var operation *api.ReceiverOperation
	var returnEnvelope string
	err := s.Atomic(ctx, func(ctx context.Context) error {
		tx := s.DB(ctx).(pgx.Tx)
		var startGeneration string
		if start.FiringID == "" {
			gen, existing, err := s.BeginIdempotent(ctx, start.StartIdentity)
			if err != nil {
				return err
			}
			if existing != nil {
				if existing.EffectID == nil || !bytes.Equal(existing.RequestHash, start.RequestHash) {
					return ErrEffectKeyConflict
				}
				operation, err = s.SynchronousOperation(ctx, start.WorkspaceID, *existing.EffectID)
				return err
			}
			startGeneration = gen
		}
		if start.Prepare != nil {
			var err error
			ctx, err = start.Prepare(ctx, owner)
			if err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `INSERT INTO deliveries(id,workspace_id,destination_id,destination_version,trigger,status,
			max_attempts,next_attempt_at,deadline_at,synchronous_action,execution_approval,
			synchronous_actor_kind,synchronous_actor_id,synchronous_session_id,synchronous_scope,synchronous_reveal,synchronous_generation,synchronous_uses_mapping)
			SELECT $1,d.workspace_id,d.id,d.dispatch_version,'synchronous','pending',1,now(),now()+interval '1 minute',$5,$6,
				$7,$8,$9,$10,$11,CASE c.phase WHEN 'legacy' THEN c.bootstrap_generation WHEN 'active' THEN c.generation END,$12
			FROM destinations d CROSS JOIN execution_cutover c WHERE d.workspace_id=$2 AND d.id=$3 AND d.dispatch_version=$4 AND d.archived_at IS NULL
			ON CONFLICT(id) DO NOTHING`,
			owner, start.WorkspaceID, id, version, action, executionApproval(ctx), start.ActorKind, nullable(start.ActorID), nullable(start.SessionID), nullable(start.Scope), start.Reveal, start.UsesMapping)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			if start.FiringID != "" {
				operation, err = s.SynchronousOperation(ctx, start.WorkspaceID, owner)
				if err == nil {
					return nil
				}
				if !errors.Is(err, ErrNotFound) {
					return err
				}
			}
			return ErrDestinationBinding
		}
		claims, err := s.claimForDestination(ctx, tx, id, worker, 1, 10*time.Second, owner)
		if err != nil {
			return err
		}
		if len(claims) != 1 {
			return ErrDestinationCapacity
		}
		claimed = &claims[0]
		if start.ProxyWire != nil && isProxyAction(action) {
			var self *ReturnRequest
			if claimed.Dest.VerificationMethod == "local_enrollment" {
				self, err = s.proxyReturnRequest(claimed, start.ProxyWire)
				if err != nil {
					return err
				}
				returnEnvelope = self.Envelope
			}
			err = s.reserveTransmission(ctx, tx, claimed, worker, protected, self, target, method,
				len(start.ProxyWire.Body)+start.ProxyWire.MaxResponseBytes)
		} else {
			err = s.reserveTransmission(ctx, tx, claimed, worker, protected, nil, target, method, start.WireBytes)
		}
		if errors.Is(err, errRejectedTransmission) {
			return ErrDestinationBinding
		}
		if err != nil {
			return err
		}
		if start.Reserve != nil {
			if err := start.Reserve(ctx); err != nil {
				return err
			}
		}
		if startGeneration != "" {
			if err := s.LinkEffectStart(ctx, start.StartIdentity, startGeneration, owner); err != nil {
				return err
			}
		}
		operation, err = s.SynchronousOperation(ctx, start.WorkspaceID, owner)
		return err
	})
	if err == nil && claimed != nil && start.ProxyWire != nil {
		start.ProxyWire.ReturnEnvelope = returnEnvelope
	}
	return claimed, worker, operation, err
}

// Take shared locks on live authority. This query has a fresh snapshot after
// the claim row is locked, so an audit or admission wait cannot retain a
// revoked token or a revoked session.
func synchronousActorCurrent(ctx context.Context, tx pgx.Tx, c *ClaimedDelivery) error {
	var current int
	err := tx.QueryRow(ctx, `SELECT 1 FROM deliveries d CROSS JOIN execution_cutover f
        LEFT JOIN client_runs cr ON (cr.workspace_id,cr.id)=(d.workspace_id,d.id)
		WHERE d.workspace_id=$1 AND d.id=$2 AND d.trigger='synchronous'
		  AND d.synchronous_generation=CASE f.phase WHEN 'legacy' THEN f.bootstrap_generation WHEN 'active' THEN f.generation END
		  AND (cr.chain_source_run_id IS NULL OR EXISTS(
            SELECT FROM client_runs src WHERE (src.workspace_id,src.id)=(d.workspace_id,cr.chain_source_run_id)
            AND src.result_ciphertext IS NOT NULL AND src.result_expires_at>clock_timestamp() FOR SHARE))
          AND (d.synchronous_action NOT IN ('http_client.run','proxy.forward','proxy.mirror','performance.run','contract.verify') OR EXISTS(
            SELECT FROM destinations dst WHERE (dst.workspace_id,dst.id,dst.dispatch_version)=(d.workspace_id,d.destination_id,d.destination_version)
            AND destination_proven(dst.verified_at,dst.verification_method,dst.proof_revision,dst.dispatch_version,dst.operator_proof_expires_at)))
		  AND CASE d.synchronous_actor_kind
		  WHEN 'user' THEN EXISTS(SELECT FROM sessions s JOIN users u ON u.id=s.user_id
		    JOIN memberships m ON m.user_id=u.id AND m.workspace_id=d.workspace_id
		    JOIN workspaces w ON w.id=m.workspace_id
		    WHERE s.id=d.synchronous_session_id AND u.id=d.synchronous_actor_id AND u.disabled_at IS NULL
		      AND m.role IN ('member','admin','owner') AND s.expires_at>clock_timestamp()
		      AND (NOT w.require_mfa OR s.mfa_verified)
		      AND (NOT (d.synchronous_reveal OR cr.chain_source_run_id IS NOT NULL) OR m.role IN ('admin','owner')) FOR SHARE OF s,u,m,w)
		  WHEN 'token' THEN EXISTS(SELECT FROM api_tokens t JOIN users u ON u.id=t.user_id
		    JOIN memberships m ON m.user_id=u.id AND m.workspace_id=d.workspace_id
		    WHERE t.id=d.synchronous_actor_id AND t.workspace_id=d.workspace_id
		      AND u.disabled_at IS NULL AND m.role IN ('member','admin','owner')
		      AND t.revoked_at IS NULL AND (t.expires_at IS NULL OR t.expires_at>clock_timestamp())
		      AND (NOT t.approval_required OR d.execution_approval IS NOT NULL)
		      AND (NOT (d.synchronous_reveal OR cr.chain_source_run_id IS NOT NULL) OR m.role IN ('admin','owner')
		        AND (ARRAY['destinations:read','receiver-results:reveal']::text[] <@ t.scopes OR '*'=ANY(t.scopes)))
		      AND (d.synchronous_scope=ANY(t.scopes) OR '*'=ANY(t.scopes))
          AND (NOT d.synchronous_uses_mapping OR 'routes:read'=ANY(t.scopes) OR '*'=ANY(t.scopes))
		      AND (d.connector_id IS NULL OR EXISTS(SELECT FROM connector_bindings b
		        WHERE (b.workspace_id,b.id)=(d.workspace_id,d.connector_id)
		          AND ('*'=ANY(t.scopes) OR (
		            ARRAY['connectors:read','connectors:'||split_part(b.action,'.',1)]::text[] <@ t.scopes
		            AND (NOT b.document ? 'secret_id' OR 'auth-profiles:use'=ANY(t.scopes))))))
		      AND (d.synchronous_action NOT IN ('proxy.forward','proxy.mirror') OR
		          NOT t.approval_required AND EXISTS(SELECT FROM proxy_exchanges x JOIN workspaces w ON w.id=x.workspace_id
		            WHERE (x.workspace_id,x.id)=(d.workspace_id,d.id)
		            AND (w.expires_at IS NULL OR w.expires_at>clock_timestamp())
		            AND (NOT x.raw OR m.role IN ('admin','owner'))
		            AND ('*'=ANY(t.scopes) OR
		              'proxy:forward'=ANY(t.scopes)
		              AND (NOT x.raw OR 'proxy:raw'=ANY(t.scopes))
		              AND (NOT x.mutate OR 'proxy:mutate'=ANY(t.scopes))
		              AND (NOT (x.mirror OR x.parent_id IS NOT NULL) OR 'proxy:mirror'=ANY(t.scopes))
		              AND (NOT x.used_profile OR 'auth-profiles:use'=ANY(t.scopes)))))
		      AND (d.synchronous_action NOT IN ('performance.run','contract.verify') OR (NOT t.approval_required AND
		      ('*'=ANY(t.scopes) OR ('destinations:read'=ANY(t.scopes) AND
		      CASE d.synchronous_action WHEN 'performance.run' THEN 'performance:read' ELSE 'contracts:read' END=ANY(t.scopes)))))
		      AND (d.synchronous_action<>'http_client.run' OR '*'=ANY(t.scopes) OR
		          ARRAY['destinations:read','http-client:read']::text[] <@ t.scopes
		          AND (cr.profile_id IS NULL OR 'auth-profiles:use'=ANY(t.scopes)))
		      FOR SHARE OF t,u,m)
		  WHEN 'system' THEN d.synchronous_action='alert.send' AND EXISTS(SELECT FROM alert_firings a
		    JOIN alert_rules r ON (r.workspace_id,r.id)=(a.workspace_id,a.rule_id)
		    WHERE (a.workspace_id,a.id,a.destination_id)=(d.workspace_id,d.id,d.destination_id)
		      AND a.outcome='reserved' AND r.enabled AND r.destination_id=d.destination_id
          AND (a.incident_id IS NULL OR (r.kind='monitor_incident' AND EXISTS (
            SELECT FROM incidents i JOIN monitors m ON (m.workspace_id,m.id)=(i.workspace_id,i.monitor_id)
            JOIN destinations dst ON (dst.workspace_id,dst.id,dst.dispatch_version)=(d.workspace_id,d.destination_id,d.destination_version)
            WHERE (i.workspace_id,i.id,i.monitor_id)=(a.workspace_id,a.incident_id,r.monitor_id)
              AND i.resolved_at IS NULL AND m.enabled AND r.monitor_destination_revision=d.destination_version
              AND destination_proven(dst.verified_at,dst.verification_method,dst.proof_revision,dst.dispatch_version,dst.operator_proof_expires_at)
              AND NOT EXISTS(SELECT FROM monitor_maintenance w WHERE (w.workspace_id,w.monitor_id)=(m.workspace_id,m.id)
                AND w.starts_at<=clock_timestamp() AND w.ends_at>clock_timestamp()) FOR SHARE OF i,m,dst)))
          FOR SHARE OF a,r)
		  ELSE false END`, c.WorkspaceID, c.ID).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrExecutionApproval
	}
	return err
}

func settleSynchronousOwner(ctx context.Context, tx pgx.Tx, c *ClaimedDelivery, o AttemptOutcome) error {
	if c.SynchronousAction == "alert.send" {
		outcome := "failed"
		switch {
		case o.NextStatus == "held":
			// The attached operation reports the hold. Existing alert history
			// clients can continue treating the firing as reserved.
			return nil
		case o.Status == "succeeded":
			outcome = "sent"
		case o.ErrorKind == "blocked":
			outcome = "blocked"
		}
		_, err := tx.Exec(ctx, `UPDATE alert_firings SET outcome=$3,response_status=$4
			WHERE workspace_id=$1 AND id=$2 AND outcome='reserved'`, c.WorkspaceID, c.ID, outcome, o.ResponseStatus)
		return err
	}
	if o.NextStatus != "held" {
		return retireImplicitSynchronousStart(ctx, tx, c.WorkspaceID, c.ID)
	}
	return nil
}

// Keep the original identity for retention while releasing headerless clients
// to start another deliberate test after settlement.
func retireImplicitSynchronousStart(ctx context.Context, tx pgx.Tx, ws, effectID string) error {
	_, err := tx.Exec(ctx, `UPDATE idempotency_keys SET key='sync-retired:'||effect_id
		WHERE workspace_id=$1 AND effect_id=$2 AND key LIKE 'sync-implicit:%'`, ws, effectID)
	return err
}
