package store

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

func (s *Store) CreateClientCollection(ctx context.Context, ws, name string) (*api.ClientCollection, error) {
	if err := s.profileCapacity(ctx, ws, "client_collections"); err != nil {
		return nil, err
	}
	return queryOne[api.ClientCollection](ctx, s.DB(ctx), `INSERT INTO client_collections(workspace_id,id,name)
		VALUES($1,$2,$3) RETURNING id,name`, ws, ids.New(), name)
}

func (s *Store) ClientCollections(ctx context.Context, ws string) ([]api.ClientCollection, error) {
	return queryAll[api.ClientCollection](ctx, s.DB(ctx), `SELECT id,name FROM client_collections WHERE workspace_id=$1 ORDER BY name,id`, ws)
}

type clientRequestRow struct {
	ID, CollectionID string
	Revision         int64
	Definition       api.ClientRequestInput
}

const clientRequestCols = "id,collection_id,revision,definition"

func (r clientRequestRow) api() api.ClientRequestDefinition {
	return api.ClientRequestDefinition{ID: r.ID, CollectionID: r.CollectionID, Revision: r.Revision, ClientRequestInput: r.Definition}
}

func (s *Store) ClientRequest(ctx context.Context, ws, id string, lock bool) (*api.ClientRequestDefinition, error) {
	sql := "SELECT " + clientRequestCols + " FROM client_requests WHERE workspace_id=$1 AND id=$2"
	if lock {
		sql += " FOR SHARE"
	}
	row, err := queryOne[clientRequestRow](ctx, s.DB(ctx), sql, ws, id)
	if err != nil {
		return nil, err
	}
	value := row.api()
	return &value, nil
}

func (s *Store) ClientRequests(ctx context.Context, ws, collection string) ([]api.ClientRequestDefinition, error) {
	if _, err := queryOne[struct{ ID string }](ctx, s.DB(ctx), `SELECT id FROM client_collections WHERE workspace_id=$1 AND id=$2`, ws, collection); err != nil {
		return nil, err
	}
	rows, err := queryAll[clientRequestRow](ctx, s.DB(ctx), "SELECT "+clientRequestCols+`
		FROM client_requests WHERE workspace_id=$1 AND collection_id=$2 ORDER BY id`, ws, collection)
	if err != nil {
		return nil, err
	}
	result := make([]api.ClientRequestDefinition, 0, len(rows))
	for _, row := range rows {
		result = append(result, row.api())
	}
	return result, nil
}

func (s *Store) SaveClientRequest(ctx context.Context, ws, id, collection string, revision int64, value api.ClientRequestInput) (*api.ClientRequestDefinition, error) {
	db := s.DB(ctx)
	if value.EnvironmentID != "" {
		if _, err := s.ClientEnvironment(ctx, ws, value.EnvironmentID); err != nil {
			return nil, err
		}
	}
	if value.ProfileID != "" {
		if _, err := queryOne[struct{ ID string }](ctx, db, `SELECT id FROM auth_profiles WHERE workspace_id=$1 AND id=$2
			AND action='http_client.run' AND revoked_at IS NULL AND ($3::uuid IS NULL OR environment_id=$3) FOR SHARE`, ws, value.ProfileID, nullable(value.EnvironmentID)); err != nil {
			return nil, err
		}
	}
	var row *clientRequestRow
	var err error
	if id == "" {
		if err := s.profileCapacity(ctx, ws, "client_requests"); err != nil {
			return nil, err
		}
		row, err = queryOne[clientRequestRow](ctx, db, `INSERT INTO client_requests(workspace_id,id,collection_id,destination_id,profile_id,definition)
			VALUES ($1,$2,$3,$4,$5,$6) RETURNING `+clientRequestCols, ws, ids.New(), collection, value.DestinationID, nullable(value.ProfileID), value)
	} else {
		row, err = queryOne[clientRequestRow](ctx, db, `UPDATE client_requests SET destination_id=$4,profile_id=$5,definition=$6,revision=revision+1
			WHERE workspace_id=$1 AND id=$2 AND revision=$3 RETURNING `+clientRequestCols, ws, id, revision, value.DestinationID, nullable(value.ProfileID), value)
	}
	if err != nil {
		return nil, err
	}
	result := row.api()
	return &result, nil
}

func (s *Store) ClientProfile(ctx context.Context, ws, profile, environment string, d *api.Destination) (*api.DestinationAuth, *int64, error) {
	row, err := queryOne[AuthProfile](ctx, s.DB(ctx), `SELECT `+profileCols+` FROM auth_profiles WHERE workspace_id=$1 AND id=$2
		AND action='http_client.run' AND revoked_at IS NULL AND ($3::uuid IS NULL OR environment_id=$3) FOR SHARE`, ws, profile, nullable(environment))
	if err != nil {
		return nil, nil, err
	}
	value, err := s.authProfileForDispatch(ctx, ws, profile, row.Revision, d, outbound.OriginOf(d.URL), "http_client.run")
	return value, &row.Revision, err
}

