package workflow

import (
	"testing"

	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestWorkflowStrictDefinitionAfterLegacyCache(t *testing.T) {
	for _, expression := range []string{"now() > timestamp(0)", "uuid() != ''", "randomInt(0, 1) > 0"} {
		if _, err := rules.CompileExpressionProfile(expression, true, rules.LegacyRouteCEL); err != nil {
			t.Fatal(err)
		}
		if err := Validate(api.WorkflowDefinition{Name: "strict", Steps: []api.WorkflowStep{{ID: "branch", Kind: "branch", When: expression}}}); err == nil {
			t.Fatalf("accepted volatile condition %q", expression)
		}
		if _, err := rules.CompileExpressionProfile(expression, true, rules.LegacyRouteCEL); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWorkflowDefinitionRejectsInvalidEdgesAndBounds(t *testing.T) {
	for _, steps := range [][]api.WorkflowStep{
		{{ID: "disconnected", Kind: "join", After: []string{"missing", "alsoMissing"}}},
		{{ID: "loop", Kind: "delay", Seconds: 1, Repeat: 9}},
		{{ID: "loop", Kind: "delay", Seconds: 1, After: []string{"loop"}}},
	} {
		if err := Validate(api.WorkflowDefinition{Name: "invalid", Steps: steps}); err == nil {
			t.Fatalf("accepted %v", steps)
		}
	}
}

func TestWorkflowAndGatewayStrictCacheOrder(t *testing.T) {
	for _, expression := range []string{"string(now())", "uuid()", "string(randomInt(1, 2))"} {
		for _, warmFirst := range []bool{true, false} {
			if warmFirst {
				if _, err := rules.CompileExpressionProfile(expression, false, rules.LegacyRouteCEL); err != nil {
					t.Fatal(err)
				}
			}
			if err := rules.ValidateGatewayPolicy("count", expression, "", 0, true, 0, 10, 0, false); err == nil {
				t.Fatalf("strict gateway accepted %q", expression)
			}
			if _, err := rules.CompileExpressionProfile(expression, false, rules.LegacyRouteCEL); err != nil {
				t.Fatal(err)
			}
		}
	}
}
