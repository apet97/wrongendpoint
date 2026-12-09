package store

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type proxyRouteRow struct {
	api.ProxyRoute
	Definition api.ProxySettings
}

const proxyRouteCols = `id,revision,definition,destination_revision,shadow_destination_revision,profile_revision`

func (s *Store) ProxyRoute(ctx context.Context, ws, id string, lock bool) (*api.ProxyRoute, error) {
	lockClause := ""
	if lock {
		lockClause = " FOR SHARE"
	}
	row, err := queryOne[proxyRouteRow](ctx, s.DB(ctx), `SELECT `+proxyRouteCols+` FROM proxy_routes WHERE workspace_id=$1 AND id=$2`+lockClause, ws, id)
	if err != nil {
		return nil, err
	}
	row.ProxySettings = row.Definition
	return &row.ProxyRoute, nil
}

func (s *Store) ProxyRoutes(ctx context.Context, ws string, p PageParams) (api.Page[api.ProxyRoute], error) {
	rows, err := queryAll[proxyRouteRow](ctx, s.DB(ctx), `SELECT `+proxyRouteCols+` FROM proxy_routes
		WHERE workspace_id=$1 AND ($2::uuid IS NULL OR id<$2) ORDER BY id DESC LIMIT $3`, ws, nullable(p.Cursor), p.limit()+1)
	routes := make([]api.ProxyRoute, 0, len(rows))
	for _, row := range rows {
		row.ProxySettings = row.Definition
		routes = append(routes, row.ProxyRoute)
	}
	return page(routes, p.limit(), func(row api.ProxyRoute) string { return row.ID }), err
}

func (s *Store) CheckProxyDestination(ctx context.Context, ws string, d *api.Destination, method string) error {
	var proof string
	err := s.DB(ctx).QueryRow(ctx, `SELECT verification_method FROM destinations WHERE workspace_id=$1 AND id=$2 AND dispatch_version=$3
		AND NOT paused AND archived_at IS NULL AND auth_type='none'
		AND (verification_method<>'operator_test' OR operator_proof_issuer=$4)
		AND destination_proven(verified_at,verification_method,proof_revision,dispatch_version,operator_proof_expires_at) FOR SHARE`,
		ws, d.ID, d.DispatchVersion, s.attestationIssuer).Scan(&proof)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !destinationResourceAllows(d.URL, proof, d.URL, method)) {
		return ErrDestinationBinding
	}
	return err
}

func (s *Store) ProxyProfile(ctx context.Context, ws, profile string, rev int64, d *api.Destination) (*api.DestinationAuth, error) {
	return s.authProfileForDispatch(ctx, ws, profile, rev, d, outbound.OriginOf(d.URL), "proxy.forward")
}

func (s *Store) BindProxyProfile(ctx context.Context, ws, profile string, d *api.Destination) (*int64, error) {
	var revision int64
	err := s.DB(ctx).QueryRow(ctx, `SELECT p.revision FROM auth_profiles p
		JOIN environment_secrets sec ON (sec.workspace_id,sec.environment_id,sec.id,sec.revision)=(p.workspace_id,p.environment_id,p.secret_id,p.secret_revision)
		WHERE p.workspace_id=$1 AND p.id=$2 AND p.origin=$3 AND p.action='proxy.forward'
		AND p.revoked_at IS NULL AND sec.revoked_at IS NULL FOR SHARE OF p,sec`, ws, profile, outbound.OriginOf(d.URL)).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrDestinationBinding
	}
	return &revision, err
}

var ErrProxyLimit = errors.New("proxy route limit exceeded")