func (s *Store) BeginClientRun(ctx context.Context, ws, id string, request *api.ClientRequestDefinition, profileRevision, environmentRevision *int64, depth int) error {
	_, err := s.DB(ctx).Exec(ctx, `INSERT INTO client_runs(workspace_id,id,request_id,revision,profile_id,profile_revision,chain_depth,environment_revision)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, ws, id, request.ID, request.Revision, nullable(request.ProfileID), profileRevision, depth, environmentRevision)
	return err
}

const clientRunCols = `r.id,r.request_id,r.revision,r.profile_revision,r.environment_revision,r.chain_depth,r.created_at,
	CASE d.status WHEN 'held' THEN 'held' WHEN 'pending' THEN 'pending' WHEN 'running' THEN 'pending'
		WHEN 'cancelled' THEN 'cancelled' ELSE 'settled' END AS status,
	CASE WHEN r.result_ciphertext IS NOT NULL AND r.result_expires_at>clock_timestamp() THEN 'protected'
		WHEN d.status IN ('pending','running') THEN 'pending' ELSE 'evidence_unavailable' END AS result_state`
const clientRunJoin = ` FROM client_runs r JOIN deliveries d USING (workspace_id,id) `

func (s *Store) ClientRun(ctx context.Context, ws, id string) (*api.ClientRun, error) {
	return queryOne[api.ClientRun](ctx, s.DB(ctx), "SELECT "+clientRunCols+clientRunJoin+" WHERE r.workspace_id=$1 AND r.id=$2", ws, id)
}

func (s *Store) ClientRuns(ctx context.Context, ws, request string, p PageParams) (api.Page[api.ClientRun], error) {
	rows, err := queryAll[api.ClientRun](ctx, s.DB(ctx), "SELECT "+clientRunCols+clientRunJoin+`
		WHERE r.workspace_id=$1 AND ($2::uuid IS NULL OR r.request_id=$2) AND ($3::uuid IS NULL OR r.id<$3)
		ORDER BY r.id DESC LIMIT $4`, ws, nullable(request), nullable(p.Cursor), p.limit()+1)
	return page(rows, p.limit(), func(r api.ClientRun) string { return r.ID }), err
}

func clientResultContext(ws, id string) string { return "client_result:" + ws + ":" + id }

func (s *Store) SaveClientResult(ctx context.Context, ws, id string, result api.ClientResult) error {
	plain, err := json.Marshal(result)
	if err != nil {
		return err
	}
	defer clear(plain)
	sealed, err := s.Box.Seal(plain, clientResultContext(ws, id))
	if err != nil {
		return err
	}
	return affected(s.DB(ctx).Exec(ctx, `UPDATE client_runs SET result_ciphertext=$3,retained_bytes=octet_length($3::bytea)
		WHERE workspace_id=$1 AND id=$2 AND result_expires_at>clock_timestamp()`, ws, id, sealed))
}

func (s *Store) ClientResult(ctx context.Context, ws, id string) (*api.ClientResult, error) {
	var sealed []byte
	err := s.DB(ctx).QueryRow(ctx, `SELECT result_ciphertext FROM client_runs WHERE workspace_id=$1 AND id=$2
		AND result_ciphertext IS NOT NULL AND result_expires_at>clock_timestamp()`, ws, id).Scan(&sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	raw, err := s.Box.Open(sealed, clientResultContext(ws, id))
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	var value api.ClientResult
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	return &value, nil
}

func (s *Store) CheckClientDestination(ctx context.Context, ws string, d *api.Destination) error {
	_, err := queryOne[struct{ ID string }](ctx, s.DB(ctx), `SELECT id FROM destinations WHERE workspace_id=$1 AND id=$2 AND dispatch_version=$3
		AND NOT paused AND archived_at IS NULL AND auth_type='none' AND verification_method<>'local_enrollment'
		AND destination_proven(verified_at,verification_method,proof_revision,dispatch_version,operator_proof_expires_at) FOR SHARE`, ws, d.ID, d.DispatchVersion)
	return err
}

func (s *Store) ClientEnvironment(ctx context.Context, ws, id string) (*Environment, error) {
	return queryOne[Environment](ctx, s.DB(ctx), `SELECT id,name,client_variables_revision,client_variables FROM environments
		WHERE workspace_id=$1 AND id=$2 FOR SHARE`, ws, id)
}

func (s *Store) UpdateClientEnvironment(ctx context.Context, ws, id string, revision int64, variables map[string]any) (*Environment, error) {
	if variables == nil {
		variables = map[string]any{}
	}
	return queryOne[Environment](ctx, s.DB(ctx), `UPDATE environments SET client_variables=$4,client_variables_revision=client_variables_revision+1
		WHERE workspace_id=$1 AND id=$2 AND client_variables_revision=$3
		RETURNING id,name,client_variables_revision,client_variables`, ws, id, revision, variables)
}
