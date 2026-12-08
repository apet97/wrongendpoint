package store

import (
	"context"
	"encoding/hex"
	"errors"
	"net/url"
	"strings"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

var ErrReturnDenied = errors.New("self return is unauthorized or spent")
var ErrRootBudget = errors.New("lineage transmission allowance exhausted")

type ReturnRequest struct {
	Endpoint, Host, Method, ContentType string
	Body                                []byte
	Envelope                            string
}

func (s *Store) EnrollReturnDestination(ctx context.Context, ws string, d *api.Destination) error {
	ep := s.selfReturnEndpoint(d.URL)
	if ep == "" {
		return ErrReturnDenied
	}
	return affected(s.DB(ctx).Exec(ctx, `UPDATE destinations d SET verified_at=clock_timestamp(),verification_method='local_enrollment',
		proof_revision=d.dispatch_version+1,updated_at=clock_timestamp()
		WHERE d.workspace_id=$1 AND d.id=$2 AND d.dispatch_version=$3 AND d.url=$4 AND d.archived_at IS NULL AND d.auth_type='none'
		AND (SELECT capture_budget_active())
		AND EXISTS(SELECT FROM endpoints ep WHERE (ep.workspace_id,ep.id)=(d.workspace_id,$5::uuid) AND ep.archived_at IS NULL FOR SHARE)`,
		ws, d.ID, d.DispatchVersion, d.URL, ep))
}

func (s *Store) ReserveReturnTransmission(ctx context.Context, c *ClaimedDelivery, workerID, rawURL, method, contentType string, body []byte) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || rawURL != c.Dest.URL || c.Trigger != "route" {
		return "", ErrReturnDenied
	}
	ep := s.selfReturnEndpoint(rawURL)
	if ep == "" {
		return "", ErrReturnDenied
	}
	r := &ReturnRequest{Endpoint: ep, Host: strings.ToLower(u.Host), Method: method, ContentType: strings.TrimSpace(contentType), Body: body, Envelope: ids.Token(32)}
	ok, err := s.reserveDeliveryTransmission(ctx, c, workerID, true, r, rawURL, method, 0)
	if err != nil || !ok {
		return "", err
	}
	return r.Envelope, nil
}

func chargeExecutionRoot(ctx context.Context, tx pgx.Tx, c *ClaimedDelivery) error {
	if c.EventID == "" {
		return nil
	}
	tag, err := tx.Exec(ctx, `INSERT INTO execution_roots AS r (workspace_id,root_event_id,transmissions,allowance)
		SELECT e.workspace_id,coalesce(e.execution_root_id,e.id),1,w.outbound_root_limit
		FROM events e JOIN workspaces w ON w.id=e.workspace_id WHERE e.workspace_id=$1 AND e.id=$2
		ON CONFLICT (workspace_id,root_event_id) DO UPDATE SET transmissions=r.transmissions+1
		WHERE r.transmissions<least(r.allowance,EXCLUDED.allowance)`, c.WorkspaceID, c.EventID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrRootBudget
	}
	return nil
}

func (s *Store) writeReturnEnvelope(ctx context.Context, tx pgx.Tx, c *ClaimedDelivery, r *ReturnRequest) error {
	return affected(tx.Exec(ctx, `INSERT INTO self_return_envelopes(digest,workspace_id,destination_id,destination_revision,endpoint_id,attempt_id,
		generation,return_host,endpoint_method,content_type,body_digest,expires_at)
		SELECT $1,$2,$3,$4,$5,$6,CASE c.phase WHEN 'legacy' THEN c.bootstrap_generation WHEN 'active' THEN c.generation END,
		$7,$8,$9,$10,a.lease_expires_at
		FROM execution_cutover c,delivery_attempts a, endpoints ep
		WHERE a.id=$6 AND ep.workspace_id=$2 AND ep.id=$5 AND ep.archived_at IS NULL
		AND (c.phase='active' OR c.phase='legacy' AND c.bootstrap_generation IS NOT NULL)`,
		hashReturn(r.Envelope), c.WorkspaceID, c.Dest.ID, c.Dest.DispatchVersion, r.Endpoint, c.AttemptID, r.Host, r.Method, r.ContentType, hashReturn(string(r.Body))))
}

func hashReturn(value string) string { return hex.EncodeToString(ids.Hash(value)) }

// ReturnToken locates the target only after the server-issued nonce has been
// presented. Admission repeats these checks and spends it in the capture transaction.
func (s *Store) ReturnToken(ctx context.Context, r *ReturnRequest) (string, error) {
	var token string
	err := s.DB(ctx).QueryRow(ctx, `SELECT ep.token FROM self_return_envelopes r
		JOIN endpoints ep ON (ep.workspace_id,ep.id)=(r.workspace_id,r.endpoint_id)
		WHERE r.digest=$1 AND r.endpoint_id=$2 AND r.return_host=$3 AND r.expires_at>clock_timestamp()`,
		hashReturn(r.Envelope), r.Endpoint, r.Host).Scan(&token)
	return token, err
}

func (s *Store) consumeReturn(ctx context.Context, tx pgx.Tx, e *EventRow, r *ReturnRequest) error {
	if e.EndpointID == nil || *e.EndpointID != r.Endpoint {
		return ErrReturnDenied
	}
	if err := s.checkExecution(ctx, tx); err != nil {
		return err
	}
	err := tx.QueryRow(ctx, `SELECT coalesce(src.execution_root_id,src.id),d.id,coalesce(src.execution_root_origin,src.origin),
		coalesce(src.initiating_actor_kind,''),coalesce(src.initiating_actor_id::text,''),src.execution_approval
		FROM self_return_envelopes r JOIN destinations dest ON (dest.workspace_id,dest.id)=(r.workspace_id,r.destination_id)
		JOIN delivery_attempts a ON a.id=r.attempt_id JOIN deliveries d ON (d.workspace_id,d.id)=(a.workspace_id,a.delivery_id)
		JOIN events src ON (src.workspace_id,src.id)=(d.workspace_id,d.event_id) CROSS JOIN execution_cutover c
		WHERE r.digest=$1 AND r.workspace_id=$2 AND r.endpoint_id=$3 AND r.return_host=$4 AND r.endpoint_method=$5
		AND r.content_type=$6 AND r.body_digest=$7 AND r.expires_at>clock_timestamp()
		AND r.generation=CASE c.phase WHEN 'legacy' THEN c.bootstrap_generation WHEN 'active' THEN c.generation END
		AND dest.dispatch_version=r.destination_revision AND dest.verification_method='local_enrollment'
		AND NOT dest.paused AND dest.archived_at IS NULL AND destination_proven(dest.verified_at,dest.verification_method,dest.proof_revision,dest.dispatch_version)
		AND capture_actor_current(src.workspace_id,src.initiating_actor_kind,src.initiating_actor_id,
			CASE coalesce(src.execution_root_origin,src.origin) WHEN 'test' THEN 'tests:write' ELSE 'events:write' END)
		FOR UPDATE OF r FOR SHARE OF dest FOR KEY SHARE OF src`, hashReturn(r.Envelope), e.WorkspaceID, r.Endpoint, r.Host, r.Method, r.ContentType, hashReturn(string(r.Body))).
		Scan(&e.ExecutionRootID, &e.ExecutionParentID, &e.ExecutionRootOrigin, &e.ActorKind, &e.ActorID, &e.executionApproval)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrReturnDenied
	}
	if err != nil {
		return err
	}
	return affected(tx.Exec(ctx, `DELETE FROM self_return_envelopes WHERE digest=$1`, hashReturn(r.Envelope)))
}