func (s *Store) SaveProxyRoute(ctx context.Context, ws string, r api.ProxyRoute) (*api.ProxyRoute, error) {
	db := s.DB(ctx)
	if r.ID == "" {
		tx := db.(pgx.Tx)
		if err := lockWorkspaceResource(ctx, tx, ws, "proxy_routes"); err != nil {
			return nil, err
		}
		r.ID = ids.New()
		err := affected(db.Exec(ctx, `INSERT INTO proxy_routes(workspace_id,id,definition,destination_id,destination_revision,shadow_destination_id,shadow_destination_revision,profile_id,profile_revision)
			SELECT $1,$2,$3,$4,$5,$6,$7,$8,$9 WHERE (SELECT count(*) FROM proxy_routes WHERE workspace_id=$1)<100`,
			ws, r.ID, r.ProxySettings, r.DestinationID, r.DestinationRevision, nullable(r.ShadowDestinationID), r.ShadowDestinationRevision, nullable(r.ProfileID), r.ProfileRevision))
		if errors.Is(err, ErrNotFound) {
			return nil, ErrProxyLimit
		}
		if err != nil {
			return nil, err
		}
	} else {
		err := affected(db.Exec(ctx, `UPDATE proxy_routes SET definition=$4,destination_id=$5,destination_revision=$6,shadow_destination_id=$7,
			shadow_destination_revision=$8,profile_id=$9,profile_revision=$10,revision=revision+1
			WHERE workspace_id=$1 AND id=$2 AND revision=$3`, ws, r.ID, r.Revision, r.ProxySettings, r.DestinationID,
			r.DestinationRevision, nullable(r.ShadowDestinationID), r.ShadowDestinationRevision, nullable(r.ProfileID), r.ProfileRevision))
		if errors.Is(err, ErrNotFound) {
			return nil, ErrConflict
		}
		if err != nil {
			return nil, err
		}
	}
	return s.ProxyRoute(ctx, ws, r.ID, false)
}

func (s *Store) DeleteProxyRoute(ctx context.Context, ws, id string, revision int64) error {
	return affected(s.DB(ctx).Exec(ctx, `DELETE FROM proxy_routes WHERE workspace_id=$1 AND id=$2 AND revision=$3`, ws, id, revision))
}

type ProxyDispatch struct {
	ParentID                        string
	Mutate, Mirror, Raw, UseProfile bool
}

func (s *Store) BeginProxyExchange(ctx context.Context, ws, id string, route *api.ProxyRoute, dispatch ProxyDispatch, evidence api.ProxyEvidence) error {
	db := s.DB(ctx)
	if dispatch.ParentID != "" {
		var permitted bool
		err := db.QueryRow(ctx, `SELECT EXISTS(SELECT FROM proxy_exchanges e JOIN deliveries d USING(workspace_id,id)
			JOIN workspaces w ON w.id=e.workspace_id
			WHERE e.workspace_id=$1 AND e.id=$2 AND e.route_id=$3 AND e.route_revision=$4
			AND e.parent_id IS NULL AND e.mirror AND d.status IN ('succeeded','dead') AND w.outbound_root_limit>=2 FOR NO KEY UPDATE OF e)`,
			ws, dispatch.ParentID, route.ID, route.Revision).Scan(&permitted)
		if err != nil {
			return err
		}
		if !permitted {
			return ErrRootBudget
		}
	}
	sealed, err := s.sealProxyEvidence(ws, id, evidence)
	if err != nil {
		return err
	}
	_, err = db.Exec(ctx, `INSERT INTO proxy_exchanges(workspace_id,id,route_id,route_revision,parent_id,mutate,mirror,raw,used_profile,evidence,platform_filtered,receiver_fields_classified)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,true,true)`, ws, id, route.ID, route.Revision, nullable(dispatch.ParentID),
		dispatch.Mutate, dispatch.Mirror, dispatch.Raw, dispatch.UseProfile, sealed)
	var pgerr *pgconn.PgError
	if errors.As(err, &pgerr) && pgerr.ConstraintName == "client_result_budget" {
		return ErrCaptureBudget
	}
	if err != nil || dispatch.ParentID != "" {
		return err
	}
	_, err = db.Exec(ctx, queueContractObservationSQL, ws, "proxy", route.ID, id, true)
	return err
}

func proxyEvidenceContext(ws, id string) string { return "proxy-evidence:" + ws + ":" + id }

func (s *Store) sealProxyEvidence(ws, id string, evidence api.ProxyEvidence) ([]byte, error) {
	data, err := json.Marshal(evidence)
	if err != nil {
		return nil, err
	}
	defer clear(data)
	return s.Box.Seal(data, proxyEvidenceContext(ws, id))
}

