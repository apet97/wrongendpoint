package store

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"mime"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

var ErrTunnelSessionActive = errors.New("a named tunnel session is already active")
var ErrTunnelExpired = errors.New("the current named tunnel lease expired")
var ErrTunnelLease = errors.New("the named tunnel session is no longer current")
var ErrTunnelDispatchActive = errors.New("the session has a transmission in flight")

const tunnelLeaseSeconds = 45
const tunnelDispatchSeconds = 8

func (c *ClaimedDelivery) destinationID() string {
	if c.Dest == nil {
		return ""
	}
	return c.Dest.ID
}

func (s *Store) NamedTunnels(ctx context.Context, ws string, p PageParams) (api.Page[api.NamedTunnel], error) {

	limit := p.limit()
	rows, err := queryAll[api.NamedTunnel](ctx, s.DB(ctx), `SELECT id,name,generation,expires_at,revoked_at FROM named_tunnels WHERE workspace_id=$1 AND ($2::uuid IS NULL OR id<$2) ORDER BY id DESC LIMIT $3`, ws, nullable(p.Cursor), limit+1)
	return page(rows, limit, func(row api.NamedTunnel) string { return row.ID }), err
}

func (s *Store) CreateNamedTunnel(ctx context.Context, ws, name string) (*api.NamedTunnel, error) {
	return queryOne[api.NamedTunnel](ctx, s.DB(ctx), `INSERT INTO named_tunnels(workspace_id,id,name) VALUES ($1,$2,$3)
		RETURNING id,name,generation,expires_at,revoked_at`, ws, ids.New(), name)
}

func (s *Store) IssueTunnelEnrollment(ctx context.Context, ws, tunnel string) (api.CapabilityIssue, error) {
	token := "we_enroll_" + ids.Token(32)
	issue := api.CapabilityIssue{Token: token}
	if err := s.checkExecution(ctx, s.DB(ctx)); err != nil {
		return issue, err
	}
	if err := s.lockTunnelChange(ctx, ws, tunnel); err != nil {
		return issue, err
	}
	err := s.DB(ctx).QueryRow(ctx, `UPDATE named_tunnels SET enrollment_hash=$3,enrollment_generation=(SELECT coalesce(generation,bootstrap_generation) FROM execution_cutover),enrollment_expires=clock_timestamp()+interval '24 hours',
		session_hash=NULL,expires_at=NULL,dispatch_until=NULL,revoked_at=NULL,generation=generation+1,consented_bindings='{}'
		WHERE workspace_id=$1 AND id=$2 RETURNING enrollment_expires`, ws, tunnel, featureDigest(token)).Scan(&issue.ExpiresAt)
	if err == nil {
		_, err = s.DB(ctx).Exec(ctx, `DELETE FROM tunnel_connect_receipts WHERE workspace_id=$1 AND tunnel_id=$2`, ws, tunnel)
	}
	return issue, err
}

