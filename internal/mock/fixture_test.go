package mock

import (
	"strings"
	"testing"

	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestMockFixtureEvaluationProfiles(t *testing.T) {
	for _, expr := range []string{`now().getFullYear() > 2020`, `size(uuid()) == 36`, `randomInt(1, 1) == 1`} {
		probe := api.MockRule{Method: "GET", Path: "/", Conditions: rules.Conditions{Expression: expr},
			Responses: []api.MockResponse{{Status: 200, Template: true, Body: "{{ pinned.id }}"}}}
		for _, modes := range [][]string{{"strict", "dynamic"}, {"dynamic", "strict"}} {
			for _, mode := range modes {
				if err := ValidateRuleProfile(probe, mode); (err != nil) != (mode == "strict") {
					t.Fatalf("%s %s: %v", mode, expr, err)
				}
			}
		}
	}
}

func TestMockScenarioTemplateLimitLeavesNoUsableReply(t *testing.T) {
	probe := api.MockRule{Method: "GET", Path: "/", Transition: &api.MockTransition{Scenario: "order", From: "started", To: "paid"},
		Responses: []api.MockResponse{{Status: 200, Template: true, Headers: map[string]string{"X-Dynamic": "{{ raw }}"}}}}
	compiled, err := compileRuleProfile(probe, "strict")
	if err != nil {
		t.Fatal(err)
	}
	reply, rendered := new(Service).render(t.Context(), compiled, &rules.Input{Body: []byte(strings.Repeat("a", 4097))}, 0, true, 0)
	if rendered || reply.Status != 500 || len(reply.Headers) != 1 {
		t.Fatal("an oversized rendered header was eligible to advance the scenario")
	}
}
