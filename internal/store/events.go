package store

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/apet97/wrongendpoint/internal/redact"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/signature"
	"github.com/apet97/wrongendpoint/pkg/api"
)

const eventCols = `ev.id, ev.source, ev.endpoint_id, ev.mock_id, ev.mock_rule_id, ev.origin, ev.received_at, ev.method, ev.path, ev.query,
	ev.content_type, ev.body_size, ev.remote_addr, ev.host, ev.proto, ev.tls, ev.user_agent, ev.request_id, ev.verification_status,
	ev.schema_status, ev.accepted, ev.response_status, ev.response_delay_ms, ev.route_count,ev.sealed_meta, (ev.sealed_meta IS NOT NULL) AS payload_sealed`

// Once a replay source's approved retention ends, project it as unavailable
// while the janitor waits for any other delivery to release its payload.
const sequenceEvidenceVisible = `NOT EXISTS(SELECT FROM sequence_replay_items seq
	WHERE (seq.workspace_id,seq.event_id)=(ev.workspace_id,ev.id) AND seq.expires_at<=statement_timestamp())`

type EventRow struct {
	InternalWorkflow      bool
	ExchangeBytes         int
	AdmittedAt            *time.Time
	ResponseSettleBy      *time.Time
	Exchange              *api.CaptureExchange
	ExchangeResponseState *string
	CaptureEligibility    *string
	CaptureToken          string
	Redaction             api.Redaction
	api.Event
	WorkspaceID          string
	Headers              []api.Header
	Body                 []byte
	Verification         *signature.Outcome
	SchemaErrors         []string
	SealedMeta           []byte
	SealedDetails        []byte
	ActorUserID          string
	ActorKind            string
	ActorID              string
	VerificationRevision *int64
	ExecutionRootID      string
	ExecutionParentID    string
	ExecutionRootOrigin  string
	executionApproval    *string
}

// Project replaces original values and derived metadata before ad hoc evaluation.
func (ev *EventRow) Project(cfg api.Redaction) {
	ev.Headers, _ = redact.Headers(ev.Headers, cfg.Headers)
	ev.Query = redact.RawQuery(ev.Query)
	ev.Body, _, _ = redact.Body(ev.Body, cfg)
	ev.BodySize = len(ev.Body)
	for i, h := range ev.Headers {
		switch strings.ToLower(h.Name) {
		case "content-type":
			ev.ContentType = h.Value
		case "content-length":
			if h.Value != redact.Mask {
				ev.Headers[i].Value = strconv.Itoa(len(ev.Body))
			}
		}
	}
	ev.VerificationStatus = ""
	ev.SchemaStatus = ""
	ev.SchemaErrors = nil
	ev.Verification = nil
}

func (e *EventRow) Input() *rules.Input {
	h := make([][2]string, len(e.Headers))
	for i, x := range e.Headers {
		h[i] = [2]string{x.Name, x.Value}
	}
	endpointID := ""
	if e.EndpointID != nil {
		endpointID = *e.EndpointID
	}
	return &rules.Input{
		Method: e.Method, Path: e.Path, RawQuery: e.Query, ContentType: e.ContentType, Headers: h, Body: e.Body,
		EventID: e.ID, EndpointID: endpointID, ReceivedAt: e.ReceivedAt, Verification: e.VerificationStatus,
	}
}

type NewDelivery struct {
	Sequence           bool
	NotBefore          time.Time
	SequenceOffset     time.Duration
	Gateway            *GatewayAdmission
	executionApproval  *string
	DestinationVersion *int64
	ReplayProjection   *api.Redaction
	InheritOverride    bool
	ReleaseOriginal    bool
	ID                 string
	EventID            string
	DestinationID      string
	RouteID            *string
	ReplayID           *string
	SourceDeliveryID   *string
	Trigger            string
	MaxAttempts        int
	DeadlineAt         time.Time
	Transform          *rules.Transform
	Override           *RequestOverride
	BodyOverride       []byte
}

type RequestOverride struct {
	Method        string       `json:"method,omitempty"`
	SetHeaders    []api.Header `json:"set_headers,omitempty"`
	RemoveHeaders []string     `json:"remove_headers,omitempty"`
	HasBody       bool         `json:"has_body,omitempty"`
}

