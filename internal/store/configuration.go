package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/configuration"
	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

var ErrConfigurationReference = errors.New("a configuration reference is missing, ambiguous or invalid")

type ConfigurationBindings struct {
	Collection   string            `json:"collection"`
	Dependencies string            `json:"dependencies"`
	Profiles     map[string]string `json:"profiles"`
	Mocks        map[string]string `json:"mocks,omitempty"`
	Requests     map[string]string `json:"requests"`
}

type ConfigurationVersion struct {
	Version             int64                  `json:"version"`
	Definition          configuration.Document `json:"definition"`
	SourceEnvironmentID string                 `json:"source_environment_id,omitempty" format:"uuid"`
	SourceVersion       *int64                 `json:"source_version,omitempty"`
	CreatedAt           time.Time              `json:"created_at"`
}

type configurationVersionRow struct {
	ConfigurationVersion
	Bindings ConfigurationBindings
}

type ConfigurationChange struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Action string `json:"action" enum:"create,update,remove"`
}

type ConfigurationPreview struct {
	Version int64                  `json:"version"`
	Digest  string                 `json:"digest"`
	Changes []ConfigurationChange  `json:"changes"`
	Desired configuration.Document `json:"desired"`
}

type ConfigurationPlan struct {
	ConfigurationPreview
	ws, env         string
	document        configuration.Document
	prior           ConfigurationBindings
	profiles        map[string]AuthProfile
	destinations    map[string]ConfigurationDestination
	currentProfiles map[string]*AuthProfile
	currentRequests map[string]*api.ClientRequestDefinition
	dependencies    string
	currentMocks    map[string]configurationMockState
}

type ConfigurationDestination struct {
	ID, URL         string
	DispatchVersion int64
}

func (s *Store) ReadConfiguration(ctx context.Context, fn func(context.Context) error) error {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	return fn(context.WithValue(ctx, editTxKey{}, tx))
}

func (s *Store) LockConfiguration(ctx context.Context, ws, env, source string) error {
	tx, ok := s.DB(ctx).(pgx.Tx)
	if !ok {
		return errors.New("configuration apply requires a transaction")
	}
	if err := lockWorkspaceResource(ctx, tx, ws, "configuration"); err != nil {
		return err
	}
	envs := []string{env}
	if source != "" && source != env {
		envs = append(envs, source)
	}
	locked, err := queryAll[struct{ ID string }](ctx, tx, `SELECT id FROM environments
		WHERE workspace_id=$1 AND id=ANY($2::uuid[]) ORDER BY id FOR NO KEY UPDATE`, ws, envs)
	if err != nil {
		return err
	}
	if len(locked) != len(envs) {
		return ErrNotFound
	}
	return nil
}

const configurationVersionCols = `version,definition,bindings,coalesce(source_environment_id::text,'') AS source_environment_id,source_version,created_at`

func (s *Store) configurationVersion(ctx context.Context, ws, env string, version int64) (*configurationVersionRow, error) {
	return queryOne[configurationVersionRow](ctx, s.DB(ctx), "SELECT "+configurationVersionCols+`
		FROM configuration_versions WHERE workspace_id=$1 AND environment_id=$2 AND ($3=0 OR version=$3)
		ORDER BY version DESC LIMIT 1`, ws, env, version)
}

func (s *Store) ConfigurationVersion(ctx context.Context, ws, env string, version int64) (*ConfigurationVersion, error) {
	row, err := s.configurationVersion(ctx, ws, env, version)
	if err != nil {
		return nil, err
	}
	return &row.ConfigurationVersion, nil
}

func (s *Store) ConfigurationHistory(ctx context.Context, ws, env string, before int64) ([]ConfigurationVersion, error) {
	if err := s.CheckConfigurationEnvironment(ctx, ws, env); err != nil {
		return nil, err
	}
	return queryAll[ConfigurationVersion](ctx, s.DB(ctx), `SELECT version,definition,coalesce(source_environment_id::text,'') AS source_environment_id,
		source_version,created_at FROM configuration_versions WHERE workspace_id=$1 AND environment_id=$2 AND ($3=0 OR version<$3)
		ORDER BY version DESC LIMIT 20`, ws, env, before)
}

