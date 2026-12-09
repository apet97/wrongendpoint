package rules

import (
	"container/list"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"
	"cel.dev/cel-go/ext"
	"github.com/google/uuid"
)

const (
	MaxExpressionLength = 4096
	evalCostLimit       = 2_000_000
	evalTimeout         = 250 * time.Millisecond
	maxOutputNodes      = 200_000
)

type CELProfile string

const (
	StrictCEL      CELProfile = "strict-v1"
	DynamicMockCEL CELProfile = "dynamic-mock-v1"
	LegacyRouteCEL CELProfile = "legacy-route-v1"
)

// This revision identifies the fixed declarations, functions and evaluation limits.
const celEnvironmentVersion = 5

var environments = sync.OnceValues(func() (map[CELProfile]*cel.Env, error) {
	str := cel.MapType(cel.StringType, cel.StringType)
	options := []cel.EnvOption{
		cel.Variable("method", cel.StringType),
		cel.Variable("path", cel.StringType),
		cel.Variable("query", str),
		cel.Variable("headers", str),
		cel.Variable("body", cel.DynType),
		cel.Variable("raw", cel.StringType),
		cel.Variable("content_type", cel.StringType),
		cel.Variable("params", str),
		cel.Variable("event", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("pinned", cel.MapType(cel.StringType, cel.DynType)),
		cel.OptionalTypes(),
		cel.CrossTypeNumericComparisons(true),
		cel.DefaultUTCTimeZone(true),
		ext.Strings(ext.StringsMaxPrecision(100)),
		ext.Encoders(),
		ext.Math(),
		ext.Lists(),
		cel.ParserExpressionSizeLimit(MaxExpressionLength),
		cel.ParserRecursionLimit(64),
	}
	strict, err := cel.NewEnv(options...)
	if err != nil {
		return nil, err
	}
	volatile, err := strict.Extend(
		cel.Function("uuid", cel.Overload("uuid", nil, cel.StringType,
			cel.FunctionBinding(func(...ref.Val) ref.Val { return types.String(uuid.NewString()) }))),
		cel.Function("now", cel.Overload("now", nil, cel.TimestampType,
			cel.FunctionBinding(func(...ref.Val) ref.Val { return types.Timestamp{Time: time.Now().UTC()} }))),
		cel.Function("randomInt", cel.Overload("randomInt_int_int", []*cel.Type{cel.IntType, cel.IntType}, cel.IntType,
			cel.BinaryBinding(func(a, b ref.Val) ref.Val {
				lo, hi := int64(a.(types.Int)), int64(b.(types.Int))
				if hi < lo {
					return types.NewErr("randomInt: upper bound is below lower bound")
				}
				if hi == lo {
					return types.Int(lo)
				}
				span := uint64(hi-lo) + 1
				if span == 0 {
					return types.Int(int64(rand.Uint64())) //nolint:gosec
				}
				return types.Int(lo + int64(rand.Uint64N(span))) //nolint:gosec
			}))),
	)
	if err != nil {
		return nil, err
	}
	return map[CELProfile]*cel.Env{StrictCEL: strict, DynamicMockCEL: volatile, LegacyRouteCEL: volatile}, nil
})

type Expression struct {
	src string
	prg cel.Program
}

const (
	maxCompileEntries     = 256
	maxCompileWeight      = 4 << 20
	maxConcurrentCompiles = 4
)

type expressionKey struct {
	source             string
	profile            CELProfile
	boolean            bool
	environmentVersion int
	costLimit          uint64
}

type compileEntry struct {
	key        expressionKey
	expression *Expression
	err        error
	weight     int
}

var compileSlots = make(chan struct{}, maxConcurrentCompiles)
var expressionCache = struct {
	sync.Mutex
	entries map[expressionKey]*list.Element
	order   list.List
	weight  int
}{entries: make(map[expressionKey]*list.Element)}

func CompileExpression(src string, wantBool bool) (*Expression, error) {
	return CompileExpressionProfile(src, wantBool, StrictCEL)
}

func CompileExpressionProfile(src string, wantBool bool, profile CELProfile) (*Expression, error) {
	return compileExpression(expressionKey{strings.TrimSpace(src), profile, wantBool, celEnvironmentVersion, evalCostLimit})
}

func cachedExpression(key expressionKey) *compileEntry {
	expressionCache.Lock()
	defer expressionCache.Unlock()
	if el := expressionCache.entries[key]; el != nil {
		expressionCache.order.MoveToFront(el)
		return el.Value.(*compileEntry)
	}
	return nil
}

func compileExpression(key expressionKey) (*Expression, error) {
	if key.source == "" {
		return nil, errors.New("expression is empty")
	}
	if len(key.source) > MaxExpressionLength {
		return nil, fmt.Errorf("expression is longer than %d bytes", MaxExpressionLength)
	}
	if key.profile != StrictCEL && key.profile != DynamicMockCEL && key.profile != LegacyRouteCEL {
		return nil, errors.New("unknown CEL profile")
	}
	if entry := cachedExpression(key); entry != nil {
		return entry.expression, entry.err
	}
	compileSlots <- struct{}{}
	defer func() { <-compileSlots }()
	if entry := cachedExpression(key); entry != nil {
		return entry.expression, entry.err
	}

	e, err := compile(key)
	weight := 512 + 32*len(key.source)
	if err != nil {
		weight = 512 + len(key.source) + len(err.Error())
	}
	expressionCache.Lock()
	defer expressionCache.Unlock()
	if el := expressionCache.entries[key]; el != nil {
		entry := el.Value.(*compileEntry)
		return entry.expression, entry.err
	}
	for expressionCache.order.Len() >= maxCompileEntries || expressionCache.weight+weight > maxCompileWeight {
		last := expressionCache.order.Back()
		entry := last.Value.(*compileEntry)
		delete(expressionCache.entries, entry.key)
		expressionCache.weight -= entry.weight
		expressionCache.order.Remove(last)
	}
	expressionCache.entries[key] = expressionCache.order.PushFront(&compileEntry{key, e, err, weight})
	expressionCache.weight += weight
	return e, err
}

func compile(key expressionKey) (*Expression, error) {
	envs, err := environments()
	if err != nil {
		return nil, err
	}
	env := envs[key.profile]
	ast, iss := env.Compile(key.source)
	if iss != nil && iss.Err() != nil {
		return nil, fmt.Errorf("invalid expression: %s", cleanIssue(iss.Err().Error()))
	}
	if key.boolean {
		if t := ast.OutputType(); !t.IsExactType(cel.BoolType) && !t.IsExactType(cel.DynType) {
			return nil, fmt.Errorf("expression must evaluate to a boolean, but its type is %s", t)
		}
	}
	// The memory estimator counts the root at depth one. Use the same depth
	// limit as document inputs and results, with the estimator's size and traversal caps.
	sizer := types.NewSizeCalculator(types.SizeCalculatorMaxDepth(maxJSONDepth + 1))
	prg, err := env.Program(ast,
		cel.CostLimit(key.costLimit),
		cel.MemoryLimit(32<<20),
		cel.MemoryTracking(types.MemoryTrackerSizeCalculator(sizer)),
		cel.CustomDecoratorV2(celInstructionPolicy(env, ast, key.profile)),
		cel.InterruptCheckFrequency(100),
	)
	if err != nil {
		return nil, fmt.Errorf("invalid expression: %w", err)
	}
	return &Expression{src: key.source, prg: prg}, nil
}

func cleanIssue(msg string) string {
	msg = strings.TrimPrefix(msg, "ERROR: <input>:")
	if i := strings.Index(msg, "\n"); i > 0 {
		msg = msg[:i]
	}
	return strings.TrimSpace(msg)
}

func (e *Expression) Eval(ctx context.Context, vars map[string]any) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, evalTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out, _, err := e.prg.ContextEval(ctx, vars)
	if err != nil {
		msg := err.Error()
		switch {
		case strings.Contains(msg, "cost limit exceeded"):
			return nil, errors.New("expression exceeded the evaluation cost limit")
		case strings.Contains(msg, "interrupted"), errors.Is(ctx.Err(), context.DeadlineExceeded):
			return nil, errors.New("expression exceeded the evaluation time limit")
		}
		return nil, fmt.Errorf("expression failed: %s", msg)
	}
	budget := resultBudget{ctx: ctx, nodes: maxOutputNodes, bytes: MaxTransformedBody}
	return budget.convert(out, 0)
}