func queueEvent(b *pgx.Batch, e *EventRow, searchText string) {
	if e.Headers == nil {
		e.Headers = []api.Header{}
	}
	if e.Body == nil {
		e.Body = []byte{}
	}
	b.Queue(`INSERT INTO events (id, workspace_id, source, endpoint_id, mock_id, mock_rule_id, origin, received_at, method, path, query,
		headers, body, body_size, search_text, content_type, remote_addr, host, proto, tls, user_agent, request_id, verification_status,
		verification, schema_status, schema_errors, accepted, response_status, response_delay_ms, route_count,sealed_meta,sealed_details,initiating_actor_kind,initiating_actor_id,verification_revision,
		execution_root_id,execution_parent_id,execution_root_origin,execution_approval,exchange,exchange_response_state,capture_eligibility,exchange_bytes,admitted_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29, $30,$31,$32,$33,$34,$35,$36,$37,$38,$39,$40,$41,$42,$43,$44)
		RETURNING admitted_at,response_settle_by`,
		e.ID, e.WorkspaceID, e.Source, e.EndpointID, e.MockID, e.MockRuleID, e.Origin, e.ReceivedAt, e.Method, e.Path, e.Query,
		e.Headers, e.Body, e.BodySize, searchText, e.ContentType, e.RemoteAddr, e.Host, e.Proto, e.TLS, e.UserAgent, e.RequestID,
		e.VerificationStatus, e.Verification, e.SchemaStatus, e.SchemaErrors, e.Accepted, e.ResponseStatus, e.ResponseDelayMs, e.RouteCount, e.SealedMeta, e.SealedDetails, nullable(e.ActorKind), nullable(e.ActorID), e.VerificationRevision,
		nullable(e.ExecutionRootID), nullable(e.ExecutionParentID), nullable(e.ExecutionRootOrigin), e.executionApproval, e.Exchange, e.ExchangeResponseState, e.CaptureEligibility, e.ExchangeBytes, e.AdmittedAt).
		QueryRow(func(row pgx.Row) error { return row.Scan(&e.AdmittedAt, &e.ResponseSettleBy) })
}

func QueueDelivery(b *pgx.Batch, ws string, d NewDelivery) {
	const insert = `INSERT INTO deliveries (id, workspace_id, event_id, destination_id, route_id, replay_id, source_delivery_id, trigger, status,
        max_attempts, next_attempt_at, deadline_at, transform, destination_version, replay_projection,release_original,execution_approval,sequence_replay_item,request_override,body_override) `
	const values = `$1,$2,$3,$4,$5,$6,$7,$8,'pending',$9,coalesce($16::timestamptz,now()),$10,$11,$12,$13,$14,$15,CASE WHEN $17::bool THEN $1::uuid END`
	var notBefore *time.Time
	if !d.NotBefore.IsZero() {
		notBefore = &d.NotBefore
	}
	args := []any{d.ID, ws, d.EventID, d.DestinationID, d.RouteID, d.ReplayID, d.SourceDeliveryID, d.Trigger, d.MaxAttempts, d.DeadlineAt, d.Transform, d.DestinationVersion, d.ReplayProjection, d.ReleaseOriginal, d.executionApproval, notBefore, d.Sequence}
	if d.InheritOverride {
		// Copy large replacement bodies in PostgreSQL. A vanished source must
		// roll back the replay instead of falling back to the capture.
		b.Queue(insert+"SELECT "+values+`,request_override,body_override FROM deliveries
            WHERE workspace_id=$2 AND id=$7 AND event_id=$3 FOR SHARE`, args...).Exec(func(tag pgconn.CommandTag) error { return affected(tag, nil) })
		return
	}
	b.Queue(insert+"VALUES ("+values+",$18,$19)", append(args, d.Override, d.BodyOverride)...)

}

func (s *Store) InsertEventWithDeliveries(ctx context.Context, e *EventRow, deliveries []NewDelivery) error {
	return s.Tx(ctx, func(tx pgx.Tx) error {
		p, err := eventWritePolicy(ctx, tx, e)
		if err != nil {
			return err
		}
		return s.writeEvent(ctx, tx, e, deliveries, p.seal)
	})
}

