package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/mock"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

type MockFixturePath struct {
	IDIn
	FixtureID string `path:"fixture_id" format:"uuid"`
}

func validateFixture(value *api.MockFixtureInput) error {
	value.Name = strings.TrimSpace(value.Name)
	if value.Name == "" || value.PinnedClock.IsZero() || strings.TrimSpace(value.PinnedID) == "" {
		return errInvalid("", "Supply a name, pinned clock and pinned ID.")
	}
	return nil
}

func (s *Server) registerMockFixtures(read, write auth.Permission) {
	const tag = "Mocks"
	format := func(m *api.Mock, row store.MockEnvironment) api.MockFixture {
		token := m.Token
		if row.Token != nil {
			token = *row.Token
		}
		row.URL = s.cfg.IngestBaseURL.String() + "/mock/" + token
		return row.MockFixture
	}
	reg(s, http.MethodGet, "/mocks/{id}/openapi", "export-mock-openapi", tag, "Generate OpenAPI for supported mock operations", read,
		func(ctx context.Context, in *IDIn) (*Out[api.MockOpenAPI], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			m, err := s.store.GetMock(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The mock")
			}
			rows, err := s.store.ListMockRules(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "Mock rules")
			}
			return out(mock.ExportOpenAPI(m.Name, rows)), nil
		})

	reg(s, http.MethodGet, "/mocks/{id}/fixtures", "list-mock-fixtures", tag, "List the default environment and named fixtures", read,
		func(ctx context.Context, in *IDIn) (*Out[[]api.MockFixture], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			m, err := s.store.GetMock(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The mock")
			}
			baseline, err := s.store.MockEnvironment(ctx, ws, in.ID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The default mock environment")
			}
			list, err := s.store.ListMockFixtures(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "Mock fixtures")
			}
			values := []api.MockFixture{format(m, *baseline)}
			for _, row := range list {
				values = append(values, format(m, row))
			}
			return out(values), nil
		})

	type createIn struct {
		IDIn
		Body api.MockFixtureInput
	}
	regAtomic(s, http.MethodPost, "/mocks/{id}/fixtures", "create-mock-fixture", tag, "Create an isolated mock fixture", write,
		func(ctx context.Context, in *createIn) (*Out[api.MockFixture], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			if err := validateFixture(&in.Body); err != nil {
				return nil, err
			}
			m, err := s.store.LockMock(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The mock")
			}
			row, err := s.store.CreateMockFixture(ctx, ws, in.ID, in.Body)
			if errors.Is(err, store.ErrMockLimit) {
				return nil, errLimit("A mock can have at most 32 named fixtures.")
			}
			if err != nil {
				return nil, s.mapStoreErr(err, "The fixture")
			}
			if err := s.audit(ctx, "mock_fixture.create", "mock_fixture", row.ID, map[string]any{"mock_id": in.ID}); err != nil {
				return nil, err
			}
			return out(format(m, *row)), nil
		}, status(http.StatusCreated))

	reg(s, http.MethodGet, "/mocks/{id}/fixtures/{fixture_id}", "get-mock-fixture", tag, "Get a mock fixture and its scenario state", read,
		func(ctx context.Context, in *MockFixturePath) (*Out[api.MockFixture], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			m, err := s.store.GetMock(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The mock")
			}
			row, err := s.store.MockEnvironment(ctx, ws, in.ID, in.FixtureID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The fixture")
			}
			return out(format(m, *row)), nil
		})

	type replaceIn struct {
		MockFixturePath
		Body api.MockFixtureInput
	}
	regAtomic(s, http.MethodPut, "/mocks/{id}/fixtures/{fixture_id}", "replace-mock-fixture", tag, "Edit a mock fixture", write,
		func(ctx context.Context, in *replaceIn) (*Out[api.MockFixture], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			if err := validateFixture(&in.Body); err != nil {
				return nil, err
			}
			m, err := s.store.LockMock(ctx, ws, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The mock")
			}
			row, err := s.store.UpdateMockFixture(ctx, ws, in.ID, in.FixtureID, in.Body)
			if err != nil {
				return nil, s.mapStoreErr(err, "The fixture")
			}
			if err := s.audit(ctx, "mock_fixture.update", "mock_fixture", row.ID, map[string]any{"mock_id": in.ID}); err != nil {
				return nil, err
			}
			return out(format(m, *row)), nil
		})

	regAtomic(s, http.MethodDelete, "/mocks/{id}/fixtures/{fixture_id}", "delete-mock-fixture", tag, "Delete a named mock fixture", write,
		func(ctx context.Context, in *MockFixturePath) (*struct{}, error) {
			ws := mustPrincipal(ctx).WorkspaceID
			if _, err := s.store.LockMock(ctx, ws, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "The mock")
			}
			if err := s.store.DeleteMockFixture(ctx, ws, in.ID, in.FixtureID); err != nil {
				return nil, s.mapStoreErr(err, "The fixture")
			}
			return nil, s.audit(ctx, "mock_fixture.delete", "mock_fixture", in.FixtureID, map[string]any{"mock_id": in.ID})
		}, status(http.StatusNoContent))

	regAtomic(s, http.MethodPost, "/mocks/{id}/fixtures/{fixture_id}/reset", "reset-mock-fixture", tag, "Reset one environment's sequences and scenarios", write,
		func(ctx context.Context, in *MockFixturePath) (*struct{}, error) {
			ws := mustPrincipal(ctx).WorkspaceID
			if _, err := s.store.LockMock(ctx, ws, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "The mock")
			}
			if err := s.store.ResetMockFixture(ctx, ws, in.ID, in.FixtureID); err != nil {
				return nil, s.mapStoreErr(err, "The fixture")
			}
			return nil, s.audit(ctx, "mock_fixture.reset", "mock_fixture", in.FixtureID, map[string]any{"mock_id": in.ID})
		}, status(http.StatusNoContent))
}