func (s *Store) SaveProxyUpstream(ctx context.Context, ws, id, state string, evidence api.ProxyEvidence) error {
	sealed, err := s.sealProxyEvidence(ws, id, evidence)
	if err != nil {
		return err
	}
	// Preserve the unused storage reservation for client-side evidence until
	// the response has been selected (a shadow has no client-facing response).
	return affected(s.DB(ctx).Exec(ctx, `UPDATE proxy_exchanges SET upstream_state=$3,evidence=$4,incomplete_response_projected=($3='incomplete'),
		retained_bytes=CASE WHEN parent_id IS NOT NULL THEN octet_length($4::bytea) ELSE retained_bytes END
		WHERE workspace_id=$1 AND id=$2 AND upstream_state='pending' AND expires_at>clock_timestamp()`, ws, id, state, sealed))
}

func (s *Store) PrepareProxyClient(ctx context.Context, ws, id, outcome string, evidence api.ProxyEvidence) error {
	sealed, err := s.sealProxyEvidence(ws, id, evidence)
	if err != nil {
		return err
	}
	return affected(s.DB(ctx).Exec(ctx, `UPDATE proxy_exchanges SET client_state='writing',client_outcome=$3,evidence=$4,retained_bytes=octet_length($4::bytea)
		WHERE workspace_id=$1 AND id=$2 AND parent_id IS NULL AND client_state='pending' AND expires_at>clock_timestamp()`, ws, id, outcome, sealed))
}

// A flushed body with trailers still depends on HTTP framing after the handler returns.
func (s *Store) FinishProxyClient(ctx context.Context, ws, id string, flushed, framed bool) error {
	return affected(s.DB(ctx).Exec(ctx, `UPDATE proxy_exchanges SET
		client_state=CASE WHEN $4 THEN 'complete' WHEN $3 THEN 'writing' ELSE 'incomplete' END,
		client_body_flushed=$3,client_confirmed_at=CASE WHEN $4 THEN coalesce(client_confirmed_at,clock_timestamp()) ELSE client_confirmed_at END
		WHERE workspace_id=$1 AND id=$2 AND client_state='writing'`, ws, id, flushed, framed))
}

func (s *Store) ConfirmProxyReceipt(ctx context.Context, ws, id string) error {
	_, err := s.DB(ctx).Exec(ctx, `UPDATE proxy_exchanges SET client_confirmed_at=clock_timestamp()
		WHERE workspace_id=$1 AND id=$2 AND parent_id IS NULL AND client_confirmed_at IS NULL`, ws, id)
	return err
}

const proxyEvidenceDisclosable = `e.platform_filtered AND e.receiver_fields_classified
	AND (e.upstream_state<>'incomplete' OR e.incomplete_response_projected)
	AND e.evidence IS NOT NULL AND e.expires_at>clock_timestamp()`

func (s *Store) ReadProxyEvidence(ctx context.Context, ws, id string) (*api.ProxyEvidence, error) {
	var ciphertext []byte
	err := s.DB(ctx).QueryRow(ctx, `SELECT e.evidence FROM proxy_exchanges e WHERE e.workspace_id=$1 AND e.id=$2 AND `+proxyEvidenceDisclosable+` FOR SHARE`, ws, id).Scan(&ciphertext)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	raw, err := s.Box.Open(ciphertext, proxyEvidenceContext(ws, id))
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	var evidence api.ProxyEvidence
	if err := json.Unmarshal(raw, &evidence); err != nil {
		return nil, err
	}
	return &evidence, nil
}

const proxyExchangeCols = `e.id,e.route_id,e.route_revision,e.parent_id,shadow.id AS shadow_id,e.mirror AS mirror_requested,
	row_to_json(op) AS operation,e.client_body_flushed,
	(` + proxyEvidenceDisclosable + `) AS evidence_available,
	CASE WHEN NOT e.mirror THEN 'not_requested' WHEN shadow.id IS NOT NULL THEN 'reserved'
		WHEN e.shadow_outcome IS NOT NULL THEN e.shadow_outcome WHEN op.status='pending' THEN 'pending' ELSE 'unknown' END AS shadow_state,
	CASE WHEN e.upstream_state='pending' AND op.status<>'pending' THEN 'unknown'
		WHEN e.upstream_state IN ('complete','incomplete','blocked') AND e.expires_at<=clock_timestamp() THEN 'expired'
		ELSE e.upstream_state END AS upstream_state,
	CASE WHEN e.parent_id IS NOT NULL THEN 'not_applicable' WHEN e.client_state='complete' AND NOT e.platform_filtered THEN 'unknown' WHEN e.client_state='writing' OR e.client_state='pending'
		AND op.status<>'pending' THEN 'unknown' ELSE e.client_state END AS client_state,
	CASE WHEN e.expires_at>clock_timestamp() THEN e.client_outcome END AS client_outcome`