// AdmitEndpointCapture verifies and plans work with the policy and active keys
// protected by the event-write locks. Secret edits advance the workspace
// revision in their transaction, so they serialize against the workspace lock.
func (s *Store) AdmitEndpointCapture(ctx context.Context, e *EventRow, reviewedRevision *int64,
	r *ReturnRequest, decide func(context.Context, CaptureVerification) ([]NewDelivery, error)) error {
	return s.Tx(ctx, func(tx pgx.Tx) error {
		if r != nil {
			if err := s.consumeReturn(ctx, tx, e, r); err != nil {
				return err
			}
		}
		p, err := eventWritePolicy(ctx, tx, e)
		if err != nil {
			return err
		}
		if reviewedRevision != nil && p.approvalRevision != *reviewedRevision {
			return ErrConflict
		}
		if provider := p.verification.Policy.Provider; provider != "" && provider != signature.None {
			p.verification.Keys, err = s.activeEndpointSecrets(ctx, tx, e.WorkspaceID, *e.EndpointID, false)
			if err != nil {
				return err
			}
		}
		e.VerificationRevision, e.AdmittedAt = &p.approvalRevision, &p.verification.At
		for {
			deliveries, err := decide(context.WithValue(ctx, editTxKey{}, tx), p.verification)
			if err != nil {
				return err
			}
			verified := e.Verification != nil && e.Verification.Status == signature.StatusValid && e.Verification.MatchedSecretID != ""
			if !verified && p.endpointExpiry == nil && p.workspaceExpiry == nil {
				return s.writeEvent(ctx, tx, e, deliveries, p.seal)
			}
			attempt, err := tx.Begin(ctx)
			if err != nil {
				return err
			}
			if err := s.writeEvent(ctx, attempt, e, deliveries, p.seal); err != nil {
				return err
			}
			// The insert may have waited on the cross-replica storage budget.
			// Sample database time after the writes and before their commit.
			var current time.Time
			var keyCurrent bool
			var keyID, use string
			var generation int64
			if verified && !p.verification.DiagnosticOnly {
				keyID, generation, use = e.Verification.MatchedSecretID, e.Verification.MatchedSecretGeneration, e.Verification.MatchedSecretUseClass
			}
			err = attempt.QueryRow(ctx, `WITH decision AS MATERIALIZED (SELECT clock_timestamp() AS at)
				SELECT at, $3::uuid IS NULL OR EXISTS(SELECT FROM endpoint_secrets k
				WHERE k.workspace_id=$1 AND k.endpoint_id=$2 AND k.id=$3 AND k.generation=$4 AND k.use_class=$5
				AND coalesce(k.expires_at,'infinity')>decision.at) FROM decision`,
				e.WorkspaceID, e.EndpointID, nullable(keyID), generation, use).Scan(&current, &keyCurrent)
			if err != nil {
				return err
			}
			if p.workspaceExpiry != nil && !p.workspaceExpiry.After(current) {
				return ErrWorkspaceExpired
			}
			if p.endpointExpiry != nil && !p.endpointExpiry.After(current) {
				return ErrEndpointExpired
			}
			signatureCurrent := !verified || e.Verification.Timestamp == nil ||
				current.Unix()-*e.Verification.Timestamp <= int64(e.Verification.Tolerance)
			if keyCurrent && (signatureCurrent || p.verification.DiagnosticOnly) {
				if err := finalizeCaptureAdmission(ctx, attempt, e, current); err != nil {
					return err
				}
				return attempt.Commit(ctx)
			}
			if err := attempt.Rollback(ctx); err != nil {
				return err
			}
			p.verification.At = current
			p.verification.DiagnosticOnly = true
			p.verification.Keys, err = s.activeEndpointSecrets(ctx, tx, e.WorkspaceID, *e.EndpointID, false)
			if err != nil {
				return err
			}
		}
	})
}

