package rules

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"
	"cel.dev/cel-go/interpreter"
)

func celInstructionPolicy(env *cel.Env, checked *cel.Ast, profile CELProfile) interpreter.InterpretableDecoratorV2 {
	ranges := map[int64]bool{}
	if profile == StrictCEL {
		ast.PreOrderVisit(checked.NativeRep().Expr(), ast.NewExprVisitor(func(expr ast.Expr) {
			if expr.Kind() == ast.ComprehensionKind {
				ranges[expr.AsComprehension().IterRange().ID()] = true
			}
		}))
	}
	return func(step interpreter.InterpretableV2) (interpreter.InterpretableV2, error) {
		if call, ok := step.(interpreter.InterpretableCall); ok {
			switch call.Function() {
			case "split", "format", "replace", "join", "flatten":
				if call.Function() != "split" && profile != LegacyRouteCEL {
					return nil, fmt.Errorf("%s exceeds the supported allocation model", call.Function())
				}
				bounded, err := guardExpandingCall(env, call)
				if err != nil {
					return nil, err
				}
				step = bounded
			}
		}
		if ranges[step.ID()] {
			step = orderedRange{step}
		}
		return step, nil
	}
}

// Run the original CEL overload once, after checking the evaluated operands.
// Keeping the original binding preserves argument validation and formatting.
func guardExpandingCall(env *cel.Env, call interpreter.InterpretableCall) (interpreter.InterpretableV2, error) {
	name, id := call.Function(), call.OverloadID()
	if id == "" {
		id = name
	}
	bindings, err := env.Functions()[name].Bindings()
	if err != nil {
		return nil, err
	}
	for _, binding := range bindings {
		if binding.Operator != id {
			continue
		}
		return interpreter.NewCall(call.ID(), name, call.OverloadID(), call.Args(), func(args ...ref.Val) ref.Val {
			if !boundedExpandingOperands(name, args) {
				return types.NewErr("%s exceeds the CEL expansion limit", name)
			}
			switch {
			case binding.Unary != nil && len(args) == 1:
				return binding.Unary(args[0])
			case binding.Binary != nil && len(args) == 2:
				return binding.Binary(args[0], args[1])
			case binding.Function != nil:
				return binding.Function(args...)
			default:
				return types.NewErr("no such overload: %s", name)
			}
		}), nil
	}
	return nil, fmt.Errorf("%s exceeds the supported allocation model", name)
}

func boundedExpandingOperands(name string, args []ref.Val) bool {
	switch name {
	case "split":
		return boundedSplit(args)
	case "replace":
		text, textOK := args[0].(types.String)
		old, oldOK := args[1].(types.String)
		replacement, replacementOK := args[2].(types.String)
		if !textOK || !oldOK || !replacementOK {
			return true // The overload's type guard reports invalid arguments.
		}
		if max(len(text), len(old), len(replacement)) > MaxTransformedBody {
			return false
		}
		growth := len(replacement) - len(old)
		if growth <= 0 {
			return true
		}
		n := strings.Count(string(text), string(old))
		if len(args) == 4 {
			if count, ok := args[3].(types.Int); ok && count >= 0 && count < types.Int(n) {
				n = int(count)
			}
		}
		return n <= (MaxTransformedBody-len(text))/growth
	case "join":
		list, ok := args[0].(traits.Lister)
		if !ok {
			return true
		}
		n := list.Size().(types.Int)
		if n < 0 || n > maxOutputNodes {
			return false
		}
		remaining := MaxTransformedBody
		if len(args) == 2 && n > 1 {
			if separator, ok := args[1].(types.String); ok {
				if len(separator) > remaining/int(n-1) {
					return false
				}
				remaining -= len(separator) * int(n-1)
			}
		}
		for i := range n {
			value, ok := list.Get(i).(types.String)
			if !ok {
				return true
			} // The original join stops at the invalid item.
			remaining -= len(value)
			if remaining < 0 {
				return false
			}
		}
		return true
	case "format":
		format, ok := args[0].(types.String)
		if !ok {
			return true
		}
		// CEL's formatter consumes each argument once. Allow for escaping
		// and scalar precision before handing any container to the formatter.
		budget := legacyExpansion{bytes: MaxTransformedBody - len(format), nodes: maxOutputNodes}
		return budget.walk(args[1], 0, maxJSONDepth, true)
	case "flatten":
		levels := types.Int(1)
		if len(args) == 2 {
			var ok bool
			levels, ok = args[1].(types.Int)
			if !ok || levels < 0 {
				return true
			}
		}
		budget := legacyExpansion{bytes: MaxTransformedBody, nodes: maxOutputNodes}
		return budget.walk(args[0], 0, min(levels, maxJSONDepth)+1, false)
	}
	return false
}

