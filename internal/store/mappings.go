package store

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/apet97/wrongendpoint/internal/rules"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/schema"
	"github.com/apet97/wrongendpoint/pkg/api"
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

// ResolveMapping requires an exact revision. The current revision is never a
// substitute when a consumer recovers a pinned definition.
func (s *Store) ResolveMapping(ctx context.Context, ws string, ref api.MappingReference) (*MappingProfile, error) {
	if !ids.Valid(ref.ID) || ref.Revision < 1 {
		return nil, ErrNotFound
	}
	return s.MappingProfile(ctx, ws, ref.ID, ref.Revision)
}

func (s *Store) EvaluateMapping(ctx context.Context, ws string, ref api.MappingReference, data []byte, vars map[string]any, pinned schema.PinnedInputs, protected bool) (schema.MappingResult, error) {
	row, err := s.ResolveMapping(ctx, ws, ref)
	if err != nil {
		return schema.MappingResult{}, err
	}
	mapping, err := schema.CompileMapping(row.Definition)
	if err != nil {
		return schema.MappingResult{}, err
	}
	if ref.Pinned != nil {
		pinned = schema.OverridePins(pinned, *ref.Pinned)
	}
	result, err := mapping.EvaluateWithProvenance(ctx, data, vars, pinned, protected)
	result.Revision = ref.Revision
	return result, err
}

// CaptureMappingInput defaults pins to capture identity and time. The visible
// projection omits verification metadata alongside other protected findings.
func CaptureMappingInput(ev *EventRow, projection *api.Redaction) (*rules.Input, schema.PinnedInputs) {
	input := *ev
	// PostgreSQL persists microsecond precision. Ingest can evaluate a
	// grouping mapping before the capture has made that round trip.
	input.ReceivedAt = ev.ReceivedAt.UTC().Truncate(time.Microsecond)
	if projection != nil {
		input.Headers = slices.Clone(ev.Headers)
		input.Project(*projection)
	}
	return input.Input(), schema.PinnedInputs{Clock: &input.ReceivedAt, ID: ev.ID}
}
