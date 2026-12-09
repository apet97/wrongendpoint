package store

import (
	"context"
	"errors"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
)

var ErrMockLimit = errors.New("mock resource limit exceeded")

type MockEnvironment struct {
	api.MockFixture
	Token     *string
	Sequences map[string]int64
}

const mockEnvironmentCols = `id,token,name,pinned_clock,pinned_id,seed,sequences,scenarios`

// LockMock serializes management mutations against request selection and reset.
func (s *Store) LockMock(ctx context.Context, ws, id string) (*api.Mock, error) {
	return queryOne[api.Mock](ctx, s.DB(ctx), `SELECT `+mockCols+` FROM mocks m WHERE workspace_id=$1 AND id=$2 FOR NO KEY UPDATE OF m`, ws, id)
}

func (s *Store) MockEnvironment(ctx context.Context, ws, mockID, id string) (*MockEnvironment, error) {
	return queryOne[MockEnvironment](ctx, s.DB(ctx), `SELECT `+mockEnvironmentCols+` FROM mock_environments
		WHERE workspace_id=$1 AND mock_id=$2 AND id=$3 AND suite_expires_at IS NULL`, ws, mockID, id)
}

func (s *Store) LockMockEnvironment(ctx context.Context, ws, mockID, id string) (*MockEnvironment, error) {
	return queryOne[MockEnvironment](ctx, s.DB(ctx), `SELECT `+mockEnvironmentCols+` FROM mock_environments
		WHERE workspace_id=$1 AND mock_id=$2 AND id=$3 FOR NO KEY UPDATE`, ws, mockID, id)
}

func (s *Store) ListMockFixtures(ctx context.Context, ws, mockID string) ([]MockEnvironment, error) {
	return queryAll[MockEnvironment](ctx, s.DB(ctx), `SELECT `+mockEnvironmentCols+` FROM mock_environments
		WHERE workspace_id=$1 AND mock_id=$2 AND token IS NOT NULL AND suite_expires_at IS NULL ORDER BY name,id LIMIT 32`, ws, mockID)
}

func (s *Store) CreateMockFixture(ctx context.Context, ws, mockID string, in api.MockFixtureInput) (*MockEnvironment, error) {
	created, err := queryOne[MockEnvironment](ctx, s.DB(ctx), `INSERT INTO mock_environments(workspace_id,mock_id,id,token,name,pinned_clock,pinned_id,seed)
		SELECT $1,$2,$3,$4,$5,$6,$7,$8 WHERE (SELECT count(*) FROM mock_environments
			WHERE workspace_id=$1 AND mock_id=$2 AND token IS NOT NULL AND suite_expires_at IS NULL)<32 RETURNING `+mockEnvironmentCols,
		ws, mockID, ids.New(), "f_"+ids.Token(16), in.Name, in.PinnedClock, in.PinnedID, in.Seed)
	if errors.Is(err, ErrNotFound) {
		return nil, ErrMockLimit
	}
	return created, err
}

func (s *Store) UpdateMockFixture(ctx context.Context, ws, mockID, id string, in api.MockFixtureInput) (*MockEnvironment, error) {
	return queryOne[MockEnvironment](ctx, s.DB(ctx), `UPDATE mock_environments SET name=$4,pinned_clock=$5,pinned_id=$6,seed=$7,
		sequences=CASE WHEN (pinned_clock,pinned_id,seed)=($5,$6,$7) THEN sequences ELSE '{}'::jsonb END,
		scenarios=CASE WHEN (pinned_clock,pinned_id,seed)=($5,$6,$7) THEN scenarios ELSE '{}'::jsonb END
		WHERE workspace_id=$1 AND mock_id=$2 AND id=$3 AND token IS NOT NULL RETURNING `+mockEnvironmentCols,
		ws, mockID, id, in.Name, in.PinnedClock, in.PinnedID, in.Seed)
}

func (s *Store) DeleteMockFixture(ctx context.Context, ws, mockID, id string) error {
	return affected(s.DB(ctx).Exec(ctx, `DELETE FROM mock_environments WHERE workspace_id=$1 AND mock_id=$2 AND id=$3 AND token IS NOT NULL`, ws, mockID, id))
}

func (s *Store) ResetMockFixture(ctx context.Context, ws, mockID, id string) error {
	db := s.DB(ctx)
	if err := affected(db.Exec(ctx, `UPDATE mock_environments SET sequences='{}',scenarios='{}' WHERE workspace_id=$1 AND mock_id=$2 AND id=$3`, ws, mockID, id)); err != nil {
		return err
	}
	if id == mockID {
		_, err := db.Exec(ctx, `UPDATE mock_rules SET hit_count=0 WHERE workspace_id=$1 AND mock_id=$2 AND hit_count>0`, ws, mockID)
		return err
	}
	return nil
}

func (s *Store) SaveMockState(ctx context.Context, ws, mockID string, env *MockEnvironment, ruleID string, count int64) error {
	db := s.DB(ctx)
	if err := affected(db.Exec(ctx, `UPDATE mock_environments SET sequences=$4,scenarios=$5 WHERE workspace_id=$1 AND mock_id=$2 AND id=$3`,
		ws, mockID, env.ID, env.Sequences, env.Scenarios)); err != nil {
		return err
	}
	if env.ID == mockID {
		return affected(db.Exec(ctx, `UPDATE mock_rules SET hit_count=$4 WHERE workspace_id=$1 AND mock_id=$2 AND id=$3`, ws, mockID, ruleID, count))
	}
	return nil
}
