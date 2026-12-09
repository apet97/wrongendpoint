package rules

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

func TestCELProfileWarmOrderAndPinnedValues(t *testing.T) {
	for _, expression := range []string{"now()", "uuid()", "randomInt(1,9)"} {
		for i, profiles := range [][]CELProfile{
			{StrictCEL, DynamicMockCEL, LegacyRouteCEL},
			{LegacyRouteCEL, DynamicMockCEL, StrictCEL},
			{DynamicMockCEL, StrictCEL, LegacyRouteCEL},
		} {
			source := fmt.Sprintf("{'call': %s, 'order': %d}", expression, i)
			for _, profile := range profiles {
				compiled, err := CompileExpressionProfile(source, false, profile)
				if (profile == StrictCEL) != (err != nil) {
					t.Fatalf("%s %s: %v", profile, expression, err)
				}
				if err == nil {
					if _, err = compiled.Eval(context.Background(), nil); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
		if _, err := CompileJSONTemplate(map[string]any{"nested": []any{"{{ " + expression + " }}"}}); err == nil {
			t.Fatalf("nested %s compiled as strict", expression)
		}
	}
	e, err := CompileExpression("timestamp(pinned.clock).getFullYear() == 2026 && pinned.id == 'same' && pinned.draw == 42", true)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		result, err := e.EvalBool(context.Background(), map[string]any{"pinned": map[string]any{"clock": "2026-12-08T00:00:00Z", "id": "same", "draw": int64(42)}})
		if !result || err != nil {
			t.Fatalf("pinned result = %t, %v", result, err)
		}
	}
	if _, err := CompileExpression("'uuid() now() randomInt()' != ''", true); err != nil {
		t.Fatalf("literal text was treated as a call: %v", err)
	}
}

func TestCompileCacheConcurrentLimitsAndEviction(t *testing.T) {
	var workers sync.WaitGroup
	for worker := range 8 {
		workers.Go(func() {
			for i := range 100 {
				source := fmt.Sprintf("method == 'unique-%d-%d'", worker, i)
				if _, err := CompileExpression(source, true); err != nil {
					t.Error(err)
				}
				if _, err := CompileExpression(source+" ?", true); err == nil {
					t.Error("invalid expression compiled")
				}
				expressionCache.Lock()
				count, weight := len(expressionCache.entries), expressionCache.weight
				expressionCache.Unlock()
				if count > maxCompileEntries || weight > maxCompileWeight || len(compileSlots) > maxConcurrentCompiles {
					t.Errorf("cache or compiler exceeded its bound: %d/%d", count, weight)
				}
			}
		})
	}
	workers.Wait()
	if _, err := CompileExpression("'string'", true); err == nil {
		t.Fatal("boolean compile accepted string")
	}
	if _, err := CompileExpression("'string'", false); err != nil {
		t.Fatal(err)
	}
}

func TestCELProfileExpandingOverloadsFailBeforeAllocation(t *testing.T) {
	for _, profile := range []CELProfile{StrictCEL, DynamicMockCEL, LegacyRouteCEL} {
		for _, source := range []string{
			`size(raw.replace("", raw))`, `size(["a","b"].join(raw))`,
			`size("%s".format([raw]))`, `size([[raw]].flatten())`,
		} {
			if _, err := CompileExpressionProfile(source, false, profile); err == nil {
				t.Fatalf("%s admitted expanding call %s", profile, source)
			}
			if n := testing.AllocsPerRun(50, func() {
				_, _ = CompileExpressionProfile(source, false, profile)
			}); n > 10 {
				t.Fatalf("%s rejection allocated %.0f objects on a warm cache", profile, n)
			}
		}
	}
}
