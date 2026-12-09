package httpapi

import (
	"context"
	"net/http"
	"strings"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/schema"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/danielgtaylor/huma/v2"
)

type MappingInput struct {
	Name       string                   `json:"name" minLength:"1" maxLength:"100"`
	Definition schema.MappingDefinition `json:"definition"`
}

func (s *Server) registerMappings() {
	const tag = "Mappings"
	read, write := perm(api.RoleViewer, "routes:read"), perm(api.RoleMember, "routes:write")
	reg(s, http.MethodGet, "/mapping-profiles", "list-mapping-profiles", tag, "List mapping profiles", read,
		func(ctx context.Context, _ *struct{}) (*Out[[]store.MappingProfile], error) {
			rows, err := s.store.MappingProfiles(ctx, mustPrincipal(ctx).WorkspaceID)
			return out(rows), s.mapStoreErr(err, "mapping profiles")
		})
	type revisionIn struct {
		IDIn
		Revision int64 `query:"revision" minimum:"1"`
	}
	reg(s, http.MethodGet, "/mapping-profiles/{id}", "get-mapping-profile", tag, "Read a pinned mapping revision", read,
		func(ctx context.Context, in *revisionIn) (*Out[store.MappingProfile], error) {
			row, err := s.store.MappingProfile(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.Revision)
			if err != nil {
				return nil, s.mapStoreErr(err, "mapping revision")
			}
			return out(*row), nil
		})
	save := func(ctx context.Context, id string, revision int64, input MappingInput) (*Out[store.MappingProfile], error) {
		name := strings.TrimSpace(input.Name)
		if name == "" {
			return nil, errInvalid("name", "Enter a profile name.")
		}
		if _, err := schema.CompileMapping(input.Definition); err != nil {
			return nil, errInvalid("definition", err.Error())
		}
		row, err := s.store.SaveMappingProfile(ctx, mustPrincipal(ctx).WorkspaceID, store.MappingProfile{
			ID: id, Name: name, Revision: revision, Definition: input.Definition,
		})
		if err != nil {
			return nil, s.mapStoreErr(err, "mapping revision")
		}
		if err := s.audit(ctx, "mapping.save", "mapping", row.ID, map[string]any{"revision": row.Revision}); err != nil {
			return nil, err
		}
		return out(*row), nil
	}
	regAtomic(s, http.MethodPost, "/mapping-profiles", "create-mapping-profile", tag, "Create a strict mapping", write,
		func(ctx context.Context, in *struct{ Body MappingInput }) (*Out[store.MappingProfile], error) {
			return save(ctx, "", 0, in.Body)
		}, status(http.StatusCreated))
	type editMappingIn struct {
		IDIn
		Body struct {
			MappingInput
			Revision int64 `json:"revision" minimum:"1"`
		}
	}
	regAtomic(s, http.MethodPut, "/mapping-profiles/{id}", "revise-mapping-profile", tag, "Save a new immutable mapping revision", write,
		func(ctx context.Context, in *editMappingIn) (*Out[store.MappingProfile], error) {
			return save(ctx, in.ID, in.Body.Revision, in.Body.MappingInput)
		})
	type previewIn struct {
		Body struct {
			ProfileID  string                    `json:"profile_id,omitempty" format:"uuid"`
			Revision   int64                     `json:"revision,omitempty" minimum:"1"`
			Definition *schema.MappingDefinition `json:"definition,omitempty"`
			Data       *string                   `json:"data,omitempty" maxLength:"262144"`
			EventID    string                    `json:"event_id,omitempty" format:"uuid"`
			Pinned     schema.PinnedInputs       `json:"pinned,omitempty"`
			Original   bool                      `json:"original,omitempty"`
		}
	}
	reg(s, http.MethodPost, "/previews/mapping", "preview-mapping", tag, "Evaluate a strict mapping offline using capture identity and time as default pins", read,
		func(ctx context.Context, in *previewIn) (*Out[schema.MappingResult], error) {
			b := in.Body
			if (b.Definition == nil) == (b.ProfileID == "") || (b.Data == nil) == (b.EventID == "") || b.Original && b.EventID == "" {
				return nil, errInvalid("definition", "Choose one mapping definition and one input source.")
			}
			var data []byte
			var vars map[string]any
			if b.EventID != "" {
				ev, err := s.computationEvent(ctx, b.EventID, b.Original)
				if err != nil {
					return nil, err
				}
				if b.Original {
					if err := s.audit(ctx, "event.diagnose", "event", ev.ID, map[string]any{"via": "mapping"}); err != nil {
						return nil, err
					}
				}
				input, defaults := store.CaptureMappingInput(ev, nil)
				data, vars = input.Body, input.Vars()
				b.Pinned = schema.OverridePins(defaults, b.Pinned)
			} else {
				data = []byte(*b.Data)
			}
			if b.ProfileID != "" {
				if b.Revision == 0 {
					return nil, errInvalid("revision", "Select a pinned mapping revision.")
				}
				row, err := s.store.MappingProfile(ctx, mustPrincipal(ctx).WorkspaceID, b.ProfileID, b.Revision)
				if err != nil {
					return nil, s.mapStoreErr(err, "mapping revision")
				}
				b.Definition = &row.Definition
			}
			m, err := schema.CompileMapping(*b.Definition)
			if err != nil {
				return nil, errInvalid("definition", err.Error())
			}
			result, err := m.EvaluateWithProvenance(ctx, data, vars, b.Pinned, b.Original)
			if err != nil {
				return nil, errInvalid("data", err.Error())
			}
			result.Revision = b.Revision
			return out(result), nil
		}, maxBody(768<<10), func(op *huma.Operation) { op.Metadata["offline"] = true })
}

func requireMappingGrant(p *auth.Principal) error {
	if !p.HasScope("routes:read") {
		return errForbidden("Using a mapping revision requires routes:read.")
	}
	return nil
}

func (s *Server) bindMapping(ctx context.Context, ref api.MappingReference) (*store.MappingProfile, error) {
	p := mustPrincipal(ctx)
	if err := requireMappingGrant(p); err != nil {
		return nil, err
	}
	row, err := s.store.ResolveMapping(ctx, p.WorkspaceID, ref)
	return row, s.mapStoreErr(err, "mapping revision")
}
