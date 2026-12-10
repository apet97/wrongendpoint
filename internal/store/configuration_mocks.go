package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/configuration"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
)

type configurationMockState struct {
	ID         string
	Definition configuration.PortableMock
	Boundary   string
	Valid      bool
}

func (s *Store) planConfigurationMocks(ctx context.Context, p *ConfigurationPlan, write bool) error {
	p.currentMocks = make(map[string]configurationMockState)
	wanted := make(map[string]configuration.PortableMock, len(p.document.Mocks))
	for _, m := range p.document.Mocks {
		wanted[m.Name] = m
	}
	for name, id := range p.prior.Mocks {
		load := s.GetMock
		if write {
			load = s.LockMock
		}
		m, err := load(ctx, p.ws, id)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if m != nil {
			rules, err := s.ListMockRules(ctx, p.ws, id)
			if err != nil {
				return err
			}
			current := configurationMockState{ID: id, Definition: configuration.PortableMock{Name: m.Name, Description: m.Description},
				Valid: m.Enabled && !m.RecordRequests && m.Profile == "strict" && m.ProjectID == nil}
			revisions := make(map[string]int64, len(rules))
			for _, rule := range rules {
				spec, ok := configuration.ProjectMockRule(rule)
				current.Valid = current.Valid && ok
				current.Definition.Rules = append(current.Definition.Rules, spec)
				revisions[rule.ID] = rule.Revision
			}
			slices.SortFunc(current.Definition.Rules, func(a, b configuration.PortableMockRule) int { return strings.Compare(a.Name, b.Name) })
			current.Boundary = configuration.Digest([]any{m.UpdatedAt.UTC(), revisions})
			p.currentMocks[name] = current
		}
		if _, ok := wanted[name]; !ok {
			p.Changes = append(p.Changes, ConfigurationChange{Kind: "mock", Name: name, Action: "remove"})
		}
	}
	for _, m := range p.document.Mocks {
		current := p.currentMocks[m.Name]
		if current.ID == "" {
			p.Changes = append(p.Changes, ConfigurationChange{Kind: "mock", Name: m.Name, Action: "create"})
		} else if !configurationMockMatches(current, m) {
			p.Changes = append(p.Changes, ConfigurationChange{Kind: "mock", Name: m.Name, Action: "update"})
		}
	}
	return nil
}

func configurationMockMatches(current configurationMockState, wanted configuration.PortableMock) bool {
	return current.Valid && configuration.Digest(current.Definition) == configuration.Digest(wanted)
}

func (s *Store) applyConfigurationMocks(ctx context.Context, p *ConfigurationPlan, b *ConfigurationBindings) error {
	b.Mocks = make(map[string]string)
	for _, m := range p.document.Mocks {
		current := p.currentMocks[m.Name]
		if configurationMockMatches(current, m) {
			b.Mocks[m.Name] = current.ID
			continue
		}
		id := current.ID
		if id == "" {
			created, err := s.CreateMock(ctx, p.ws, &api.Mock{Name: m.Name, Description: m.Description, Profile: "strict", Token: ids.Token(16)})
			if err != nil {
				return err
			}
			id = created.ID
		} else {
			// The plan holds this mock row lock. Keep its public token, and
			// reapply only the versioned rules and options.
			if err := affected(s.DB(ctx).Exec(ctx, `UPDATE mocks SET name=$3,description=$4,
				profile='strict',enabled=true,record_requests=false,project_id=NULL,updated_at=$5
				WHERE (workspace_id,id)=($1,$2)`, p.ws, id, m.Name, m.Description, time.Now())); err != nil {
				return err
			}
			if err := s.DeleteMockRules(ctx, s.DB(ctx), p.ws, id); err != nil {
				return err
			}
		}
		for _, spec := range m.Rules {
			rule := spec.Materialize(id)
			if _, err := s.CreateMockRule(ctx, s.DB(ctx), p.ws, &rule); err != nil {
				return err
			}
		}
		b.Mocks[m.Name] = id
	}
	for name, current := range p.currentMocks {
		if b.Mocks[name] == "" && current.ID != "" {
			if err := s.DeleteMock(ctx, p.ws, current.ID); err != nil {
				return err
			}
		}
	}
	return nil
}