const proxyExchangeFrom = ` FROM proxy_exchanges e LEFT JOIN proxy_exchanges shadow ON (shadow.workspace_id,shadow.parent_id)=(e.workspace_id,e.id)
	JOIN LATERAL (SELECT ` + synchronousOperationCols + synchronousOperationFrom + ` WHERE d.workspace_id=e.workspace_id AND d.id=e.id) op ON true`

func (s *Store) ProxyExchange(ctx context.Context, ws, id string) (*api.ProxyExchange, error) {
	return queryOne[api.ProxyExchange](ctx, s.DB(ctx), "SELECT "+proxyExchangeCols+proxyExchangeFrom+` WHERE e.workspace_id=$1 AND e.id=$2`, ws, id)
}

func (s *Store) ProxyExchanges(ctx context.Context, ws, route string, p PageParams) (api.Page[api.ProxyExchange], error) {
	var known bool
	if err := s.DB(ctx).QueryRow(ctx, `SELECT EXISTS(SELECT FROM proxy_routes WHERE workspace_id=$1 AND id=$2)
		OR EXISTS(SELECT FROM proxy_exchanges WHERE workspace_id=$1 AND route_id=$2)`, ws, route).Scan(&known); err != nil {
		return api.Page[api.ProxyExchange]{}, err
	}
	if !known {
		return api.Page[api.ProxyExchange]{}, ErrNotFound
	}
	rows, err := queryAll[api.ProxyExchange](ctx, s.DB(ctx), "SELECT "+proxyExchangeCols+proxyExchangeFrom+`
		WHERE e.workspace_id=$1 AND e.route_id=$2 AND ($3::uuid IS NULL OR e.id<$3) ORDER BY e.id DESC LIMIT $4`, ws, route, nullable(p.Cursor), p.limit()+1)
	return page(rows, p.limit(), func(op api.ProxyExchange) string { return op.ID }), err
}

func (s *Store) proxyReturnRequest(c *ClaimedDelivery, req *outbound.Request) (*ReturnRequest, error) {
	u, err := url.Parse(req.URL)
	ep := s.selfReturnEndpoint(req.URL)
	if err != nil || ep == "" || req.URL != c.Dest.URL || c.Dest.VerificationMethod != "local_enrollment" {
		return nil, ErrReturnDenied
	}
	var contentType string
	for _, h := range req.Headers {
		if strings.EqualFold(h[0], "Content-Type") {
			contentType = strings.TrimSpace(h[1])
			break
		}
	}
	return &ReturnRequest{Endpoint: ep, Host: strings.ToLower(u.Host), Method: req.Method, ContentType: contentType,
		Body: req.Body, Envelope: ids.Token(32), Diagnostic: true, proxy: true}, nil
}