func (s *Store) lockTunnelChange(ctx context.Context, ws, tunnel string) error {
	var busy bool
	err := s.DB(ctx).QueryRow(ctx, `SELECT coalesce(dispatch_until>clock_timestamp(),false) FROM named_tunnels
		WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, ws, tunnel).Scan(&busy)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err == nil && busy {
		return ErrTunnelDispatchActive
	}
	return err
}

func (s *Store) RevokeNamedTunnel(ctx context.Context, ws, tunnel string) error {
	if err := s.lockTunnelChange(ctx, ws, tunnel); err != nil {
		return err
	}
	if err := affected(s.DB(ctx).Exec(ctx, `UPDATE named_tunnels SET enrollment_hash=NULL,enrollment_generation=NULL,enrollment_expires=NULL,session_hash=NULL,
		expires_at=NULL,revoked_at=clock_timestamp(),generation=generation+1,consented_bindings='{}'
		WHERE workspace_id=$1 AND id=$2`, ws, tunnel)); err != nil {
		return err
	}
	_, err := s.DB(ctx).Exec(ctx, `DELETE FROM tunnel_connect_receipts WHERE workspace_id=$1 AND tunnel_id=$2`, ws, tunnel)
	return err
}

func (s *Store) requireNamedTunnel(ctx context.Context, ws, id string) error {
	var found bool
	err := s.DB(ctx).QueryRow(ctx, `SELECT EXISTS(SELECT FROM named_tunnels WHERE workspace_id=$1 AND id=$2)`, ws, id).Scan(&found)
	if err == nil && !found {
		return ErrNotFound
	}
	return err
}

func (s *Store) TunnelBindings(ctx context.Context, ws, tunnel string, p PageParams) (api.Page[api.TunnelBinding], error) {
	if err := s.requireNamedTunnel(ctx, ws, tunnel); err != nil {
		return api.Page[api.TunnelBinding]{}, err
	}
	limit := p.limit()
	rows, err := queryAll[api.TunnelBinding](ctx, s.DB(ctx), `SELECT id,name,local_url,method,action,source_id,source_revision,revoked_at,allowed_headers FROM tunnel_bindings WHERE workspace_id=$1 AND tunnel_id=$2 AND ($3::uuid IS NULL OR id<$3) ORDER BY id DESC LIMIT $4`, ws, tunnel, nullable(p.Cursor), limit+1)
	return page(rows, limit, func(row api.TunnelBinding) string { return row.ID }), err
}

func (s *Store) TunnelBinding(ctx context.Context, ws, tunnel, id string) (*api.TunnelBinding, error) {
	return queryOne[api.TunnelBinding](ctx, s.DB(ctx), `SELECT id,name,local_url,method,action,source_id,source_revision,revoked_at,allowed_headers
		FROM tunnel_bindings WHERE workspace_id=$1 AND tunnel_id=$2 AND id=$3 AND revoked_at IS NULL FOR SHARE`, ws, tunnel, id)
}

func (s *Store) CreateTunnelBinding(ctx context.Context, ws, tunnel string, b api.TunnelBinding) (*api.TunnelBinding, error) {
	if err := s.lockTunnelChange(ctx, ws, tunnel); err != nil {
		return nil, err
	}
	return queryOne[api.TunnelBinding](ctx, s.DB(ctx), `INSERT INTO tunnel_bindings(workspace_id,tunnel_id,id,name,local_url,method,action,source_id,source_revision,allowed_headers)
		SELECT $1,$2,$3,$4,$5,$6,$7,$8,$9,$10
		WHERE (SELECT count(*) FROM tunnel_bindings WHERE workspace_id=$1 AND tunnel_id=$2 AND revoked_at IS NULL)<16
		RETURNING id,name,local_url,method,action,source_id,source_revision,revoked_at,allowed_headers`, ws, tunnel, ids.New(), b.Name, b.LocalURL, b.Method, b.Action, b.SourceID, b.SourceRevision, b.AllowedHeaders)
}

func (s *Store) RevokeTunnelBinding(ctx context.Context, ws, tunnel, id string) error {
	if err := s.lockTunnelChange(ctx, ws, tunnel); err != nil {
		return err
	}
	if err := affected(s.DB(ctx).Exec(ctx, `UPDATE tunnel_bindings SET revoked_at=clock_timestamp()
		WHERE workspace_id=$1 AND tunnel_id=$2 AND id=$3 AND revoked_at IS NULL`, ws, tunnel, id)); err != nil {
		return err
	}
	_, err := s.DB(ctx).Exec(ctx, `UPDATE deliveries SET status='cancelled',completed_at=clock_timestamp()
		WHERE workspace_id=$1 AND tunnel_id=$2 AND tunnel_binding_id=$3 AND trigger='tunnel' AND status='pending'`, ws, tunnel, id)
	return err
}

type TunnelAuthority struct {
	Current         bool `db:"current_lease"`
	WorkspaceID, ID string
	Generation      int64
	DispatchUntil   *time.Time
	Ready           bool
}

func (s *Store) ConnectTunnel(ctx context.Context, id, token string, in api.TunnelConnect) (*TunnelAuthority, api.TunnelLease, bool, error) {
	q := s.DB(ctx)
	if err := s.checkExecution(ctx, q); err != nil {
		return nil, api.TunnelLease{}, false, err
	}
	a, err := queryOne[TunnelAuthority](ctx, q, `SELECT workspace_id,id,generation,dispatch_until,coalesce(expires_at>clock_timestamp(),false) AS current_lease,
		NOT coalesce(dispatch_until>clock_timestamp(),false) AS ready FROM named_tunnels
		WHERE id=$1 AND enrollment_hash=$2 AND enrollment_expires>clock_timestamp() AND revoked_at IS NULL
        AND enrollment_generation=(SELECT coalesce(generation,bootstrap_generation) FROM execution_cutover) FOR UPDATE`, id, featureDigest(token))
	if err != nil {
		return nil, api.TunnelLease{}, false, err
	}
	encoded, err := json.Marshal(in)
	if err != nil {
		return nil, api.TunnelLease{}, false, err
	}
	nonceHash, requestHash := featureDigest(in.Nonce), featureDigest(string(encoded))
	var previous int64
	var previousHash string
	var expiry time.Time
	var installation string
	err = q.QueryRow(ctx, `SELECT r.generation,r.request_hash,t.expires_at,t.execution_generation FROM tunnel_connect_receipts r
		JOIN named_tunnels t ON (t.workspace_id,t.id)=(r.workspace_id,r.tunnel_id)
		WHERE r.workspace_id=$1 AND r.tunnel_id=$2 AND r.nonce_hash=$3`, a.WorkspaceID, id, nonceHash).Scan(&previous, &previousHash, &expiry, &installation)
	if err == nil {
		if previous != a.Generation || previousHash != requestHash {
			return nil, api.TunnelLease{}, false, ErrTunnelLease
		}
		return a, api.TunnelLease{Token: tunnelSessionToken(token, id, nonceHash, previous), Generation: previous, ExpiresAt: expiry, InstallationGeneration: installation}, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, api.TunnelLease{}, false, err
	}
	if in.ExpectedGeneration != 0 && in.ExpectedGeneration != a.Generation {
		return nil, api.TunnelLease{}, false, ErrTunnelLease
	}
	if a.Current && !in.Takeover {
		return nil, api.TunnelLease{}, false, ErrTunnelSessionActive
	}

	if !a.Ready {
		return nil, api.TunnelLease{}, false, ErrTunnelDispatchActive
	}
	bindings := make([]string, 0, len(in.Bindings))
	seen := map[string]bool{}
	for _, c := range in.Bindings {
		b, err := s.TunnelBinding(ctx, a.WorkspaceID, id, c.ID)
		if err != nil {
			return nil, api.TunnelLease{}, false, err
		}
		headers, err := outbound.AgentConsentHeaders(c.AllowedHeaders)
		if err != nil || !slices.Equal(headers, b.AllowedHeaders) || seen[c.ID] || c.LocalURL != b.LocalURL || c.Method != b.Method || c.Action != b.Action || c.SourceID != b.SourceID {
			return nil, api.TunnelLease{}, false, ErrDestinationBinding
		}
		seen[c.ID] = true
		bindings = append(bindings, c.ID)
	}
	gen, err := currentExecutionGeneration(ctx, q)
	if err != nil {
		return nil, api.TunnelLease{}, false, err
	}
	if err := affected(q.Exec(ctx, `INSERT INTO tunnel_connect_receipts(workspace_id,tunnel_id,nonce_hash,request_hash,generation)
		SELECT $1,$2,$3,$4,$5 WHERE (SELECT count(*) FROM tunnel_connect_receipts WHERE workspace_id=$1 AND tunnel_id=$2)<4096`,
		a.WorkspaceID, id, nonceHash, requestHash, a.Generation+1)); err != nil {
		if errors.Is(err, ErrNotFound) {
			err = ErrFeatureBudget
		}
		return nil, api.TunnelLease{}, false, err
	}
	lease := api.TunnelLease{InstallationGeneration: gen, Token: tunnelSessionToken(token, id, nonceHash, a.Generation+1)}
	err = q.QueryRow(ctx, `UPDATE named_tunnels SET session_hash=$3,generation=generation+1,
		expires_at=least(enrollment_expires,clock_timestamp()+make_interval(secs=>$4)),dispatch_until=NULL,
		consented_bindings=$5,execution_generation=$6 WHERE workspace_id=$1 AND id=$2 RETURNING generation,expires_at`,
		a.WorkspaceID, id, featureDigest(lease.Token), tunnelLeaseSeconds, bindings, gen).Scan(&lease.Generation, &lease.ExpiresAt)
	return a, lease, err == nil, err
}

func tunnelSessionToken(enrollment, id, nonceHash string, generation int64) string {
	mac := hmac.New(sha256.New, []byte(enrollment))
	_, _ = mac.Write([]byte(featureDigest("named-tunnel-session-v1", id, nonceHash, strconv.FormatInt(generation, 10))))
	encoding := base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)
	return "we_agent_" + encoding.EncodeToString(mac.Sum(nil))
}

func (s *Store) ActiveTunnel(ctx context.Context, id, token string, generation int64) (*TunnelAuthority, error) {
	q := s.DB(ctx)
	if err := s.checkExecution(ctx, q); err != nil {
		return nil, err
	}
	a, err := queryOne[TunnelAuthority](ctx, q, `SELECT t.workspace_id,t.id,t.generation,t.dispatch_until,t.expires_at>clock_timestamp() AS current_lease,
		NOT coalesce(t.dispatch_until>clock_timestamp(),false) AS ready FROM named_tunnels t CROSS JOIN execution_cutover e
		WHERE t.id=$1 AND t.session_hash=$2 AND t.generation=$3 AND t.revoked_at IS NULL
		AND t.execution_generation=coalesce(e.generation,e.bootstrap_generation) FOR UPDATE OF t`, id, featureDigest(token), generation)
	if errors.Is(err, ErrNotFound) {
		return nil, ErrTunnelLease
	}
	if err == nil && !a.Current {
		return nil, ErrTunnelExpired
	}
	return a, err
}

func (s *Store) CheckTunnelDispatch(ctx context.Context, a *TunnelAuthority, in api.TunnelDispatchCheck) error {
	var allowed bool
	err := s.DB(ctx).QueryRow(ctx, `SELECT EXISTS(SELECT FROM delivery_attempts a
		JOIN deliveries d ON (d.workspace_id,d.id)=(a.workspace_id,a.delivery_id)
		JOIN tunnel_bindings b ON (b.workspace_id,b.id)=(d.workspace_id,d.tunnel_binding_id)
		JOIN named_tunnels t ON (t.workspace_id,t.id)=(d.workspace_id,d.tunnel_id)
		WHERE a.workspace_id=$1 AND t.id=$2 AND a.id=$3 AND t.execution_generation=$4
		AND a.status='running' AND a.lease_expires_at>clock_timestamp()
		AND a.worker_id=$5 AND t.dispatch_until>clock_timestamp() AND b.revoked_at IS NULL)`,
		a.WorkspaceID, a.ID, in.AttemptID, in.InstallationGeneration, a.worker()).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrTunnelLease
	}
	return nil
}

const tunnelJobFields = `d.id,d.tunnel_binding_id AS binding_id,d.status,d.created_at,
	a.id AS attempt_id,a.protected_response_status AS response_status`
const tunnelJobFrom = ` FROM deliveries d LEFT JOIN LATERAL (
	SELECT a.id,a.protected_response_status FROM delivery_attempts a
	WHERE (a.workspace_id,a.delivery_id)=(d.workspace_id,d.id) AND a.transmission_reserved_at IS NOT NULL
	ORDER BY a.attempt DESC LIMIT 1
) a ON true`

func (s *Store) TunnelJobs(ctx context.Context, ws, tunnel string, p PageParams) (api.Page[api.TunnelJob], error) {
	if err := s.requireNamedTunnel(ctx, ws, tunnel); err != nil {
		return api.Page[api.TunnelJob]{}, err
	}
	limit := p.limit()
	rows, err := queryAll[api.TunnelJob](ctx, s.DB(ctx), `SELECT `+tunnelJobFields+tunnelJobFrom+` WHERE d.workspace_id=$1 AND d.tunnel_id=$2 AND d.trigger='tunnel' AND ($3::uuid IS NULL OR d.id<$3) ORDER BY d.id DESC LIMIT $4`, ws, tunnel, nullable(p.Cursor), limit+1)
	return page(rows, limit, func(row api.TunnelJob) string { return row.ID }), err
}

func (s *Store) BeginTunnelJob(ctx context.Context, ws, tunnel, binding, action, event, key string, actor ExecutionActor) (*api.TunnelJob, bool, error) {
	q := s.DB(ctx)
	if err := s.checkExecution(ctx, q); err != nil {
		return nil, false, err
	}
	if err := featureLock(ctx, q, ws); err != nil {
		return nil, false, err
	}
	// Lock the tunnel before its bindings at admission, revocation and poll.
	var active bool
	err := q.QueryRow(ctx, `SELECT revoked_at IS NULL FROM named_tunnels WHERE workspace_id=$1 AND id=$2 FOR SHARE`, ws, tunnel).Scan(&active)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !active) {
		return nil, false, ErrNotFound
	}
	if err != nil {
		return nil, false, err
	}
	b, err := s.TunnelBinding(ctx, ws, tunnel, binding)
	if err != nil {
		return nil, false, err
	}
	if b.Action != action {
		return nil, false, ErrDestinationBinding
	}
	scope, sourceScope := "tunnels:execute", "tests:read"
	if b.Action != "execute" {
		scope, sourceScope = "tunnels:mirror", "events:read"
	}
	if err := liveExecutionActor(ctx, q, ws, actor, scope, sourceScope); err != nil {
		return nil, false, err
	}
	hash, keyHash := featureDigest(tunnel, binding, event), featureDigest(key)
	var prev, priorHash string
	err = q.QueryRow(ctx, `SELECT id,request_hash FROM tunnel_jobs WHERE workspace_id=$1 AND actor_kind=$2 AND actor_id=$3 AND start_hash=$4`,
		ws, actor.Kind, actor.ID, keyHash).Scan(&prev, &priorHash)
	if err == nil {
		if hash != priorHash {
			return nil, false, ErrEffectKeyConflict
		}
		job, err := queryOne[api.TunnelJob](ctx, q, `SELECT `+tunnelJobFields+tunnelJobFrom+` WHERE d.workspace_id=$1 AND d.id=$2`, ws, prev)
		return job, false, err
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, err
	}
	var count int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM deliveries WHERE workspace_id=$1 AND trigger='tunnel'
		AND created_at>clock_timestamp()-interval '1 minute'`, ws).Scan(&count); err != nil {
		return nil, false, err
	}
	var outstanding int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM deliveries WHERE workspace_id=$1 AND trigger='tunnel' AND (status IN ('pending','running') OR (status='held' AND updated_at>clock_timestamp()-interval '24 hours'))`, ws).Scan(&outstanding); err != nil {
		return nil, false, err
	}
	if outstanding >= 1000 {
		return nil, false, ErrFeatureBudget
	}
	if count >= 60 {
		return nil, false, ErrFeatureBudget
	}
	var version *time.Time
	if b.Action == "execute" {
		tc, err := s.GetTestCase(ctx, ws, b.SourceID)
		if err != nil {
			return nil, false, err
		}
		if event != "" || !validLocalTest(tc, b) {
			return nil, false, ErrDestinationBinding
		}
		version = &tc.UpdatedAt
	} else {
		ev, err := s.GetEvent(ctx, ws, event)
		if err != nil {
			return nil, false, err
		}
		if !validMirror(ev, b) {
			return nil, false, ErrDestinationBinding
		}
	}
	gen, err := currentExecutionGeneration(ctx, q)
	if err != nil {
		return nil, false, err
	}
	id := ids.New()
	job, err := queryOne[api.TunnelJob](ctx, q, `INSERT INTO deliveries(id,workspace_id,tunnel_id,tunnel_binding_id,trigger,status,max_attempts,next_attempt_at,deadline_at)
		VALUES ($1,$2,$3,$4,'tunnel','pending',1,clock_timestamp(),clock_timestamp()+interval '5 minutes')
		RETURNING id,tunnel_binding_id AS binding_id,status,created_at,NULL::uuid AS attempt_id,NULL::int AS response_status`, id, ws, tunnel, binding)
	if err != nil {
		return nil, false, err
	}
	_, err = q.Exec(ctx, `INSERT INTO tunnel_jobs(workspace_id,id,actor_kind,actor_id,session_id,generation,start_hash,request_hash,source_event_id,source_version)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, ws, id, actor.Kind, actor.ID, nullable(actor.Session), gen, keyHash, hash, nullable(event), version)
	return job, true, err
}

