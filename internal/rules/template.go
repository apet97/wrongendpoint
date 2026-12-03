package rules

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Template is text with {{ expression }} placeholders.
type Template struct {
	literal []string      // len(parts)+1 literals around the expressions
	parts   []*Expression // compiled placeholders
}

// CompileTemplate parses text. Text without placeholders compiles to a constant.
func CompileTemplate(text string) (*Template, error) {
	t := &Template{}
	rest := text
	for {
		i := strings.Index(rest, "{{")
		if i < 0 {
			t.literal = append(t.literal, rest)
			return t, nil
		}
		j := strings.Index(rest[i+2:], "}}")
		if j < 0 {
			return nil, errors.New("template has an unclosed {{ placeholder")
		}
		expr, err := CompileExpression(rest[i+2:i+2+j], false)
		if err != nil {
			return nil, fmt.Errorf("placeholder {{%s}}: %w", rest[i+2:i+2+j], err)
		}
		t.literal = append(t.literal, rest[:i])
		t.parts = append(t.parts, expr)
		rest = rest[i+2+j+2:]
		if len(t.parts) > 100 {
			return nil, errors.New("template has too many placeholders")
		}
	}
}

// Constant reports whether the template has no placeholders.
func (t *Template) Constant() bool { return len(t.parts) == 0 }

// single reports whether the template is exactly one placeholder with no surrounding text.
func (t *Template) single() bool {
	return len(t.parts) == 1 && t.literal[0] == "" && t.literal[1] == ""
}

// Render evaluates the placeholders and joins the result as text.
func (t *Template) Render(ctx context.Context, vars map[string]any) (string, error) {
	if t.Constant() {
		return t.literal[0], nil
	}
	var sb strings.Builder
	for i, p := range t.parts {
		sb.WriteString(t.literal[i])
		v, err := p.Eval(ctx, vars)
		if err != nil {
			return "", err
		}
		sb.WriteString(Stringify(v))
	}
	sb.WriteString(t.literal[len(t.parts)])
	return sb.String(), nil
}

// Value evaluates the template. A template that is exactly one placeholder keeps the
// type of its result (number, object, ...); otherwise the result is a string.
func (t *Template) Value(ctx context.Context, vars map[string]any) (any, error) {
	if t.single() {
		return t.parts[0].Eval(ctx, vars)
	}
	return t.Render(ctx, vars)
}

// JSONTemplate is a JSON document whose string leaves may contain placeholders.
type JSONTemplate struct {
	root any // string leaves replaced by *Template where they have placeholders
}

// CompileJSONTemplate walks doc (decoded JSON) and compiles every templated string.
func CompileJSONTemplate(doc any) (*JSONTemplate, error) {
	count := 0
	root, err := compileNode(doc, &count, 0)
	if err != nil {
		return nil, err
	}
	return &JSONTemplate{root: root}, nil
}

func compileNode(n any, count *int, depth int) (any, error) {
	if depth > maxJSONDepth {
		return nil, errors.New("template is nested too deeply")
	}
	*count++
	if *count > 20_000 {
		return nil, errors.New("template is too large")
	}
	switch t := n.(type) {
	case string:
		if !strings.Contains(t, "{{") {
			return t, nil
		}
		return CompileTemplate(t)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, v := range t {
			c, err := compileNode(v, count, depth+1)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			out[k] = c
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i, v := range t {
			c, err := compileNode(v, count, depth+1)
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}
			out[i] = c
		}
		return out, nil
	}
	return n, nil
}

// Render produces the concrete JSON value.
func (j *JSONTemplate) Render(ctx context.Context, vars map[string]any) (any, error) {
	return renderNode(ctx, j.root, vars)
}

func renderNode(ctx context.Context, n any, vars map[string]any) (any, error) {
	switch t := n.(type) {
	case *Template:
		return t.Value(ctx, vars)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, v := range t {
			r, err := renderNode(ctx, v, vars)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			out[k] = r
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i, v := range t {
			r, err := renderNode(ctx, v, vars)
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}
			out[i] = r
		}
		return out, nil
	}
	return n, nil
}
