package store

import (
	"context"
	"errors"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/schema"
	"github.com/jackc/pgx/v5"
)

type MappingProfile struct {
	ID         string                   `json:"id" format:"uuid"`
	Name       string                   `json:"name"`
	Revision   int64                    `json:"revision"`
	Definition schema.MappingDefinition `json:"definition"`
}

const mappingColumns = "p.id,r.name,r.revision,r.definition"

func (s *Store) MappingProfiles(ctx context.Context, ws string) ([]MappingProfile, error) {
	return queryAll[MappingProfile](ctx, s.DB(ctx), "SELECT "+mappingColumns+`
		FROM mapping_profiles p JOIN mapping_revisions r USING(workspace_id,id,revision)
		WHERE p.workspace_id=$1 ORDER BY p.name,p.id`, ws)
}

func (s *Store) MappingProfile(ctx context.Context, ws, id string, revision int64) (*MappingProfile, error) {
	return queryOne[MappingProfile](ctx, s.DB(ctx), "SELECT "+mappingColumns+`
		FROM mapping_profiles p JOIN mapping_revisions r USING(workspace_id,id)
		WHERE p.workspace_id=$1 AND p.id=$2 AND r.revision=CASE WHEN $3=0 THEN p.revision ELSE $3 END`, ws, id, revision)
}

func (s *Store) SaveMappingProfile(ctx context.Context, ws string, p MappingProfile) (*MappingProfile, error) {
	db := s.DB(ctx)
	if p.ID == "" {
		p.ID = ids.New()
		if err := s.profileCapacity(ctx, ws, "mapping_profiles"); err != nil {
			return nil, err
		}
		err := db.QueryRow(ctx, `INSERT INTO mapping_profiles(workspace_id,id,name) VALUES($1,$2,$3) RETURNING revision`, ws, p.ID, p.Name).
			Scan(&p.Revision)
		if err != nil {
			return nil, err
		}
	} else {
		if p.Revision >= 100 {
			return nil, ErrConflict
		}
		err := db.QueryRow(ctx, `UPDATE mapping_profiles SET name=$4,revision=revision+1
			WHERE workspace_id=$1 AND id=$2 AND revision=$3 RETURNING revision`, ws, p.ID, p.Revision, p.Name).Scan(&p.Revision)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, mapErr(err)
		}
	}
	_, err := db.Exec(ctx, `INSERT INTO mapping_revisions(workspace_id,id,revision,name,definition) VALUES($1,$2,$3,$4,$5)`, ws, p.ID, p.Revision, p.Name, p.Definition)
	if err != nil {
		return nil, err
	}
	return &p, nil
}
