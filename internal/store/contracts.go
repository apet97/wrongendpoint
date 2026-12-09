package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

var ErrContractLimit = errors.New("customer contract limit exceeded")

type CustomerContractRevision struct {
	api.ContractRevision
	Document string
}

func (s *Store) CustomerContracts(ctx context.Context, ws string) ([]api.ContractRevision, error) {
	return queryAll[api.ContractRevision](ctx, s.DB(ctx), `SELECT c.id,c.revision,c.approved_revision,r.name,r.created_at
		FROM customer_contracts c JOIN customer_contract_revisions r ON (r.workspace_id,r.contract_id,r.revision)=(c.workspace_id,c.id,c.revision)
		WHERE c.workspace_id=$1 ORDER BY c.id DESC`, ws)
}

func (s *Store) CustomerContract(ctx context.Context, ws, id string, revision int64) (*CustomerContractRevision, error) {
	row, err := queryOne[CustomerContractRevision](ctx, s.DB(ctx), `SELECT c.id,r.revision,c.approved_revision,r.name,r.created_at,r.document
		FROM customer_contracts c JOIN customer_contract_revisions r ON (r.workspace_id,r.contract_id)=(c.workspace_id,c.id)
		WHERE c.workspace_id=$1 AND c.id=$2 AND r.revision=CASE WHEN $3::bigint=0 THEN c.revision ELSE $3 END`, ws, id, revision)
	if err != nil {
		return nil, err
	}
	// PostgreSQL adds display whitespace to JSONB. Validate and re-export
	// the same bounded representation that was checked on import.
	var document bytes.Buffer
	if json.Compact(&document, []byte(row.Document)) == nil {
		row.Document = document.String()
	}
	return row, nil
}