func (s *Store) CheckConfigurationEnvironment(ctx context.Context, ws, env string) error {
	var live bool
	if err := s.DB(ctx).QueryRow(ctx, `SELECT EXISTS(SELECT FROM environments WHERE workspace_id=$1 AND id=$2)`, ws, env).Scan(&live); err != nil {
		return err
	}
	if !live {
		return ErrNotFound
	}
	return nil
}

func (s *Store) PlanConfiguration(ctx context.Context, ws, env string, d configuration.Document, write bool, origin func(string) (string, error)) (*ConfigurationPlan, error) {
	if !d.Valid() {
		return nil, configuration.ErrDocument
	}
	q := s.DB(ctx)
	p := &ConfigurationPlan{ws: ws, env: env, document: d, profiles: map[string]AuthProfile{},
		destinations: map[string]ConfigurationDestination{}, currentProfiles: map[string]*AuthProfile{},
		currentRequests: map[string]*api.ClientRequestDefinition{}}
	p.Changes = []ConfigurationChange{}
	p.Desired = d
	prev, err := s.configurationVersion(ctx, ws, env, 0)
	if err == nil {
		p.Version, p.prior = prev.Version, prev.Bindings
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}

	lock := ""
	if write {
		lock = " FOR SHARE"
	}
	names := map[string]bool{}
	for _, r := range d.Requests {
		names[r.Destination] = true
	}
	for _, v := range d.Profiles {
		names[v.Destination] = true
	}
	destinationNames := make([]string, 0, len(names))
	for name := range names {
		destinationNames = append(destinationNames, name)
	}
	rows, err := queryAll[struct {
		Name string
		ConfigurationDestination
	}](ctx, q, `SELECT name,id,url,dispatch_version FROM destinations
		WHERE workspace_id=$1 AND name=ANY($2) AND archived_at IS NULL ORDER BY id`+lock, ws, destinationNames)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if _, duplicate := p.destinations[r.Name]; duplicate {
			return nil, ErrConfigurationReference
		}
		if _, err := origin(r.URL); err != nil {
			return nil, ErrConfigurationReference
		}
		p.destinations[r.Name] = r.ConfigurationDestination
	}
	if len(p.destinations) != len(names) {
		return nil, ErrConfigurationReference
	}

	change := func(kind, name, action string) {
		p.Changes = append(p.Changes, ConfigurationChange{Kind: kind, Name: name, Action: action})
	}
	for _, v := range d.Profiles {
		secret, err := queryOne[EnvironmentSecret](ctx, q, "SELECT "+secretCols+` FROM environment_secrets
			WHERE workspace_id=$1 AND environment_id=$2 AND name=$3 AND revoked_at IS NULL`+lock, ws, env, v.Credential)
		if errors.Is(err, ErrNotFound) {
			return nil, ErrConfigurationReference
		}
		if err != nil {
			return nil, err
		}
		url, err := origin(p.destinations[v.Destination].URL)
		if err != nil {
			return nil, ErrConfigurationReference
		}
		p.profiles[v.Name] = AuthProfile{EnvironmentID: env, SecretID: secret.ID, SecretRevision: secret.Revision, Origin: url, Action: v.Action}
	}

	for name, id := range p.prior.Profiles {
		current, err := queryOne[AuthProfile](ctx, q, "SELECT "+profileCols+` FROM auth_profiles
			WHERE workspace_id=$1 AND environment_id=$2 AND id=$3`+lock, ws, env, id)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
		p.currentProfiles[name] = current
		if _, keep := p.profiles[name]; !keep {
			change("auth_profile", name, "remove")
		}
	}
	for _, v := range d.Profiles {
		current := p.currentProfiles[v.Name]
		expected := p.profiles[v.Name]
		switch {
		case current == nil:
			change("auth_profile", v.Name, "create")
		case current.RevokedAt != nil || !profileMatches(current, expected):
			change("auth_profile", v.Name, "update")
		}
	}

	if p.prior.Collection != "" {
		var exists bool
		if err := q.QueryRow(ctx, `SELECT EXISTS(SELECT FROM client_collections WHERE workspace_id=$1 AND id=$2)`, ws, p.prior.Collection).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			p.prior.Collection = ""
		}
	}
	requestNames := make(map[string]bool, len(d.Requests))
	for _, r := range d.Requests {
		requestNames[r.Name] = true
	}
	for name, id := range p.prior.Requests {
		current, err := s.ClientRequest(ctx, ws, id, write)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
		p.currentRequests[name] = current
		if !requestNames[name] {
			change("http_request", name, "remove")
		}
	}
	for _, r := range d.Requests {
		current := p.currentRequests[r.Name]
		var profileID string
		if r.Profile != "" && p.currentProfiles[r.Profile] != nil && p.currentProfiles[r.Profile].RevokedAt == nil &&
			p.currentProfiles[r.Profile].Action == p.profiles[r.Profile].Action {
			profileID = p.currentProfiles[r.Profile].ID
		}
		switch {
		case current == nil:
			change("http_request", r.Name, "create")
		case (r.Profile != "" && profileID == "") || configuration.Digest(current.ClientRequestInput) != configuration.Digest(p.request(r, profileID)):
			change("http_request", r.Name, "update")
		}
	}

	if err := s.planConfigurationMocks(ctx, p, write); err != nil {
		return nil, err
	}
	slices.SortFunc(p.Changes, func(a, b ConfigurationChange) int {
		if kind := strings.Compare(a.Kind, b.Kind); kind != 0 {
			return kind
		}
		return strings.Compare(a.Name, b.Name)
	})
	p.dependencies = configuration.Digest([]any{p.profiles, p.destinations})
	if len(p.Changes) == 0 && prev != nil &&
		(configuration.Digest(prev.Definition) != configuration.Digest(d) || prev.Bindings.Dependencies != p.dependencies) {
		// A changed symbolic reference can resolve to the same dispatch binding.
		change("configuration", "document", "update")
	}
	p.Digest = configuration.Digest([]any{"configuration.v1", ws, env, p.Version, d, p.prior, p.profiles, p.destinations, p.currentProfiles, p.currentRequests, p.currentMocks, p.Changes})
	return p, nil
}