// Sample admission after storage and work have been reserved. A slow upload
// or a blocked insert must leave the response writer its settlement window.
func finalizeCaptureAdmission(ctx context.Context, tx pgx.Tx, e *EventRow, decision time.Time) error {
	return tx.QueryRow(ctx, `UPDATE events SET admitted_at=$3,
			response_settle_by=CASE WHEN exchange_response_state='pending' THEN $3::timestamptz+interval '1 minute' END
		WHERE workspace_id=$1 AND id=$2 RETURNING admitted_at,response_settle_by`,
		e.WorkspaceID, e.ID, decision).Scan(&e.AdmittedAt, &e.ResponseSettleBy)
}

func (s *Store) writeEvent(ctx context.Context, tx pgx.Tx, e *EventRow, deliveries []NewDelivery, enabled bool) error {
	row := *e
	if row.executionApproval == nil {
		row.executionApproval = executionApproval(ctx)
	}
	row.BodySize = len(row.Body)
	searchText := s.eventSearchText(&row, enabled)
	if enabled {
		if err := s.sealEvent(&row); err != nil {
			return err
		}
	}
	b := &pgx.Batch{}
	queueEvent(b, &row, searchText)
	queueCaptureObservers(b, e)
	var gateway []NewDelivery
	for _, d := range deliveries {
		if d.Gateway != nil {
			gateway = append(gateway, d)
		} else {
			QueueDelivery(b, row.WorkspaceID, d)
		}
	}
	e.PayloadSealed = enabled
	if err := tx.SendBatch(ctx, b).Close(); err != nil {
		return mapErr(err)
	}
	e.AdmittedAt, e.ResponseSettleBy = row.AdmittedAt, row.ResponseSettleBy
	if err := s.queueWorkflowCaptures(ctx, tx, e); err != nil {
		return err
	}
	if len(gateway) != 0 {
		if err := s.admitGatewayWork(ctx, tx, e, gateway); err != nil {
			return err
		}
	}
	return nil
}

// Every legacy projection is lowercase. The uppercase marker is neither
// forgeable by captured text nor matched by a lowercased search term.
func searchableProjection(versionParam string) string {
	return "(ev.origin <> 'ingest' OR starts_with(ev.search_text, " + versionParam + "))"
}

func (s *Store) eventSearchText(row *EventRow, sealed bool) string {
	var prefix string
	headers := row.Headers
	if row.Origin == "ingest" {
		prefix = s.searchVersion
		credentials := s.dataCredentials.WithHeaderCookies(headers)
		summary := row.Event
		if filterPublicSummary(&summary, credentials) {
			return prefix
		}
		headers = credentials.PublicHeaders(headers)
	}
	if sealed {
		return prefix + strings.ToLower(row.Path)
	}
	return prefix + redact.SearchText(row.Path, row.Query, headers, row.Body)
}

type EventFilter struct {
	Origin         string
	ResponseStatus int
	EndpointID     string
	MockID         string
	Source         string
	Method         string
	Verification   string
	Search         string
	Since          *time.Time
	Until          *time.Time
	Accepted       *bool
	After          string
}

func likePattern(q string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(q) + "%"
}

func (s *Store) ListEvents(ctx context.Context, ws string, f EventFilter, p PageParams) (api.Page[api.Event], error) {
	rows, err := s.listEventRows(ctx, ws, f, p)
	if err != nil {
		return api.Page[api.Event]{}, err
	}
	return page(rows, p.limit(), func(e api.Event) string { return e.ID }), nil
}