func boundedSplit(args []ref.Val) bool {
	text, textOK := args[0].(types.String)
	separator, sepOK := args[1].(types.String)
	if !textOK || !sepOK {
		return true // Let CEL report the invalid argument type.
	}
	limit := -1
	if len(args) == 3 {
		n, ok := args[2].(types.Int)
		if !ok {
			return true
		}
		limit = int(n) // Match the pinned CEL extension's SplitN call.
	}
	// Bound the native slice to at most maxOutputNodes slots (3.2 MB
	// on 64-bit systems). In SplitN, a positive limit can reserve far
	// more slots than the returned length when separators are scarce.
	if limit >= 0 && limit <= maxOutputNodes || len(text) < maxOutputNodes {
		return true
	}
	if separator == "" {
		return utf8.RuneCountInString(string(text)) <= maxOutputNodes
	}
	if limit < 0 {
		return strings.Count(string(text), string(separator)) < maxOutputNodes
	}
	return false
}

type legacyExpansion struct {
	bytes int
	nodes int
}

// Count occurrences, including repeated elements backed by a shared CEL
// container. Stop before descending into a container that exhausts the budget.
func (b *legacyExpansion) walk(value ref.Val, depth int, levels types.Int, formatting bool) bool {
	b.nodes--
	// The upstream formatter builds intermediate strings for nested map
	// entries. Charge their copies before it is allowed to format.
	copies := 1
	if formatting {
		copies += depth
	}
	b.bytes -= 16 * copies
	if b.nodes < 0 || b.bytes < 0 || depth > maxJSONDepth {
		return false
	}
	if levels == 0 {
		return !formatting
	}
	switch v := value.(type) {
	case traits.Lister:
		n := v.Size().(types.Int)
		if n < 0 || n > types.Int(b.nodes) {
			return false
		}
		for i := range n {
			if !b.walk(v.Get(i), depth+1, levels-1, formatting) {
				return false
			}
		}
	case traits.Mapper:
		if !formatting {
			return true
		}
		it := v.Iterator()
		for it.HasNext() == types.True {
			key := it.Next()
			if !b.walk(key, depth+1, levels-1, true) || !b.walk(v.Get(key), depth+1, levels-1, true) {
				return false
			}
		}
	case types.String:
		if formatting {
			if len(v) > b.bytes/(6*copies) {
				return false
			}
			b.bytes -= 6 * copies * len(v)
		}
	case types.Bytes:
		if formatting {
			if len(v) > b.bytes/(6*copies) {
				return false
			}
			b.bytes -= 6 * copies * len(v)
		}
	default:
		if formatting {
			b.bytes -= 512 * copies
		}
	}
	return b.bytes >= 0
}

type orderedRange struct{ interpreter.InterpretableV2 }

func (r orderedRange) Eval(activation interpreter.Activation) ref.Val {
	return interpreter.EvalActivation(activation, r.Exec)
}

func (r orderedRange) Exec(frame *interpreter.ExecutionFrame) ref.Val {
	value := r.InterpretableV2.Exec(frame)
	m, ok := value.(traits.Mapper)
	if !ok {
		return value
	}
	return stableMap(m, frame.CheckInterrupt)
}

func stableMap(m traits.Mapper, interrupted func() bool) ref.Val {
	n := m.Size().(types.Int)
	if n < 0 || n > maxOutputNodes {
		return types.NewErr("map exceeds the stable iteration limit")
	}
	type keyOrder struct {
		value ref.Val
		text  string
		kind  string
	}
	ordered := make([]keyOrder, 0, int(n))
	var bytes int
	it := m.Iterator()
	for it.HasNext() == types.True {
		if interrupted() {
			return types.NewErr("operation interrupted")
		}
		key := it.Next()
		var text string
		switch k := key.(type) {
		case types.String:
			text = string(k)
		case types.Int:
			text = Stringify(int64(k))
		case types.Uint:
			text = Stringify(uint64(k))
		case types.Bool:
			text = Stringify(bool(k))
		case types.Double:
			if math.IsNaN(float64(k)) || math.IsInf(float64(k), 0) {
				return types.NewErr("invalid numeric map key")
			}
			text = Stringify(float64(k))
		default:
			return types.NewErr("unsupported key type for stable map iteration")
		}
		bytes += len(text)
		if bytes > MaxTransformedBody || len(ordered) >= int(n) {
			return types.NewErr("map exceeds the stable iteration limit")
		}
		ordered = append(ordered, keyOrder{key, text, key.Type().TypeName()})
	}
	slices.SortFunc(ordered, func(a, b keyOrder) int {
		if order := cmp.Compare(a.text, b.text); order != 0 {
			return order
		}
		return cmp.Compare(a.kind, b.kind)
	})
	keys := make([]ref.Val, len(ordered))
	for i, k := range ordered {
		keys[i] = k.value
	}
	return orderedMap{Mapper: m, keys: types.NewRefValList(types.DefaultTypeAdapter, keys)}
}

// Avoid delegating Fold to a native map implementation with randomized order.
type orderedMap struct {
	traits.Mapper
	keys traits.Lister
}

func (m orderedMap) Iterator() traits.Iterator { return m.keys.Iterator() }