func (s *Store) requireCustomerContract(ctx context.Context, ws, id string) error {
	var revision int64
	err := s.DB(ctx).QueryRow(ctx, `SELECT revision FROM customer_contracts WHERE workspace_id=$1 AND id=$2`, ws, id).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func (s *Store) SaveCustomerContract(ctx context.Context, ws, id, name string, base int64, document []byte) (*CustomerContractRevision, error) {
	db := s.DB(ctx)
	revision := int64(1)
	if id == "" {
		if err := lockWorkspaceResource(ctx, db.(pgx.Tx), ws, "customer_contracts"); err != nil {
			return nil, err
		}
		id = ids.New()
		tag, err := db.Exec(ctx, `INSERT INTO customer_contracts(workspace_id,id,revision)
			SELECT $1,$2,1 WHERE (SELECT count(*) FROM customer_contracts WHERE workspace_id=$1)<32`, ws, id)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() != 1 {
			return nil, ErrContractLimit
		}
	} else {
		if base >= 50 {
			return nil, ErrContractLimit
		}
		err := db.QueryRow(ctx, `UPDATE customer_contracts SET revision=revision+1 WHERE workspace_id=$1 AND id=$2 AND revision=$3 RETURNING revision`, ws, id, base).Scan(&revision)
		if errors.Is(err, pgx.ErrNoRows) {
			if err = s.requireCustomerContract(ctx, ws, id); err != nil {
				return nil, err
			}
			return nil, ErrConflict
		}
		if err != nil {
			return nil, err
		}
	}
	_, err := db.Exec(ctx, `INSERT INTO customer_contract_revisions(workspace_id,contract_id,revision,name,document) VALUES($1,$2,$3,$4,$5)`, ws, id, revision, name, string(document))
	if err != nil {
		return nil, err
	}
	return s.CustomerContract(ctx, ws, id, revision)
}

func (s *Store) ApproveCustomerContract(ctx context.Context, ws, id string, revision int64) error {
	err := affected(s.DB(ctx).Exec(ctx, `UPDATE customer_contracts SET approved_revision=$3 WHERE workspace_id=$1 AND id=$2 AND revision=$3`, ws, id, revision))
	if errors.Is(err, ErrNotFound) {
		if err = s.requireCustomerContract(ctx, ws, id); err != nil {
			return err
		}
		return ErrConflict
	}
	if err != nil {
		return err
	}
	return affected(s.DB(ctx).Exec(ctx, `UPDATE customer_contract_revisions SET approved_at=coalesce(approved_at,clock_timestamp())
		WHERE workspace_id=$1 AND contract_id=$2 AND revision=$3`, ws, id, revision))
}

func (s *Store) BindCustomerContract(ctx context.Context, ws, id string, b api.ContractBindingInput) error {
	db := s.DB(ctx)
	if b.Kind == "capture" {
		if _, err := queryOne[struct{ ID string }](ctx, db, `SELECT id FROM endpoints WHERE workspace_id=$1 AND id=$2 FOR SHARE`, ws, b.SourceID); err != nil {
			return err
		}
	} else if _, err := s.ProxyRoute(ctx, ws, b.SourceID, true); err != nil {
		return err
	}
	var approved *int64
	err := db.QueryRow(ctx, `SELECT approved_revision FROM customer_contracts WHERE workspace_id=$1 AND id=$2 FOR SHARE`, ws, id).Scan(&approved)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if approved == nil {
		return ErrConflict
	}
	return affected(db.Exec(ctx, `INSERT INTO customer_contract_bindings(workspace_id,contract_id,source,source_id,allow_unsigned)
		VALUES($1,$2,$3,$4,$5)
		ON CONFLICT (workspace_id,source,source_id) DO UPDATE SET contract_id=EXCLUDED.contract_id,allow_unsigned=EXCLUDED.allow_unsigned`, ws, id, b.Kind, b.SourceID, b.AllowUnsigned))
}

const queueContractObservationSQL = `INSERT INTO customer_contract_observations(workspace_id,contract_id,revision,source,source_id,evidence_id,direction)
	SELECT pinned.workspace_id,pinned.contract_id,pinned.approved_revision,$2,$3,$4,d.direction
	FROM (
	    SELECT b.workspace_id,b.contract_id,c.approved_revision FROM customer_contract_bindings b
	    JOIN customer_contracts c ON (c.workspace_id,c.id)=(b.workspace_id,b.contract_id)
	    WHERE b.workspace_id=$1 AND b.source=$2 AND b.source_id=$3 AND c.approved_revision IS NOT NULL AND ($5 OR b.allow_unsigned)
	    FOR SHARE OF c,b
	) pinned CROSS JOIN (VALUES ('request'),('response')) AS d(direction)
	ON CONFLICT DO NOTHING`

func queueCaptureContract(batch *pgx.Batch, e *EventRow) {
	if e.Accepted && e.CaptureEligibility != nil && (*e.CaptureEligibility == "signed" || *e.CaptureEligibility == "unsigned") {
		batch.Queue(queueContractObservationSQL, e.WorkspaceID, "capture", e.EndpointID, e.ID, *e.CaptureEligibility == "signed")
	}
}

type CustomerObservationWork struct {
	WorkspaceID string
	ContractID  string
	api.ContractObservation
}

func (s *Store) ClaimContractObservation(ctx context.Context) (*CustomerObservationWork, error) {
	return queryOne[CustomerObservationWork](ctx, s.DB(ctx), `SELECT o.workspace_id,o.id,o.contract_id,o.revision,o.source,o.source_id,o.evidence_id,o.direction
		FROM customer_contract_observations o
		LEFT JOIN events ev ON o.source='capture' AND (ev.workspace_id,ev.id)=(o.workspace_id,o.evidence_id)
		LEFT JOIN proxy_exchanges x ON o.source='proxy' AND (x.workspace_id,x.id)=(o.workspace_id,o.evidence_id)
		LEFT JOIN deliveries d ON (d.workspace_id,d.id)=(o.workspace_id,o.evidence_id) AND o.source IN ('proxy','consumer')
		WHERE o.observed_at IS NULL AND (o.direction='request' OR
			(o.source='capture' AND (ev.exchange_response_state IS DISTINCT FROM 'pending' OR ev.response_settle_by<=clock_timestamp()))
			OR (o.source='proxy' AND (x.upstream_state IS DISTINCT FROM 'pending' OR d.status NOT IN ('pending','running') OR x.expires_at<=clock_timestamp()))
			OR (o.source='consumer' AND (d.status IS NULL OR d.status NOT IN ('pending','running'))))
		ORDER BY o.admitted_at,o.id LIMIT 1 FOR UPDATE OF o SKIP LOCKED`)
}

func (s *Store) SaveContractFinding(ctx context.Context, ws, id string, f api.ContractFinding) error {
	return affected(s.DB(ctx).Exec(ctx, `UPDATE customer_contract_observations SET finding=$3,observed_at=clock_timestamp()
		WHERE workspace_id=$1 AND id=$2 AND observed_at IS NULL`, ws, id, f))
}

func (s *Store) ContractHistory(ctx context.Context, ws, id, source string, p PageParams) (api.Page[api.ContractObservation], error) {
	if err := s.requireCustomerContract(ctx, ws, id); err != nil {
		return api.Page[api.ContractObservation]{}, err
	}
	rows, err := queryAll[api.ContractObservation](ctx, s.DB(ctx), `SELECT id,revision,source,source_id,evidence_id,direction,finding,observed_at
		FROM customer_contract_observations WHERE workspace_id=$1 AND contract_id=$2 AND source=$3 AND observed_at IS NOT NULL
		  AND ($4::uuid IS NULL OR (observed_at,id)<(SELECT observed_at,id FROM customer_contract_observations
			WHERE workspace_id=$1 AND contract_id=$2 AND source=$3 AND id=$4))
		ORDER BY observed_at DESC,id DESC LIMIT $5`, ws, id, source, nullable(p.Cursor), p.limit()+1)
	return page(rows, p.limit(), func(o api.ContractObservation) string { return o.ID }), err
}

// Lock evidence with the finding transaction so deletion cannot race a read.
func (s *Store) RetainedContractCapture(ctx context.Context, ws, id string) (*EventRow, error) {
	var found bool
	err := s.DB(ctx).QueryRow(ctx, `SELECT true FROM events e JOIN workspaces w ON w.id=e.workspace_id
		LEFT JOIN endpoints p ON (p.workspace_id,p.id)=(e.workspace_id,e.endpoint_id)
		WHERE e.workspace_id=$1 AND e.id=$2 AND e.received_at>clock_timestamp()-make_interval(days=>least(w.retention_days,p.retention_days))
		FOR SHARE OF e,w`, ws, id).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.GetCaptureExchange(ctx, ws, id)
}

type ProxyMockConversion struct {
	ExchangeID    string    `json:"exchange_id" format:"uuid"`
	MockID        string    `json:"mock_id" format:"uuid"`
	RuleID        string    `json:"rule_id" format:"uuid"`
	RouteID       string    `json:"route_id" format:"uuid"`
	RouteRevision int64     `json:"route_revision"`
	CreatedAt     time.Time `json:"created_at"`
}

func (s *Store) ProxyMockReceipt(ctx context.Context, ws, mockID, ruleID string) (*ProxyMockConversion, error) {
	return queryOne[ProxyMockConversion](ctx, s.DB(ctx), `SELECT exchange_id,mock_id,rule_id,route_id,route_revision,created_at
		FROM proxy_mock_conversions WHERE workspace_id=$1 AND mock_id=$2 AND rule_id=$3`, ws, mockID, ruleID)
}

func (s *Store) SaveProxyMockReceipt(ctx context.Context, ws string, r ProxyMockConversion) (*ProxyMockConversion, error) {
	return queryOne[ProxyMockConversion](ctx, s.DB(ctx), `INSERT INTO proxy_mock_conversions(workspace_id,exchange_id,mock_id,rule_id,route_id,route_revision)
		VALUES($1,$2,$3,$4,$5,$6) RETURNING exchange_id,mock_id,rule_id,route_id,route_revision,created_at`, ws, r.ExchangeID, r.MockID, r.RuleID, r.RouteID, r.RouteRevision)
}

func (s *Store) BeginConsumerContract(ctx context.Context, ws, id string, rev int64, dest, operation string, request api.ContractFinding) (string, error) {
	db := s.DB(ctx)
	var approved int64
	err := db.QueryRow(ctx, `SELECT revision FROM customer_contract_revisions WHERE workspace_id=$1 AND contract_id=$2 AND revision=$3
		AND approved_at IS NOT NULL FOR SHARE`, ws, id, rev).Scan(&approved)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrConflict
	}
	if err != nil {
		return "", err
	}
	_, err = db.Exec(ctx, `INSERT INTO customer_contract_observations
		(workspace_id,contract_id,revision,source,source_id,evidence_id,direction,finding,observed_at)
		VALUES($1,$2,$3,'consumer',$4,$5,'request',$6,clock_timestamp())`, ws, id, rev, dest, operation, request)
	if err != nil {
		return "", err
	}
	var report string
	err = db.QueryRow(ctx, `INSERT INTO customer_contract_observations
		(workspace_id,contract_id,revision,source,source_id,evidence_id,direction)
		VALUES($1,$2,$3,'consumer',$4,$5,'response') RETURNING id`, ws, id, rev, dest, operation).Scan(&report)
	return report, err
}

func (s *Store) RecordingRouteTokens(ctx context.Context, ws string) ([]string, error) {
	rows, err := s.DB(ctx).Query(ctx, `SELECT token FROM endpoints WHERE workspace_id=$1
		UNION ALL SELECT token FROM mocks WHERE workspace_id=$1
		UNION ALL SELECT token FROM mock_environments WHERE workspace_id=$1 AND token IS NOT NULL`, ws)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// LockCaptureFindingDisclosure checks the live reveal and source grants before audit.
func (s *Store) LockCaptureFindingDisclosure(ctx context.Context, ws string, actor ExecutionActor) error {
	return liveExecutionActor(ctx, s.DB(ctx), ws, actor, "contracts:read", "events:read", "events:reveal")
}