func validLocalTest(tc *api.TestCase, b *api.TunnelBinding) bool {
	return b.SourceRevision != nil && b.SourceRevision.Equal(tc.UpdatedAt) && tc.SourceEventID == nil && tc.Signing == nil && tc.Target.Type == "url" && tc.Target.URL == b.LocalURL &&
		tc.Request.Method == b.Method && tc.Request.Query == "" && (tc.Request.Path == "" || tc.Request.Path == "/")
}

func validMirror(e *EventRow, b *api.TunnelBinding) bool {
	return e.EndpointID != nil && *e.EndpointID == b.SourceID && e.Accepted && len(e.Body) == e.BodySize && e.Method == b.Method &&
		e.Origin != "self_return"
}

func (s *Store) CancelTunnelJob(ctx context.Context, ws, tunnel, id string) error {
	return affected(s.DB(ctx).Exec(ctx, `UPDATE deliveries SET status='cancelled',completed_at=clock_timestamp()
		WHERE workspace_id=$1 AND tunnel_id=$2 AND id=$3 AND trigger='tunnel' AND status='pending'`, ws, tunnel, id))
}

func (s *Store) tunnelRequest(ctx context.Context, ws string, b *api.TunnelBinding, event string, version *time.Time) (*api.TunnelDispatch, error) {
	out := &api.TunnelDispatch{Binding: api.TunnelConsent{ID: b.ID, LocalURL: b.LocalURL, Method: b.Method, Action: b.Action, SourceID: b.SourceID, AllowedHeaders: b.AllowedHeaders}}
	var headers []api.Header
	var body []byte
	if b.Action == "execute" {
		var current time.Time
		err := s.DB(ctx).QueryRow(ctx, `SELECT updated_at FROM test_cases WHERE workspace_id=$1 AND id=$2 FOR SHARE`, ws, b.SourceID).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrDestinationBinding
		}
		if err != nil {
			return nil, err
		}
		if version == nil || !current.Equal(*version) {
			return nil, ErrDestinationBinding
		}
		tc, err := s.GetTestCase(ctx, ws, b.SourceID)
		if err != nil {
			return nil, err
		}
		if !validLocalTest(tc, b) {
			return nil, ErrDestinationBinding
		}
		body = []byte(tc.Request.Body)
		if tc.Request.BodyEncoding == "base64" {
			body, err = base64.StdEncoding.DecodeString(tc.Request.Body)
			if err != nil {
				return nil, ErrDestinationBinding
			}
		}
		headers = tc.Request.Headers
		out.Assertions = tc.Assertions
	} else {
		var endpoint string
		err := s.DB(ctx).QueryRow(ctx, `SELECT id FROM endpoints WHERE workspace_id=$1 AND id=$2 AND archived_at IS NULL FOR SHARE`, ws, b.SourceID).Scan(&endpoint)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrDestinationBinding
		}
		if err != nil {
			return nil, err
		}
		var evID string
		err = s.DB(ctx).QueryRow(ctx, `SELECT id FROM events WHERE workspace_id=$1 AND id=$2 FOR KEY SHARE`, ws, event).Scan(&evID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrDestinationBinding
		}
		if err != nil {
			return nil, err
		}
		e, err := s.GetEvent(ctx, ws, event)
		if err != nil {
			return nil, err
		}
		if !validMirror(e, b) {
			return nil, ErrDestinationBinding
		}
		e.Project(e.Redaction)
		body, headers = e.Body, e.Headers
	}
	if len(body) > 64<<10 || s.dataCredentials.ContainsOutputCredential(string(body)) {
		return nil, ErrDestinationBinding
	}
	// Capture output uses the authorized projection. Retain safe repeated
	// headers without forwarding platform credentials or changing the target.
	totalHeaderBytes := 0
	for _, h := range s.dataCredentials.WithHeaderCookies(headers).PublicHeaders(headers) {
		if !outbound.AgentHeaderAllowed(h.Name, h.Value, b.AllowedHeaders) || h.Sensitive {
			continue
		}
		if strings.EqualFold(h.Name, "Content-Type") {
			if out.ContentType == "" {
				if _, _, err := mime.ParseMediaType(h.Value); err == nil && len(h.Value) <= 1024 {
					out.ContentType = strings.TrimSpace(h.Value)
				}
			}
			continue
		}
		if b.Action == "return" {
			continue
		} // The designated route binds only content type and bytes.
		totalHeaderBytes += len(h.Name) + len(h.Value)
		if totalHeaderBytes > 16<<10 || len(out.Headers) >= 100 {
			return nil, ErrDestinationBinding
		}
		out.Headers = append(out.Headers, h)
	}

	out.Body = body
	return out, nil
}