func profileMatches(current *AuthProfile, expected AuthProfile) bool {
	return current.SecretID == expected.SecretID && current.SecretRevision == expected.SecretRevision &&
		current.Origin == expected.Origin && current.Action == expected.Action
}

func (p *ConfigurationPlan) request(r configuration.Request, profileID string) api.ClientRequestInput {
	return api.ClientRequestInput{Name: r.Name, EnvironmentID: p.env, DestinationID: p.destinations[r.Destination].ID,
		ProfileID: profileID, Method: r.Method, Protocol: "rest"}
}

type ConfigurationApplied struct {
	Version int64 `json:"version"`
	Changed bool  `json:"changed"`
}

func (s *Store) ConfigurationReceipt(ctx context.Context, ws, env, actor, key, hash string) (*ConfigurationApplied, error) {
	type receipt struct {
		ConfigurationApplied
		RequestHash string
	}
	r, err := queryOne[receipt](ctx, s.DB(ctx), `SELECT version,changed,request_hash FROM configuration_apply_receipts
		WHERE workspace_id=$1 AND environment_id=$2 AND actor_id=$3 AND key_hash=$4 AND expires_at>clock_timestamp()`, ws, env, actor, key)
	if err != nil {
		return nil, err
	}
	if r.RequestHash != hash {
		return nil, ErrConflict
	}
	return &r.ConfigurationApplied, nil
}

func (s *Store) ApplyConfiguration(ctx context.Context, p *ConfigurationPlan, source string, sourceVersion int64, actor, key, hash string) (ConfigurationApplied, error) {
	q := s.DB(ctx)
	v := ConfigurationApplied{Version: p.Version, Changed: len(p.Changes) > 0}
	if v.Changed {
		b, err := s.applyConfigurationResources(ctx, p)
		if err != nil {
			return v, err
		}
		v.Version++
		_, err = q.Exec(ctx, `INSERT INTO configuration_versions(workspace_id,environment_id,version,definition,bindings,source_environment_id,source_version)
			VALUES($1,$2,$3,$4,$5,$6,nullif($7::bigint,0))`, p.ws, p.env, v.Version, p.document, b, nullable(source), sourceVersion)
		if err != nil {
			return v, err
		}
	}
	_, err := q.Exec(ctx, `INSERT INTO configuration_apply_receipts(workspace_id,environment_id,actor_id,key_hash,request_hash,version,changed)
		VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT(workspace_id,environment_id,actor_id,key_hash) DO UPDATE SET
		request_hash=excluded.request_hash,version=excluded.version,changed=excluded.changed,expires_at=excluded.expires_at
		WHERE configuration_apply_receipts.expires_at<=clock_timestamp()`, p.ws, p.env, actor, key, hash, v.Version, v.Changed)
	return v, err
}

