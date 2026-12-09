package mock

import (
	"context"
	"sort"
	"strings"

	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/store"
)

// resolveLegacy serves pre-cap imports within the usual selection deadline.
// The catalog retains only IDs, scenario names and matching order. At most
// one full rule is loaded at a time, under the locked configuration revision.
func (s *Service) resolveLegacy(ctx context.Context, m *store.ServeMock, in *rules.Input, eligible func(*compiledRule) bool) (*compiledRule, *mockRuleSet, error) {
	catalog := &mockRuleSet{rules: map[string]bool{}, scenarios: map[string]bool{}}
	method := strings.ToUpper(in.Method)
	var candidates []ruleOrder
	err := s.store.VisitMockRuleCandidates(ctx, m, func(row store.MockRuleCandidate) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(catalog.rules) >= store.MaxMockRules {
			return errMockRuleCount
		}
		catalog.rules[row.ID] = true
		if row.Scenario != "" {
			catalog.scenarios[row.Scenario] = true
		}
		candidateMethod := mockMethod(row.Method)
		if !row.Enabled || !matchesMethod(candidateMethod, method) {
			return nil
		}
		pattern, err := ParsePattern(row.Path)
		if err != nil {
			return nil
		}
		if _, match := pattern.Match(in.Path); !match {
			return nil
		}
		count := row.FieldConditions
		if strings.TrimSpace(row.Expression) != "" {
			count++
		}
		candidates = append(candidates, orderRule(row.ID, row.Priority, candidateMethod, pattern, count))
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].precedes(candidates[j]) })
	for _, candidate := range candidates {
		row, err := s.store.GetMockRule(ctx, m.WorkspaceID, m.ID, candidate.id)
		if err != nil {
			return nil, nil, err
		}
		rule, err := compileRuleProfile(*row, m.Profile)
		if err != nil {
			s.log.Warn("mock rule does not compile; rule skipped", "rule_id", row.ID)
			continue
		}
		if matched, _ := resolveWhen(ctx, []*compiledRule{rule}, in, eligible); matched != nil {
			return matched, catalog, nil
		}
	}
	return nil, catalog, nil
}