func (s *Store) listEventRows(ctx context.Context, ws string, f EventFilter, p PageParams) ([]api.Event, error) {
	limit := p.limit()
	var search *string
	if q := strings.TrimSpace(f.Search); q != "" {
		pat := likePattern(strings.ToLower(q))
		search = &pat
	}
	order := "DESC"
	if f.After != "" {
		order = "ASC"
	}
	filters := `ev.workspace_id = $1 AND ` + sequenceEvidenceVisible
	args := []any{ws, limit + 1}
	if search != nil {
		filters += " AND " + searchableProjection("$5")
		args = append(args, *search, 2*(limit+1), s.searchVersion)
	}
	add := func(condition string, value any) {
		args = append(args, value)
		filters += " AND ev." + condition + " $" + strconv.Itoa(len(args))
	}
	if p.Cursor != "" {
		add("id <", p.Cursor)
	}
	if f.After != "" {
		add("id >", f.After)
	}
	if f.EndpointID != "" {
		add("endpoint_id =", f.EndpointID)
	}
	if f.MockID != "" {
		add("mock_id =", f.MockID)
	}
	if f.Source != "" {
		add("source =", f.Source)
	}
	if f.Origin != "" {
		add("origin =", f.Origin)
	}
	if f.ResponseStatus != 0 {
		add("response_status =", f.ResponseStatus)
	}
	if f.Method != "" {
		add("method =", strings.ToUpper(f.Method))
	}
	if f.Verification != "" {
		add("verification_status =", f.Verification)
	}
	if f.Since != nil {
		add("received_at >=", f.Since)
	}
	if f.Until != nil {
		add("received_at <", f.Until)
	}
	if f.Accepted != nil {
		add("accepted =", f.Accepted)
	}
	if search == nil {
		return s.readSummaries(ctx, ws, `SELECT `+summaryCols+` FROM events ev WHERE `+filters+`
			ORDER BY ev.id `+order+` LIMIT $2`, args...)
	}

	unfiltered := f == (EventFilter{Search: f.Search}) && p.Cursor == ""
	key := shortPageKey(ws, *search)
	if unfiltered && s.shortSearch.recent(key, time.Now()) {
		return s.readSummaries(ctx, ws, `SELECT `+summaryCols+` FROM events ev WHERE ev.workspace_id=$1 AND `+sequenceEvidenceVisible+` AND `+searchableProjection("$4")+` AND ev.search_text LIKE $2 ORDER BY ev.id DESC LIMIT $3`, ws, *search, limit+1, s.searchVersion)
	}
	rows, err := s.readSummaries(ctx, ws, `WITH hits AS MATERIALIZED (
		SELECT `+summaryCols+` FROM (SELECT ev.* FROM events ev WHERE `+filters+` ORDER BY ev.id `+order+` LIMIT $4) ev
		WHERE ev.search_text LIKE $3 ORDER BY ev.id `+order+` LIMIT $2
	), choice AS (SELECT count(*) = $2 AS ready FROM hits)
	SELECT * FROM hits WHERE (SELECT ready FROM choice)
	UNION ALL (SELECT `+summaryCols+` FROM events ev WHERE NOT (SELECT ready FROM choice) AND `+filters+`
		AND ev.search_text LIKE $3 ORDER BY ev.id `+order+` LIMIT $2) ORDER BY id `+order, args...)
	if err != nil {
		return nil, err
	}
	if unfiltered && len(rows) <= limit {
		s.shortSearch.record(key, time.Now())
	}
	return rows, nil
}

func (s *Store) EventSummaries(ctx context.Context, ws string, eventIDs []string) ([]api.Event, error) {
	return s.readSummaries(ctx, ws, `SELECT `+summaryCols+` FROM events ev WHERE ev.workspace_id = $1 AND ev.id = ANY($2::uuid[]) AND `+sequenceEvidenceVisible+` ORDER BY ev.id`, ws, eventIDs)
}

func (s *Store) GetEvent(ctx context.Context, ws, id string) (*EventRow, error) {
	return s.getEvent(ctx, ws, id, false)
}

func (s *Store) GetCaptureExchange(ctx context.Context, ws, id string) (*EventRow, error) {
	return s.getEvent(ctx, ws, id, true)
}

func (s *Store) getEvent(ctx context.Context, ws, id string, exchange bool) (*EventRow, error) {
	fields := eventCols + `, ev.workspace_id, ev.headers, ev.body, ev.verification, ev.schema_errors,ev.sealed_details,coalesce(ep.redaction,'{}') AS redaction`
	if exchange {
		fields += `, ev.exchange,
		CASE WHEN ev.exchange_response_state='pending' AND ev.response_settle_by<=clock_timestamp() THEN 'unknown' ELSE ev.exchange_response_state END AS exchange_response_state,
		ev.capture_eligibility,coalesce(ev.initiating_actor_kind, '') AS actor_kind,coalesce(ev.initiating_actor_id::text, '') AS actor_id,
		ev.verification_revision,ev.admitted_at`
	}
	v, err := queryOne[EventRow](ctx, s.DB(ctx), `SELECT `+fields+`
		FROM events ev LEFT JOIN endpoints ep ON (ep.workspace_id,ep.id)=(ev.workspace_id,ev.endpoint_id) WHERE ev.workspace_id=$1 AND ev.id=$2 AND `+sequenceEvidenceVisible, ws, id)
	if err != nil {
		return nil, err
	}
	if err = s.openEvent(v); err != nil {
		return nil, err
	}
	return v, nil
}

