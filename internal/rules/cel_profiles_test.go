package rules

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"

	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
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

func TestCELProfileMemoryDepthMatchesDocumentLimit(t *testing.T) {
	expr, err := CompileExpression("body", false)
	if err != nil {
		t.Fatal(err)
	}
	var body any = "leaf"
	for range maxJSONDepth {
		body = []any{body}
	}
	if _, err := expr.Eval(t.Context(), map[string]any{"body": body}); err != nil {
		t.Errorf("document at the permitted depth was rejected: %v", err)
	}
	if _, err := expr.Eval(t.Context(), map[string]any{"body": []any{body}}); err == nil || !strings.Contains(err.Error(), "memory limit") {
		t.Errorf("document beyond the permitted depth was not bounded: %v", err)
	}
}

func TestCELProfileExpandingOverloadsFailBeforeAllocation(t *testing.T) {
	for _, profile := range []CELProfile{StrictCEL, DynamicMockCEL} {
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

func TestCELProfileLegacyBoundedExpansion(t *testing.T) {
	for source, want := range map[string]any{
		`['a','b'].join('-')`:         "a-b",
		`body.parts.join('-')`:        "a-b",
		`'%s:%d'.format(['count',2])`: "count:2",
		`'a-a'.replace('a','word',1)`: "word-a",
		`size([[1],[2,3]].flatten())`: int64(3),
	} {
		e, err := CompileExpressionProfile(source, false, LegacyRouteCEL)
		if err != nil {
			t.Fatal(err)
		}
		got, err := e.Eval(t.Context(), map[string]any{"body": map[string]any{"parts": []string{"a", "b"}}})
		if err != nil || got != want {
			t.Fatalf("%s returned %v, %v", source, got, err)
		}
	}
	raw := strings.Repeat("x", MaxTransformedBody)
	var nested any = "x"
	for range 6 {
		nested = []any{nested, nested, nested, nested, nested, nested, nested, nested}
	}
	for _, source := range []string{
		`size(raw.replace('',raw))`, `size(['a','b'].join(raw))`,
		`size('%s'.format([raw]))`,
	} {
		e, err := CompileExpressionProfile(source, false, LegacyRouteCEL)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.Eval(t.Context(), map[string]any{"raw": raw}); err == nil || !strings.Contains(err.Error(), "expansion limit") {
			t.Fatalf("%s did not reject expansion before invoking the overload: %v", source, err)
		}
	}
	// Measure the flatten preflight directly so the CEL input memory
	// tracker cannot reject the shared container before the call is reached.
	if boundedExpandingOperands("flatten", []ref.Val{types.DefaultTypeAdapter.NativeToValue(nested), types.Int(10)}) {
		t.Fatal("flatten preflight accepted oversized expansion")
	}
}

func TestCELProfileSplitAllocation(t *testing.T) {
	raw := strings.Repeat("|", 3<<20)
	// CEL's cost observer can allocate a rune slice while measuring the
	// input under -race. Allow that accounting and interpreter overhead
	// while excluding the 48 MiB native split backing array.
	allocationCeiling := uint64(4*len(raw) + (2 << 20))
	for _, profile := range []CELProfile{StrictCEL, DynamicMockCEL, LegacyRouteCEL} {
		t.Run(string(profile), func(t *testing.T) {
			for source, want := range map[string]int64{
				"size('a|b|c'.split('|'))":                    3,
				"size(raw.split('|', 2))":                     2,
				"size(raw.split('|', 0))":                     0,
				"size('x'.split('|', 4000000))":               1,
				"size('é🙂'.split(''))":                        2,
				"size('é🙂'.split('', 1))":                     1,
				"size(body.text.split(body.sep, body.limit))": 2,
			} {
				e, err := CompileExpressionProfile(source, false, profile)
				if err != nil {
					t.Fatal(err)
				}
				got, err := e.Eval(t.Context(), map[string]any{
					"raw": raw, "body": map[string]any{"text": "a|b|c", "sep": "|", "limit": 2},
				})
				if err != nil || got != want {
					t.Fatalf("%s = %v, %v, want %d", source, got, err, want)
				}
			}
			for _, source := range []string{
				"size(raw.split('|'))", "size(raw.split(''))",
				"size(raw.split('|', -1))", "size(raw.split('absent', 4000000))",
			} {
				e, err := CompileExpressionProfile(source, false, profile)
				if err != nil {
					t.Fatal(err)
				}
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				_, err = e.Eval(t.Context(), map[string]any{"raw": raw})
				runtime.ReadMemStats(&after)
				if allocated := after.TotalAlloc - before.TotalAlloc; allocated > allocationCeiling {
					t.Errorf("%s allocated %d bytes before rejection", source, allocated)
				}
				if err == nil || !strings.Contains(err.Error(), "expansion limit") {
					t.Errorf("%s did not report the split expansion limit: %v", source, err)
				}
			}
		})
	}
}