func (s *Store) consumeProxyReturn(ctx context.Context, tx pgx.Tx, e *EventRow, r *ReturnRequest) error {
	if !r.Diagnostic {
		return ErrReturnDenied
	}
	var a ExecutionActor
	var action string
	err := tx.QueryRow(ctx, `SELECT coalesce(x.parent_id,x.id),x.id,d.synchronous_actor_kind,d.synchronous_actor_id,
		coalesce(d.synchronous_session_id::text,''),d.synchronous_action
		FROM self_return_envelopes r JOIN delivery_attempts a ON a.id=r.attempt_id
		JOIN deliveries d ON (d.workspace_id,d.id)=(a.workspace_id,a.delivery_id)
		JOIN proxy_exchanges x ON (x.workspace_id,x.id)=(d.workspace_id,d.id)
		JOIN destinations dst ON (dst.workspace_id,dst.id)=(d.workspace_id,d.destination_id)
		CROSS JOIN execution_cutover c
		WHERE r.digest=$1 AND r.workspace_id=$2 AND r.endpoint_id=$3 AND r.return_host=$4 AND r.endpoint_method=$5
		AND r.content_type=$6 AND r.body_digest=$7 AND r.expires_at>clock_timestamp() AND r.proxy_return
		AND a.status='running' AND a.transmission_reserved_at IS NOT NULL AND d.status='running'
		AND r.generation=d.synchronous_generation AND r.generation=coalesce(c.generation,c.bootstrap_generation)
		AND dst.dispatch_version=r.destination_revision AND dst.verification_method='local_enrollment'
		AND NOT dst.paused AND dst.archived_at IS NULL AND destination_proven(dst.verified_at,dst.verification_method,dst.proof_revision,dst.dispatch_version)
		FOR UPDATE OF r FOR SHARE OF dst`, hashReturn(r.Envelope), e.WorkspaceID, r.Endpoint, r.Host, r.Method, r.ContentType, hashReturn(string(r.Body))).
		Scan(&e.ExecutionRootID, &e.ExecutionParentID, &a.Kind, &a.ID, &a.Session, &action)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrReturnDenied
	}
	if err != nil {
		return err
	}
	scopes := []string{"proxy:forward"}
	if action == "proxy.mirror" {
		scopes = append(scopes, "proxy:mirror")
	}
	if err := liveExecutionActor(ctx, tx, e.WorkspaceID, a, scopes...); err != nil {
		return ErrReturnDenied
	}
	e.ExecutionRootOrigin, e.ActorKind, e.ActorID = "proxy", a.Kind, a.ID
	return affected(tx.Exec(ctx, `DELETE FROM self_return_envelopes WHERE digest=$1`, hashReturn(r.Envelope)))
}

func isProxyAction(action string) bool { return action == "proxy.forward" || action == "proxy.mirror" }

// ProxyMethod excludes methods that switch protocols or expose a forward proxy.
func ProxyMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return true
	}
	return false
}

// LockProxyDisclosure serializes mandatory audit with revocation and role changes.
func (s *Store) LockProxyDisclosure(ctx context.Context, ws string, actor ExecutionActor, scope string) error {
	var live bool
	err := s.DB(ctx).QueryRow(ctx, `SELECT CASE $2::text WHEN 'user' THEN EXISTS (
		SELECT FROM sessions s JOIN users u ON u.id=s.user_id JOIN memberships m ON m.user_id=u.id
		JOIN workspaces w ON w.id=m.workspace_id
		WHERE w.id=$1 AND u.id=$3 AND s.id=$4 AND u.disabled_at IS NULL AND s.expires_at>clock_timestamp()
		AND m.role IN ('admin','owner') AND (NOT w.require_mfa OR s.mfa_verified)
		AND (w.expires_at IS NULL OR w.expires_at>clock_timestamp()) FOR SHARE OF s,u,m,w)
		WHEN 'token' THEN EXISTS (
		SELECT FROM api_tokens t JOIN users u ON u.id=t.user_id
		JOIN memberships m ON m.user_id=u.id AND m.workspace_id=t.workspace_id JOIN workspaces w ON w.id=m.workspace_id
		WHERE t.workspace_id=$1 AND t.id=$3 AND NOT t.approval_required
		AND t.revoked_at IS NULL AND u.disabled_at IS NULL AND m.role IN ('admin','owner')
		AND (w.expires_at IS NULL OR w.expires_at>clock_timestamp())
		AND (t.expires_at IS NULL OR t.expires_at>clock_timestamp())
		AND ('*'=ANY(t.scopes) OR ARRAY[$5,'proxy:raw'] <@ t.scopes) FOR SHARE OF t,u,m,w)
		ELSE false END`, ws, actor.Kind, actor.ID, nullable(actor.Session), scope).Scan(&live)
	if err == nil && !live {
		return ErrExecutionApproval
	}
	return err
}

func (s *Store) RecordProxyShadow(ctx context.Context, ws, id, disposition string) error {
	return affected(s.DB(ctx).Exec(ctx, `UPDATE proxy_exchanges SET shadow_outcome=$3
		WHERE workspace_id=$1 AND id=$2 AND mirror AND shadow_outcome IS NULL`, ws, id, disposition))
}