func (e *Expression) EvalBool(ctx context.Context, vars map[string]any) (bool, error) {
	v, err := e.Eval(ctx, vars)
	if err != nil {
		return false, err
	}
	b, ok := v.(bool)
	if !ok {
		return false, fmt.Errorf("expression returned %T, not a boolean", v)
	}
	return b, nil
}

type resultBudget struct {
	ctx   context.Context
	nodes int
	bytes int
}

func (b *resultBudget) convert(v ref.Val, depth int) (any, error) {
	if err := b.ctx.Err(); err != nil {
		return nil, err
	}
	b.nodes--
	b.bytes -= 16
	if b.nodes < 0 || b.bytes < 0 || depth > maxJSONDepth {
		return nil, errors.New("expression result is too large")
	}
	switch t := v.(type) {
	case types.Null:
		return nil, nil
	case types.Bool:
		return bool(t), nil
	case types.Int:
		return int64(t), nil
	case types.Uint:
		return uint64(t), nil
	case types.Double:
		f := float64(t)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, errors.New("expression produced a number that JSON cannot represent")
		}
		return f, nil
	case types.String:
		b.bytes -= len(t)
		if b.bytes < 0 {
			return nil, errors.New("expression result is too large")
		}
		return string(t), nil
	case types.Bytes:
		b.bytes -= base64.StdEncoding.EncodedLen(len(t))
		if b.bytes < 0 {
			return nil, errors.New("expression result is too large")
		}
		return base64.StdEncoding.EncodeToString(t), nil
	case types.Timestamp:
		return t.Time.UTC().Format(time.RFC3339Nano), nil
	case types.Duration:
		return t.Duration.String(), nil
	case *types.Optional:
		if !t.HasValue() {
			return nil, nil
		}
		return b.convert(t.GetValue(), depth+1)
	case *types.Err:
		return nil, t
	}
	switch t := v.(type) {
	case traits.Mapper:
		out := make(map[string]any)
		ordered := stableMap(t, func() bool { return b.ctx.Err() != nil })
		if failure, ok := ordered.(*types.Err); ok {
			return nil, failure
		}
		it := ordered.(traits.Mapper).Iterator()
		for it.HasNext() == types.True {
			k := it.Next()
			key, err := b.convert(k, depth+1)
			if err != nil {
				return nil, err
			}
			field := Stringify(key)
			if !utf8.ValidString(field) {
				return nil, errors.New("expression map key is invalid UTF-8")
			}
			if _, exists := out[field]; exists {
				return nil, errors.New("expression map keys collide in the JSON representation")
			}
			val, err := b.convert(t.Get(k), depth+1)
			if err != nil {
				return nil, err
			}
			out[field] = val
		}
		return out, nil
	case traits.Lister:
		n, ok := t.Size().(types.Int)
		if !ok || n < 0 || n > types.Int(b.nodes) {
			return nil, errors.New("expression list exceeds the result limit")
		}
		out := make([]any, 0, int(n))
		for i := types.Int(0); i < n; i++ {
			val, err := b.convert(t.Get(i), depth+1)
			if err != nil {
				return nil, err
			}
			out = append(out, val)
		}
		return out, nil
	}
	return nil, fmt.Errorf("expression returned unsupported type %s", v.Type().TypeName())
}

func Stringify(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		return strconv.FormatBool(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case uint64:
		return strconv.FormatUint(t, 10)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		b, err := json.Marshal(t)
		if err != nil {
			return ""
		}
		return string(b)
	}
}
