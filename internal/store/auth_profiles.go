package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

type Environment struct {
	ClientVariablesRevision int64          `json:"client_variables_revision"`
	ClientVariables         map[string]any `json:"client_variables"`
	ID                      string         `json:"id" format:"uuid"`
	Name                    string         `json:"name"`
}

type EnvironmentSecret struct {
	ID            string     `json:"id" format:"uuid"`
	EnvironmentID string     `json:"environment_id" format:"uuid"`
	Name          string     `json:"name"`
	Revision      int64      `json:"revision"`
	AuthType      string     `json:"auth_type" enum:"bearer,basic,header,hmac"`
	RevokedAt     *time.Time `json:"revoked_at,omitempty"`
}

type AuthProfile struct {
	ID             string     `json:"id" format:"uuid"`
	EnvironmentID  string     `json:"environment_id" format:"uuid"`
	Name           string     `json:"name"`
	Revision       int64      `json:"revision"`
	SecretID       string     `json:"secret_id" format:"uuid"`
	SecretRevision int64      `json:"secret_revision"`
	Origin         string     `json:"origin"`
	Action         string     `json:"action" enum:"destination.test,http_client.run,proxy.forward"`
	RevokedAt      *time.Time `json:"revoked_at,omitempty"`
}

const secretCols = "id,environment_id,name,revision,auth_type,revoked_at"
const profileCols = "id,environment_id,name,revision,secret_id,secret_revision,origin,action,revoked_at"

func (s *Store) ListEnvironments(ctx context.Context, ws string) ([]Environment, error) {
	return queryAll[Environment](ctx, s.DB(ctx), `SELECT id,name,client_variables_revision,client_variables FROM environments WHERE workspace_id=$1 ORDER BY name,id`, ws)
}

func (s *Store) ListEnvironmentSecrets(ctx context.Context, ws string) ([]EnvironmentSecret, error) {
	return queryAll[EnvironmentSecret](ctx, s.DB(ctx), `SELECT `+secretCols+` FROM environment_secrets WHERE workspace_id=$1 ORDER BY name,id`, ws)
}

func (s *Store) ListAuthProfiles(ctx context.Context, ws string) ([]AuthProfile, error) {
	return queryAll[AuthProfile](ctx, s.DB(ctx), `SELECT `+profileCols+` FROM auth_profiles WHERE workspace_id=$1 ORDER BY name,id`, ws)
}

var ErrProfileLimit = errors.New("workspace credential resource limit reached")

