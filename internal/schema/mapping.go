package schema

import (
	"context"
	"errors"
	"maps"
	"regexp"
	"time"

	"github.com/apet97/wrongendpoint/internal/rules"
)

type MappingField struct {
	Name       string `json:"name" minLength:"1" maxLength:"100"`
	Expression string `json:"expression" minLength:"1" maxLength:"4096"`
}

type MappingDefinition struct {
	InputFormat  string         `json:"input_format" enum:"json,xml,csv,form"`
	OutputFormat string         `json:"output_format" enum:"json,xml,csv,form"`
	Fields       []MappingField `json:"fields,omitempty" maxItems:"32"`
	Expression   string         `json:"expression,omitempty" maxLength:"4096"`
	GroupingKey  string         `json:"grouping_key,omitempty" maxLength:"4096"`
}

type PinnedInputs = rules.PinnedInputs

type MappingResult struct {
	Output      string `json:"output"`
	Format      string `json:"format"`
	GroupingKey string `json:"grouping_key,omitempty"`
	Revision    int64  `json:"revision"`
	Protected   bool   `json:"protected"`
}

type CompiledMapping struct {
	definition MappingDefinition
	fields     []*rules.Expression
	expression *rules.Expression
	group      *rules.Expression
}

var fieldName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,99}$`)

func CompileMapping(def MappingDefinition) (*CompiledMapping, error) {
	for _, format := range []string{def.InputFormat, def.OutputFormat} {
		switch format {
		case "json", "xml", "csv", "form":
		default:
			return nil, errors.New("unsupported mapping format")
		}
	}
	if (def.Expression == "") == (len(def.Fields) == 0) || len(def.Fields) > 32 {
		return nil, errors.New("provide either one expression or up to 32 field mappings")
	}
	m := &CompiledMapping{definition: def}
	seen := map[string]bool{}
	for _, field := range def.Fields {
		if !fieldName.MatchString(field.Name) || seen[field.Name] {
			return nil, errors.New("field names must be valid and distinct")
		}
		seen[field.Name] = true
		expr, err := rules.CompileExpression(field.Expression, false)
		if err != nil {
			return nil, err
		}
		m.fields = append(m.fields, expr)
	}
	var err error
	if def.Expression != "" {
		m.expression, err = rules.CompileExpression(def.Expression, false)
		if err != nil {
			return nil, err
		}
	}
	if def.GroupingKey != "" {
		m.group, err = rules.CompileExpression(def.GroupingKey, false)
		if err != nil {
			return nil, err
		}
	}
	return m, nil
}

func (m *CompiledMapping) Evaluate(ctx context.Context, data []byte, source map[string]any, pinned PinnedInputs) (MappingResult, error) {
	return m.EvaluateWithProvenance(ctx, data, source, pinned, false)
}

func (m *CompiledMapping) EvaluateWithProvenance(ctx context.Context, data []byte, source map[string]any, pinned PinnedInputs, protected bool) (MappingResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	document, err := DecodeFormat(m.definition.InputFormat, data)
	if err != nil {
		return MappingResult{}, err
	}
	if m.definition.InputFormat == "json" {
		document, _ = rules.DecodeJSON(data) // DecodeFormat has already checked validity and the stricter bounds.
	}
	vars := maps.Clone(source)
	if vars == nil {
		vars = (&rules.Input{}).Vars()
	}
	stable := map[string]any{"id": pinned.ID}
	if pinned.Clock != nil {
		stable["clock"] = pinned.Clock.UTC().Format(time.RFC3339Nano)
	}
	if pinned.Draw != nil {
		stable["draw"] = *pinned.Draw
	}
	vars["body"], vars["raw"], vars["pinned"] = document, string(data), stable

	var result any
	if m.expression != nil {
		result, err = m.expression.Eval(ctx, vars)
		if err != nil {
			return MappingResult{}, err
		}
	} else {
		fields := make(map[string]any, len(m.fields))
		remaining := ConversionBytes
		for i, expression := range m.fields {
			v, err := expression.Eval(ctx, vars)
			if err != nil {
				return MappingResult{}, err
			}
			encoded, err := EncodeFormat("json", v)
			if err != nil {
				return MappingResult{}, err
			}
			remaining -= len(encoded)
			if remaining < 0 {
				return MappingResult{}, errors.New("mapped fields exceed the conversion limit")
			}
			fields[m.definition.Fields[i].Name] = v
		}
		result = fields
	}
	output, err := EncodeFormat(m.definition.OutputFormat, result)
	if err != nil {
		return MappingResult{}, err
	}
	entry := MappingResult{Output: output, Format: m.definition.OutputFormat, Protected: protected}
	if m.group != nil {
		value, err := m.group.Eval(ctx, vars)
		if err != nil {
			return MappingResult{}, err
		}
		key, ok := value.(string)
		if !ok || len(key) > 256 {
			return MappingResult{}, errors.New("a grouping key must be a string of at most 256 bytes")
		}
		entry.GroupingKey = key
	}
	return entry, nil
}

func (r MappingResult) ContentType() string {
	switch r.Format {
	case "xml":
		return "application/xml"
	case "csv":
		return "text/csv"
	case "form":
		return "application/x-www-form-urlencoded"
	default:
		return "application/json"
	}
}

// OverridePins applies explicitly supplied values over consumer defaults.
func OverridePins(defaults, overrides PinnedInputs) PinnedInputs {
	if overrides.Clock != nil {
		defaults.Clock = overrides.Clock
	}
	if overrides.ID != "" {
		defaults.ID = overrides.ID
	}
	if overrides.Draw != nil {
		defaults.Draw = overrides.Draw
	}
	return defaults
}