func (s *Store) PollTunnel(ctx context.Context, a *TunnelAuthority, policy *outbound.Policy) (*api.TunnelDispatch, error) {
	q := s.DB(ctx)
	tx := q.(pgx.Tx)
	var expires time.Time
	err := q.QueryRow(ctx, `UPDATE named_tunnels SET expires_at=least(enrollment_expires,clock_timestamp()+make_interval(secs=>$3))
		WHERE workspace_id=$1 AND id=$2 AND enrollment_expires>clock_timestamp() RETURNING expires_at`, a.WorkspaceID, a.ID, tunnelLeaseSeconds).Scan(&expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTunnelLease
	}
	if err != nil || !a.Ready {
		return nil, err
	}
	// Acquire capacity before locking a delivery, the same order as the worker.
	slots, err := workspaceClaimSlots(ctx, tx, a.WorkspaceID)
	if err != nil || slots == 0 {
		return nil, err
	}
	var id, binding, event, generation string
	var actor ExecutionActor
	var version *time.Time
	err = q.QueryRow(ctx, `SELECT d.id,d.tunnel_binding_id,coalesce(j.source_event_id::text,''),j.source_version,j.generation,
			j.actor_kind,j.actor_id,coalesce(j.session_id::text,'')
		FROM deliveries d JOIN tunnel_jobs j ON (j.workspace_id,j.id)=(d.workspace_id,d.id)
		JOIN named_tunnels t ON (t.workspace_id,t.id)=(d.workspace_id,d.tunnel_id)
		WHERE d.workspace_id=$1 AND d.tunnel_id=$2 AND d.trigger='tunnel' AND d.status='pending'
		AND d.deadline_at>clock_timestamp() AND d.tunnel_binding_id=ANY(t.consented_bindings)
		AND NOT EXISTS(SELECT FROM delivery_upgrade_holds h WHERE h.delivery_id=d.id AND h.settled_at IS NULL)
		ORDER BY d.id LIMIT 1 FOR NO KEY UPDATE OF d SKIP LOCKED`, a.WorkspaceID, a.ID).
		Scan(&id, &binding, &event, &version, &generation, &actor.Kind, &actor.ID, &actor.Session)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	gen, err := currentExecutionGeneration(ctx, q)
	if err != nil {
		return nil, err
	}
	b, err := s.TunnelBinding(ctx, a.WorkspaceID, a.ID, binding)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	scope, sourceScope := "tunnels:execute", "tests:read"
	if b != nil && b.Action != "execute" {
		scope, sourceScope = "tunnels:mirror", "events:read"
	}
	if err == nil && gen == generation {
		err = liveExecutionActor(ctx, q, a.WorkspaceID, actor, scope, sourceScope)
	}
	var dispatch *api.TunnelDispatch
	if err == nil && gen == generation {
		dispatch, err = s.tunnelRequest(ctx, a.WorkspaceID, b, event, version)
	}
	if dispatch == nil {
		if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrExecutionApproval) &&
			!errors.Is(err, ErrDestinationBinding) && !errors.Is(err, ErrProtectedCapture) {
			return nil, err
		}
		return nil, s.CancelTunnelJob(ctx, a.WorkspaceID, a.ID, id)
	}
	if b.Action == "return" {
		grant, err := policy.ReturnGrant(b.LocalURL)
		if err != nil || s.selfReturnEndpoint(b.LocalURL) == "" {
			return nil, s.CancelTunnelJob(ctx, a.WorkspaceID, a.ID, id)
		}
		dispatch.ReturnPolicy = grant
	}
	// Roll back both charges together on denial. A spent root is terminal;
	// workspace throttling remains retryable and leaves the job pending.
	err = s.Tx(ctx, func(charge pgx.Tx) error {
		if event != "" {
			if err := chargeExecutionRoot(ctx, charge, &ClaimedDelivery{WorkspaceID: a.WorkspaceID, EventID: event}); err != nil {
				return err
			}
		}
		return chargeWorkspaceTransmission(ctx, charge, a.WorkspaceID, 0)
	})
	if errors.Is(err, ErrRootBudget) {
		return nil, affected(q.Exec(ctx, `UPDATE deliveries SET status='cancelled',completed_at=clock_timestamp(),updated_at=clock_timestamp(),last_error_kind='budget'
			WHERE workspace_id=$1 AND id=$2 AND status='pending'`, a.WorkspaceID, id))
	}
	if err != nil {
		return nil, err
	}
	if err := liveExecutionActor(ctx, q, a.WorkspaceID, actor, scope, sourceScope); err != nil {
		return nil, err
	}
	var until time.Time
	err = q.QueryRow(ctx, `UPDATE named_tunnels SET dispatch_until=clock_timestamp()+make_interval(secs=>$3)
		WHERE workspace_id=$1 AND id=$2 AND expires_at>clock_timestamp()+make_interval(secs=>$3)
		RETURNING dispatch_until`, a.WorkspaceID, a.ID, tunnelDispatchSeconds).Scan(&until)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTunnelLease
	}
	if err != nil {
		return nil, err
	}
	if _, err := q.Exec(ctx, `SELECT set_config('wrongendpoint.effect_claim','1',true)`); err != nil {
		return nil, err
	}
	if err := affected(q.Exec(ctx, `UPDATE deliveries SET status='running',attempt_count=1,lease_owner=$2,lease_expires_at=$3,updated_at=clock_timestamp()
		WHERE id=$1 AND workspace_id=$4 AND deadline_at>clock_timestamp() AND status='pending'`, id, a.worker(), until, a.WorkspaceID)); err != nil {
		return nil, err
	}
	dispatch.JobID, dispatch.AttemptID, dispatch.Generation = id, ids.New(), a.Generation
	dispatch.InstallationGeneration, dispatch.ExpiresAt = gen, until
	_, err = q.Exec(ctx, `INSERT INTO delivery_attempts(id,workspace_id,delivery_id,attempt,status,worker_id,lease_expires_at,
		transmission_reserved_at,transmission_revision,transmission_protected)
		VALUES ($1,$2,$3,1,'running',$4,$5,clock_timestamp(),$6,true)`, dispatch.AttemptID, a.WorkspaceID, id, a.worker(), until, a.Generation)
	if err != nil {
		return nil, err
	}
	if b.Action == "return" {
		ep := s.selfReturnEndpoint(b.LocalURL)
		u, err := url.Parse(b.LocalURL)
		if err != nil || ep == "" {
			return nil, ErrDestinationBinding
		}
		dispatch.ReturnEnvelope = ids.Token(32)
		r := ReturnRequest{Endpoint: ep, Host: strings.ToLower(u.Host), Method: b.Method, ContentType: dispatch.ContentType, Body: dispatch.Body, Envelope: dispatch.ReturnEnvelope}
		if err := s.writeTunnelReturn(ctx, tx, a, dispatch.AttemptID, gen, until, r); err != nil {
			return nil, err
		}
	}
	return dispatch, nil

}