func (s *Store) applyConfigurationResources(ctx context.Context, p *ConfigurationPlan) (ConfigurationBindings, error) {
	q := s.DB(ctx)
	b := ConfigurationBindings{Collection: p.prior.Collection, Dependencies: p.dependencies, Profiles: map[string]string{}, Requests: map[string]string{}}
	if len(p.document.Requests) > 0 && b.Collection == "" {
		collection, err := s.CreateClientCollection(ctx, p.ws, "Configuration "+p.env)
		if err != nil {
			return b, err
		}
		b.Collection = collection.ID
	}
	for _, spec := range p.document.Profiles {
		want, live := p.profiles[spec.Name], p.currentProfiles[spec.Name]
		if live != nil && live.RevokedAt == nil && live.Action == want.Action {
			if profileMatches(live, want) {
				b.Profiles[spec.Name] = live.ID
				continue
			}
			want.ID, want.Name, want.Revision = live.ID, live.Name, live.Revision
			row, err := s.UpdateAuthProfile(ctx, p.ws, want)
			if err != nil {
				return b, err
			}
			b.Profiles[spec.Name] = row.ID
			continue
		}
		want.Name = fmt.Sprintf("%s [%s]", spec.Name, ids.Token(10))
		row, err := s.CreateAuthProfile(ctx, p.ws, want)
		if err != nil {
			return b, err
		}
		b.Profiles[spec.Name] = row.ID
	}
	for _, spec := range p.document.Requests {
		want := p.request(spec, b.Profiles[spec.Profile])
		live := p.currentRequests[spec.Name]
		var id string
		var revision int64
		if live != nil {
			id, revision = live.ID, live.Revision
			if configuration.Digest(want) == configuration.Digest(live.ClientRequestInput) {
				b.Requests[spec.Name] = id
				continue
			}
		}
		row, err := s.SaveClientRequest(ctx, p.ws, id, b.Collection, revision, want)
		if err != nil {
			return b, err
		}
		b.Requests[spec.Name] = row.ID
	}
	for name, current := range p.currentRequests {
		if current != nil && b.Requests[name] == "" {
			if _, err := q.Exec(ctx, `DELETE FROM client_requests WHERE workspace_id=$1 AND id=$2 AND revision=$3`, p.ws, current.ID, current.Revision); err != nil {
				return b, err
			}
		}
	}
	for name, current := range p.currentProfiles {
		if current != nil && current.RevokedAt == nil && b.Profiles[name] != current.ID {
			if _, err := s.RevokeAuthProfile(ctx, p.ws, current.ID, current.Revision); err != nil {
				return b, err
			}
		}
	}
	return b, s.applyConfigurationMocks(ctx, p, &b)
}

// Hold one fetch slot per installation database across API replicas. Closing
// the connection releases the slot even after cancellation or process loss.
func (s *Store) HoldConfigurationGit(ctx context.Context) (func(), error) {
	conn, err := db.ConnectDedicated(ctx, s.Pool)
	if err != nil {
		return nil, err
	}
	const lockKey int64 = 0x5745476974466574
	closeConn := func() {
		release, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_ = conn.Close(release)
	}
	var acquired bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, lockKey).Scan(&acquired); err != nil {
		closeConn()
		return nil, err
	}
	if !acquired {
		closeConn()
		return nil, ErrTransmissionBudget
	}
	return closeConn, nil
}

func (s *Store) ReserveConfigurationGit(ctx context.Context, ws string) error {
	tag, err := s.DB(ctx).Exec(ctx, `INSERT INTO configuration_git_budget AS b(workspace_id,available_at)
		VALUES ($1,clock_timestamp()+interval '30 seconds')
		ON CONFLICT(workspace_id) DO UPDATE SET available_at=excluded.available_at
		WHERE b.available_at<=clock_timestamp()`, ws)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrTransmissionBudget
	}
	return nil
}

func (s *Store) ExpireConfigurationReceipts(ctx context.Context, limit int) error {
	_, err := s.DB(ctx).Exec(ctx, `DELETE FROM configuration_apply_receipts WHERE ctid IN (
		SELECT ctid FROM configuration_apply_receipts WHERE expires_at<=clock_timestamp()
		ORDER BY expires_at LIMIT $1 FOR UPDATE SKIP LOCKED)`, limit)
	return err
}
