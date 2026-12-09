package rules

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

type Template struct {
	literal []string
	parts   []*Expression
}

func CompileTemplate(text string) (*Template, error) {
	return CompileTemplateProfile(text, StrictCEL)
}

func CompileTemplateProfile(text string, profile CELProfile) (*Template, error) {
	if len(text) > MaxTransformedBody {
		return nil, errors.New("template exceeds the byte limit")
	}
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
		expr, err := CompileExpressionProfile(rest[i+2:i+2+j], false, profile)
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

func (t *Template) Constant() bool { return len(t.parts) == 0 }

func (t *Template) single() bool {
	return len(t.parts) == 1 && t.literal[0] == "" && t.literal[1] == ""
}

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
		value := Stringify(v)
		if sb.Len()+len(value) > MaxTransformedBody {
			return "", errors.New("rendered template exceeds the byte limit")
		}
		sb.WriteString(value)
	}
	suffix := t.literal[len(t.parts)]
	if sb.Len()+len(suffix) > MaxTransformedBody {
		return "", errors.New("rendered template exceeds the byte limit")
	}
	sb.WriteString(suffix)
	return sb.String(), nil
}

func (t *Template) Value(ctx context.Context, vars map[string]any) (any, error) {
	if t.single() {
		return t.parts[0].Eval(ctx, vars)
	}
	return t.Render(ctx, vars)
}

type JSONTemplate struct {
	root any
}

func CompileJSONTemplate(doc any) (*JSONTemplate, error) {
	return CompileJSONTemplateProfile(doc, StrictCEL)
}

func CompileJSONTemplateProfile(doc any, profile CELProfile) (*JSONTemplate, error) {
	count := 0
	root, err := compileNode(doc, &count, 0, profile)
	if err != nil {
		return nil, err
	}
	return &JSONTemplate{root: root}, nil
}

func compileNode(n any, count *int, depth int, profile CELProfile) (any, error) {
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
		return CompileTemplateProfile(t, profile)
	case map[string]any:
		out := make(map[string]any, len(t))
		for _, k := range slices.Sorted(maps.Keys(t)) {
			c, err := compileNode(t[k], count, depth+1, profile)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			out[k] = c
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i, v := range t {
			c, err := compileNode(v, count, depth+1, profile)
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}
			out[i] = c
		}
		return out, nil
	}
	return n, nil
}

func (j *JSONTemplate) Render(ctx context.Context, vars map[string]any) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, evalTimeout)
	defer cancel()
	remaining := MaxTransformedBody
	return renderNode(ctx, j.root, vars, &remaining)
}

func renderNode(ctx context.Context, n any, vars map[string]any, remaining *int) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch t := n.(type) {
	case *Template:
		value, err := t.Value(ctx, vars)
		if err != nil {
			return nil, err
		}
		size := len(Stringify(value))
		*remaining -= size
		if *remaining < 0 {
			return nil, errors.New("rendered template exceeds the byte limit")
		}
		return value, nil
	case map[string]any:
		out := make(map[string]any, len(t))
		for _, k := range slices.Sorted(maps.Keys(t)) {
			r, err := renderNode(ctx, t[k], vars, remaining)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			out[k] = r
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i, v := range t {
			r, err := renderNode(ctx, v, vars, remaining)
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}
			out[i] = r
		}
		return out, nil
	}
	return n, nil
}