// ReplayEvents joins the source policy to the same bounded page of payloads.
func (s *Store) ReplayEvents(ctx context.Context, ws string, ids []string) ([]EventRow, error) {
	return s.readFullEvents(ctx, `SELECT `+eventCols+`, ev.workspace_id,ev.headers,ev.body,ev.verification,ev.schema_errors,ev.sealed_details,coalesce(ep.redaction,'{}') AS redaction
    FROM events ev LEFT JOIN endpoints ep ON ep.id=ev.endpoint_id AND ep.workspace_id=ev.workspace_id WHERE ev.workspace_id=$1 AND ev.id=ANY($2::uuid[]) AND `+sequenceEvidenceVisible+` ORDER BY ev.id`, ws, ids)
}

func (s *Store) GetEvents(ctx context.Context, ws string, eventIDs []string) ([]EventRow, error) {
	return s.readFullEvents(ctx, `SELECT `+eventCols+`, ev.workspace_id, ev.headers, ev.body, ev.verification, ev.schema_errors,ev.sealed_details
		FROM events ev WHERE ev.workspace_id = $1 AND ev.id = ANY($2::uuid[]) ORDER BY ev.id`, ws, eventIDs)
}

func (s *Store) DeleteEvents(ctx context.Context, ws string, eventIDs []string) (deleted int, bytes int64, kept int, err error) {
	err = s.Tx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id::text FROM events WHERE workspace_id = $1 AND id = ANY($2::uuid[]) ORDER BY id FOR UPDATE`, ws, eventIDs)
		if err != nil {
			return err
		}
		locked, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(locked) == 0 {
			return err
		}
		deleted, bytes, err = deleteEventsWithoutOpenDeliveries(ctx, tx, ws, locked)
		kept = len(locked) - deleted
		return err
	})
	return deleted, bytes, kept, err
}

func (s *Store) ReadUsage(ctx context.Context, ws string) (count, bytes int64, err error) {
	err = s.DB(ctx).QueryRow(ctx, `SELECT event_count, storage_bytes FROM workspace_usage WHERE workspace_id = $1`, ws).Scan(&count, &bytes)
	if err == pgx.ErrNoRows {
		return 0, 0, nil
	}
	return count, bytes, err
}

func (s *Store) AddUsage(ctx context.Context, ws string, count, bytes int64) error {
	_, err := s.Pool.Exec(ctx, `UPDATE workspace_usage SET event_count = greatest(0, event_count + $2),
		storage_bytes = greatest(0, storage_bytes + $3) WHERE workspace_id = $1 AND NOT capture_budget_active()`, ws, count, bytes)
	return err
}

func (s *Store) ReconcileUsage(ctx context.Context, ws string) error {
	return s.Tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM workspace_usage WHERE workspace_id=$1 FOR NO KEY UPDATE`, ws); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE workspace_usage u SET event_count = t.n, storage_bytes = t.b, reconciled_at = now()
			FROM (SELECT count(*) AS n, coalesce(sum(body_size::bigint+exchange_bytes), 0) AS b FROM events WHERE workspace_id = $1) t
			WHERE u.workspace_id = $1`, ws)
		return err
	})
}

// Only the handler that attempted the client write may settle a pending response.
func (s *Store) SettleCaptureResponse(ctx context.Context, ws, id string, complete bool) error {
	state := "unknown"
	if complete {
		state = "available"
	}
	_, err := s.Pool.Exec(ctx, `UPDATE events SET exchange_response_state=CASE WHEN response_settle_by>clock_timestamp() THEN $3 ELSE 'unknown' END
		WHERE workspace_id=$1 AND id=$2 AND exchange_response_state='pending'`, ws, id, state)
	return err
}
