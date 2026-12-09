package mock

import (
	"context"
	"errors"

	"github.com/apet97/wrongendpoint/internal/store"
)

const mockCacheWeight = 64 << 20
const mockCacheEntries = 64

var errMockSnapshot = errors.New("load compiled mock configuration")

type mockRuleKey struct {
	workspace, mock, profile string
	revision                 int64
}

func rulesKey(m *store.ServeMock) mockRuleKey {
	return mockRuleKey{m.WorkspaceID, m.ID, m.Profile, m.RulesRevision}
}

type mockRuleSet struct {
	compiled         []*compiledRule
	rules, scenarios map[string]bool
	weight           int64
}

func (s *Service) cachedRules(key mockRuleKey) *mockRuleSet {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.compiled[key]
}

// Compile a bounded snapshot outside the selection transaction. One loader
// per process bounds concurrent decoding and compilation during cache misses.
func (s *Service) loadRules(ctx context.Context, m *store.ServeMock) error {
	select {
	case s.compiler <- struct{}{}:
		defer func() { <-s.compiler }()
	case <-ctx.Done():
		return ctx.Err()
	}
	key := rulesKey(m)
	if s.cachedRules(key) != nil {
		return nil
	}
	if m.RulesBytes > store.MaxMockRulesBytes {
		return errors.New("the mock exceeds its rule configuration limit")
	}
	rows, err := s.store.MockRuleSnapshot(ctx, m)
	if err != nil {
		return err
	}
	if len(rows) > 500 {
		return errors.New("the mock exceeds its rule count limit")
	}
	entry := &mockRuleSet{rules: map[string]bool{}, scenarios: map[string]bool{}, weight: 4*m.RulesBytes + 4096}
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry.rules[row.ID] = true
		if row.Transition != nil {
			entry.scenarios[row.Transition.Scenario] = true
		}
		if !row.Enabled {
			continue
		}
		rule, err := compileRuleProfile(row, m.Profile)
		if err != nil {
			s.log.Warn("mock rule does not compile; rule skipped", "rule_id", row.ID)
			continue
		}
		entry.compiled = append(entry.compiled, rule)
	}
	sortRules(entry.compiled)
	s.mu.Lock()
	defer s.mu.Unlock()
	for candidate, previous := range s.compiled {
		if candidate.mock == key.mock && candidate.workspace == key.workspace {
			delete(s.compiled, candidate)
			s.compiledWeight -= previous.weight
		}
	}
	if len(s.compiled) >= mockCacheEntries || s.compiledWeight+entry.weight > mockCacheWeight {
		clear(s.compiled)
		s.compiledWeight = 0
	}
	s.compiled[key] = entry
	s.compiledWeight += entry.weight
	return nil
}