func (a *TunnelAuthority) worker() string {
	return "tunnel:" + a.ID + ":" + strconv.FormatInt(a.Generation, 10)
}

func (s *Store) ReportTunnel(ctx context.Context, a *TunnelAuthority, id string, result api.TunnelResult) error {
	q := s.DB(ctx)
	var valid int
	err := q.QueryRow(ctx, `SELECT 1 FROM deliveries d JOIN delivery_attempts a ON (a.workspace_id,a.delivery_id)=(d.workspace_id,d.id)
		WHERE d.workspace_id=$1 AND d.tunnel_id=$2 AND d.id=$3 AND d.trigger='tunnel' AND d.status='running'
		AND d.lease_owner=$4 AND a.id=$5 AND a.worker_id=$4 AND a.transmission_revision=$6
		AND d.lease_expires_at>clock_timestamp() FOR NO KEY UPDATE OF d`, a.WorkspaceID, a.ID, id, a.worker(), result.AttemptID, a.Generation).Scan(&valid)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrTunnelLease
	}
	if err != nil {
		return err
	}
	o := AttemptOutcome{Status: "failed", NextStatus: "dead", ErrorKind: "assertion", ProtectedRequest: true}
	switch result.Outcome {
	case "succeeded":
		o.Status, o.NextStatus, o.ErrorKind = "succeeded", "succeeded", ""
	case "ambiguous":
		o.NextStatus, o.ErrorKind = "held", "ambiguous"
	case "denied":
		o.NextStatus, o.ErrorKind = "cancelled", "config"
	}
	if result.ResponseStatus >= 100 {
		o.ResponseStatus = &result.ResponseStatus
	}
	applied, err := s.CompleteAttempt(ctx, &ClaimedDelivery{WorkspaceID: a.WorkspaceID, ID: id, Trigger: "tunnel", Attempt: 1, AttemptID: result.AttemptID}, a.worker(), o)
	if err != nil {
		return err
	}
	if !applied {
		return ErrTunnelLease
	}
	return affected(q.Exec(ctx, `UPDATE named_tunnels SET dispatch_until=NULL WHERE workspace_id=$1 AND id=$2`, a.WorkspaceID, a.ID))
}

func (s *Store) AbandonTunnelHold(ctx context.Context, ws, tunnel, id string) (string, error) {
	var attempt string
	err := s.DB(ctx).QueryRow(ctx, `UPDATE deliveries x SET status='cancelled',completed_at=clock_timestamp(),
		updated_at=clock_timestamp(),last_error_kind='abandoned',last_error='outcome remains unknown'
		WHERE x.workspace_id=$1 AND x.tunnel_id=$2 AND x.id=$3 AND x.trigger='tunnel'
		AND x.status='held' AND NOT EXISTS(SELECT FROM delivery_attempts a WHERE a.delivery_id=x.id AND a.lease_expires_at>clock_timestamp())
		RETURNING coalesce((SELECT id::text FROM delivery_attempts a WHERE a.delivery_id=x.id
			AND a.transmission_reserved_at IS NOT NULL ORDER BY attempt DESC LIMIT 1),'')`, ws, tunnel, id).Scan(&attempt)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return attempt, mapErr(err)
}