func lockWorkspaceResource(ctx context.Context, tx pgx.Tx, ws, resource string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(614482,hashtext($1 || $2))`, ws, resource)
	return err
}

func (s *Store) profileCapacity(ctx context.Context, ws, table string) error {
	tx, ok := s.DB(ctx).(pgx.Tx)
	if !ok {
		return errors.New("credential resource changes require a transaction")
	}
	if err := lockWorkspaceResource(ctx, tx, ws, table); err != nil {
		return err
	}
	var allowed bool
	if err := tx.QueryRow(ctx, `SELECT count(*)<200 FROM `+sqlIdent(table)+` WHERE workspace_id=$1`, ws).Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		return ErrProfileLimit
	}
	return nil
}

func (s *Store) CreateEnvironment(ctx context.Context, ws, name string) (*Environment, error) {
	if err := s.profileCapacity(ctx, ws, "environments"); err != nil {
		return nil, err
	}
	return queryOne[Environment](ctx, s.DB(ctx), `INSERT INTO environments(id,workspace_id,name) VALUES($1,$2,$3) RETURNING id,name,client_variables_revision,client_variables`, ids.New(), ws, name)
}

func environmentSecretContext(ws, id string) string { return "environment_secret:" + ws + ":" + id }

func (s *Store) sealEnvironmentCredential(ws, id string, auth api.DestinationAuth) ([]byte, error) {
	raw, err := json.Marshal(auth)
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	return s.Box.Seal(raw, environmentSecretContext(ws, id))
}

func (s *Store) CreateEnvironmentSecret(ctx context.Context, ws, env, name string, auth api.DestinationAuth) (*EnvironmentSecret, error) {
	if err := s.profileCapacity(ctx, ws, "environment_secrets"); err != nil {
		return nil, err
	}
	id := ids.New()
	ct, err := s.sealEnvironmentCredential(ws, id, auth)
	if err != nil {
		return nil, err
	}
	return queryOne[EnvironmentSecret](ctx, s.DB(ctx), `INSERT INTO environment_secrets(id,workspace_id,environment_id,name,auth_type,ciphertext)
		VALUES($1,$2,$3,$4,$5,$6) RETURNING `+secretCols, id, ws, env, name, auth.Type, ct)
}

func (s *Store) RotateEnvironmentSecret(ctx context.Context, ws, id string, revision int64, auth api.DestinationAuth) (*EnvironmentSecret, error) {
	ct, err := s.sealEnvironmentCredential(ws, id, auth)
	if err != nil {
		return nil, err
	}
	return queryOne[EnvironmentSecret](ctx, s.DB(ctx), `UPDATE environment_secrets SET ciphertext=$5,auth_type=$4,revision=revision+1
		WHERE workspace_id=$1 AND id=$2 AND revision=$3 AND revoked_at IS NULL RETURNING `+secretCols, ws, id, revision, auth.Type, ct)
}

func (s *Store) RevokeEnvironmentSecret(ctx context.Context, ws, id string, revision int64) (*EnvironmentSecret, error) {
	return queryOne[EnvironmentSecret](ctx, s.DB(ctx), `UPDATE environment_secrets SET revoked_at=clock_timestamp(),revision=revision+1
		WHERE workspace_id=$1 AND id=$2 AND revision=$3 AND revoked_at IS NULL RETURNING `+secretCols, ws, id, revision)
}

func (s *Store) CreateAuthProfile(ctx context.Context, ws string, p AuthProfile) (*AuthProfile, error) {
	if err := s.profileCapacity(ctx, ws, "auth_profiles"); err != nil {
		return nil, err
	}
	if p.Action == "" {
		p.Action = "destination.test"
	}
	return queryOne[AuthProfile](ctx, s.DB(ctx), `INSERT INTO auth_profiles(id,workspace_id,environment_id,name,secret_id,secret_revision,origin,action)
		SELECT $2,workspace_id,environment_id,$3,id,revision,$7,$8 FROM environment_secrets
		WHERE workspace_id=$1 AND environment_id=$4 AND id=$5 AND revision=$6 AND revoked_at IS NULL
		FOR SHARE RETURNING `+profileCols, ws, ids.New(), p.Name, p.EnvironmentID, p.SecretID, p.SecretRevision, p.Origin, p.Action)
}

func (s *Store) UpdateAuthProfile(ctx context.Context, ws string, p AuthProfile) (*AuthProfile, error) {
	return queryOne[AuthProfile](ctx, s.DB(ctx), `WITH bound AS (
		SELECT id FROM environment_secrets WHERE workspace_id=$1 AND environment_id=$5 AND id=$6 AND revision=$7 AND revoked_at IS NULL FOR SHARE
	)
	UPDATE auth_profiles SET name=$4,environment_id=$5,secret_id=$6,secret_revision=$7,origin=$8,revision=revision+1
		WHERE workspace_id=$1 AND id=$2 AND revision=$3 AND revoked_at IS NULL AND EXISTS(SELECT 1 FROM bound) AND ($9='' OR action=$9)
		RETURNING `+profileCols, ws, p.ID, p.Revision, p.Name, p.EnvironmentID, p.SecretID, p.SecretRevision, p.Origin, p.Action)
}

func (s *Store) RevokeAuthProfile(ctx context.Context, ws, id string, revision int64) (*AuthProfile, error) {
	return queryOne[AuthProfile](ctx, s.DB(ctx), `UPDATE auth_profiles SET revoked_at=clock_timestamp(),revision=revision+1
		WHERE workspace_id=$1 AND id=$2 AND revision=$3 AND revoked_at IS NULL RETURNING `+profileCols, ws, id, revision)
}

// AuthProfileForDispatch opens a credential only after the owned profile,
// environment, revision, origin, action and destination proof agree.
func (s *Store) AuthProfileForDispatch(ctx context.Context, ws, profileID string, rev int64, d *api.Destination, origin string) (*api.DestinationAuth, error) {
	return s.authProfileForDispatch(ctx, ws, profileID, rev, d, origin, "destination.test")
}

func (s *Store) authProfileForDispatch(ctx context.Context, ws, profileID string, rev int64, d *api.Destination, origin, action string) (*api.DestinationAuth, error) {
	if err := s.checkExecution(ctx, s.DB(ctx)); err != nil {
		return nil, err
	}
	var secretID, authType string
	var ciphertext []byte
	err := s.DB(ctx).QueryRow(ctx, `SELECT sec.id,sec.auth_type,sec.ciphertext
	FROM auth_profiles p
	JOIN environment_secrets sec ON (sec.workspace_id,sec.environment_id,sec.id,sec.revision)=(p.workspace_id,p.environment_id,p.secret_id,p.secret_revision)
	JOIN destinations d ON d.workspace_id=p.workspace_id AND d.id=$4 AND d.dispatch_version=$5
	WHERE p.workspace_id=$1 AND p.id=$2 AND p.revision=$3 AND p.origin=$6 AND p.action=$7
		AND p.revoked_at IS NULL AND sec.revoked_at IS NULL AND NOT d.paused AND d.archived_at IS NULL
	AND d.verification_method<>'local_enrollment'
	AND destination_proven(d.verified_at,d.verification_method,d.proof_revision,d.dispatch_version,d.operator_proof_expires_at)
	FOR SHARE OF p,sec,d`, ws, profileID, rev, d.ID, d.DispatchVersion, origin, action).Scan(&secretID, &authType, &ciphertext)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	raw, err := s.Box.Open(ciphertext, environmentSecretContext(ws, secretID))
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	var auth api.DestinationAuth
	if err := json.Unmarshal(raw, &auth); err != nil || auth.Type != authType {
		return nil, errors.New("profile credential is invalid")
	}
	return &auth, nil
}
