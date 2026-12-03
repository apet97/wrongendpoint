package rules

import (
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

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"
	"cel.dev/cel-go/ext"
	"github.com/google/uuid"
)

// Limits for expression evaluation. They bound CPU regardless of the input document.
const (
	MaxExpressionLength = 4096
	evalCostLimit       = 2_000_000
	evalTimeout         = 250 * time.Millisecond
	maxOutputNodes      = 200_000
)

var (
	envOnce sync.Once
	celEnv  *cel.Env
	envErr  error
)

func environment() (*cel.Env, error) {
	envOnce.Do(func() {
		str := cel.MapType(cel.StringType, cel.StringType)
		celEnv, envErr = cel.NewEnv(
			cel.Variable("method", cel.StringType),
			cel.Variable("path", cel.StringType),
			cel.Variable("query", str),
			cel.Variable("headers", str),
			cel.Variable("body", cel.DynType),
			cel.Variable("raw", cel.StringType),
			cel.Variable("content_type", cel.StringType),
			cel.Variable("params", str),
			cel.Variable("event", cel.MapType(cel.StringType, cel.DynType)),
			cel.OptionalTypes(),
			cel.CrossTypeNumericComparisons(true),
			cel.DefaultUTCTimeZone(true),
			ext.Strings(),
			ext.Encoders(),
			ext.Math(),
			ext.Lists(),
			cel.ParserExpressionSizeLimit(MaxExpressionLength),
			cel.ParserRecursionLimit(64),
			// Helper functions. They have no side effects and no access to the host.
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
	})
	return celEnv, envErr
}

// Expression is a compiled CEL expression.
type Expression struct {
	src string
	prg cel.Program
}

var exprCache sync.Map // "bool|src" or "any|src" -> *Expression or error

// CompileExpression compiles src. When wantBool is set, the expression must be boolean.
// Compiled programs are immutable and cached.
func CompileExpression(src string, wantBool bool) (*Expression, error) {
	src = strings.TrimSpace(src)
	if src == "" {
		return nil, errors.New("expression is empty")
	}
	if len(src) > MaxExpressionLength {
		return nil, fmt.Errorf("expression is longer than %d characters", MaxExpressionLength)
	}
	key := "any|" + src
	if wantBool {
		key = "bool|" + src
	}
	if v, ok := exprCache.Load(key); ok {
		if e, ok := v.(*Expression); ok {
			return e, nil
		}
		return nil, v.(error)
	}
	e, err := compile(src, wantBool)
	if err != nil {
		exprCache.Store(key, err)
		return nil, err
	}
	exprCache.Store(key, e)
	return e, nil
}

func compile(src string, wantBool bool) (*Expression, error) {
	env, err := environment()
	if err != nil {
		return nil, err
	}
	ast, iss := env.Compile(src)
	if iss != nil && iss.Err() != nil {
		return nil, fmt.Errorf("invalid expression: %s", cleanIssue(iss.Err().Error()))
	}
	if wantBool {
		if t := ast.OutputType(); !t.IsExactType(cel.BoolType) && !t.IsExactType(cel.DynType) {
			return nil, fmt.Errorf("expression must evaluate to a boolean, but its type is %s", t)
		}
	}
	prg, err := env.Program(ast,
		cel.EvalOptions(cel.OptOptimize),
		cel.CostLimit(evalCostLimit),
		cel.InterruptCheckFrequency(100),
	)
	if err != nil {
		return nil, fmt.Errorf("invalid expression: %w", err)
	}
	return &Expression{src: src, prg: prg}, nil
}

func cleanIssue(msg string) string {
	msg = strings.TrimPrefix(msg, "ERROR: <input>:")
	if i := strings.Index(msg, "\n"); i > 0 {
		msg = msg[:i]
	}
	return strings.TrimSpace(msg)
}

// Eval runs the expression and returns a JSON-compatible Go value.
func (e *Expression) Eval(ctx context.Context, vars map[string]any) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, evalTimeout)
	defer cancel()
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
	budget := maxOutputNodes
	return toNative(out, &budget)
}

// EvalBool runs a boolean expression. Evaluation errors (for example a missing field)
// are returned so that callers can show them; routing treats them as "no match".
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

// toNative converts a CEL value to plain Go data that encoding/json can serialize.
func toNative(v ref.Val, budget *int) (any, error) {
	*budget--
	if *budget < 0 {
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
		return string(t), nil
	case types.Bytes:
		return base64.StdEncoding.EncodeToString(t), nil
	case types.Timestamp:
		return t.Time.UTC().Format(time.RFC3339Nano), nil
	case types.Duration:
		return t.Duration.String(), nil
	case *types.Optional:
		if !t.HasValue() {
			return nil, nil
		}
		return toNative(t.GetValue(), budget)
	case *types.Err:
		return nil, t
	}
	switch t := v.(type) {
	case traits.Mapper:
		out := make(map[string]any)
		it := t.Iterator()
		for it.HasNext() == types.True {
			k := it.Next()
			key, err := toNative(k, budget)
			if err != nil {
				return nil, err
			}
			val, err := toNative(t.Get(k), budget)
			if err != nil {
				return nil, err
			}
			out[Stringify(key)] = val
		}
		return out, nil
	case traits.Lister:
		n, ok := t.Size().(types.Int)
		if !ok {
			return nil, errors.New("list has no size")
		}
		out := make([]any, 0, int(n))
		for i := types.Int(0); i < n; i++ {
			val, err := toNative(t.Get(i), budget)
			if err != nil {
				return nil, err
			}
			out = append(out, val)
		}
		return out, nil
	}
	return nil, fmt.Errorf("expression returned unsupported type %s", v.Type().TypeName())
}

// Stringify renders a value for interpolation into text.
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
