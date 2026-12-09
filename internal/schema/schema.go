package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

var printer = message.NewPrinter(language.English)

type denyLoader struct{}

func (denyLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("external schema references are not allowed (%s)", url)
}

type Schema struct {
	s *jsonschema.Schema
}

const maxSchemaBytes = 256 << 10

func Compile(doc any) (*Schema, error) {
	if doc == nil {
		return nil, errors.New("schema is empty")
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("schema is not valid JSON: %w", err)
	}
	if len(raw) > maxSchemaBytes {
		return nil, fmt.Errorf("schema is larger than %d bytes", maxSchemaBytes)
	}
	parsed, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("schema is not valid JSON: %w", err)
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(denyLoader{})
	const url = "urn:wrongendpoint:schema"
	if err := c.AddResource(url, parsed); err != nil {
		return nil, fmt.Errorf("invalid schema: %s", clean(err))
	}
	s, err := c.Compile(url)
	if err != nil {
		return nil, fmt.Errorf("invalid schema: %s", clean(err))
	}
	return &Schema{s: s}, nil
}

func clean(err error) string {
	return strings.ReplaceAll(err.Error(), "urn:wrongendpoint:schema", "schema")
}

func (s *Schema) ValidateBytes(data []byte) []string {
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return []string{"the document is not valid JSON"}
	}
	return s.validate(inst)
}

func (s *Schema) Validate(doc any) []string {
	raw, err := json.Marshal(doc)
	if err != nil {
		return []string{"the document cannot be encoded as JSON"}
	}
	return s.ValidateBytes(raw)
}

const maxViolations = 25

func (s *Schema) validate(inst any) []string {
	err := s.s.Validate(inst)
	if err == nil {
		return nil
	}
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return []string{err.Error()}
	}
	var out []string
	collect(ve, &out)
	sort.Strings(out)
	if len(out) > maxViolations {
		out = append(out[:maxViolations], fmt.Sprintf("… and %d more", len(out)-maxViolations))
	}
	if len(out) == 0 {
		out = []string{clean(err)}
	}
	return out
}

func collect(ve *jsonschema.ValidationError, out *[]string) {
	if len(ve.Causes) == 0 {
		loc := "/" + strings.Join(ve.InstanceLocation, "/")
		if len(ve.InstanceLocation) == 0 {
			loc = "(root)"
		}
		*out = append(*out, loc+": "+ve.ErrorKind.LocalizedString(printer))
		return
	}
	for _, c := range ve.Causes {
		if len(*out) > 4*maxViolations {
			return
		}
		collect(c, out)
	}
}

// Infer describes the types of visible JSON fields. Heterogeneous arrays keep
// unconstrained items. Bound work and output before returning a derived schema.
func Infer(data []byte) (map[string]any, error) {
	return infer(data, "")
}

func infer(data []byte, omitted string) (map[string]any, error) {
	if len(data) > maxSchemaBytes {
		return nil, errors.New("the document exceeds the inference limit")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc any
	if !json.Valid(data) || dec.Decode(&doc) != nil {
		return nil, errors.New("the visible document is not valid JSON")
	}
	remaining := 4096
	omittedField := func(value any) bool {
		actual, ok := value.(string)
		return omitted != "" && ok && actual == omitted
	}
	var visit func(any, int) (map[string]any, error)
	visit = func(v any, depth int) (map[string]any, error) {
		remaining--
		if remaining < 0 || depth > 32 {
			return nil, errors.New("the document exceeds the inference limit")
		}
		s := map[string]any{}
		switch x := v.(type) {
		case map[string]any:
			props := map[string]any{}
			for k, child := range x {
				if omittedField(child) {
					continue
				}
				shape, err := visit(child, depth+1)
				if err != nil {
					return nil, err
				}
				props[k] = shape
			}
			s["type"], s["properties"] = "object", props
		case []any:
			s["type"] = "array"
			var items map[string]any
			var seen bool
			for _, child := range x {
				if omittedField(child) {
					continue
				}
				shape, err := visit(child, depth+1)
				if err != nil {
					return nil, err
				}
				if !seen {
					items, seen = shape, true
				} else if items != nil && !reflect.DeepEqual(items, shape) {
					items = nil
				}
			}
			if items != nil {
				s["items"] = items
			}
		case json.Number:
			s["type"] = "number"
		case string:
			s["type"] = "string"
		case bool:
			s["type"] = "boolean"
		case nil:
			s["type"] = "null"
		}
		return s, nil
	}
	return visit(doc, 0)
}

// InferSamples merges a bounded set of authorized representations. Properties
// remain optional and fields with incompatible observed types are unrestricted.
func InferSamples(samples [][]byte, omitted string) (map[string]any, error) {
	if len(samples) == 0 || len(samples) > 8 {
		return nil, errors.New("choose between one and eight samples")
	}
	var combined map[string]any
	for _, sample := range samples {
		shape, err := infer(sample, omitted)
		if err != nil {
			return nil, err
		}
		if combined == nil {
			combined = shape
		} else {
			combined = mergeInference(combined, shape)
		}
	}
	raw, err := json.Marshal(combined)
	if err != nil || len(raw) > maxSchemaBytes {
		return nil, errors.New("the inferred schema exceeds the output limit")
	}
	return combined, nil
}

func mergeInference(a, b map[string]any) map[string]any {
	if a["type"] != b["type"] {
		return map[string]any{}
	}
	switch a["type"] {
	case "object":
		left := a["properties"].(map[string]any)
		for name, child := range b["properties"].(map[string]any) {
			if current, ok := left[name]; ok {
				child = mergeInference(current.(map[string]any), child.(map[string]any))
			}
			left[name] = child
		}
	case "array":
		left, hasLeft := a["items"].(map[string]any)
		right, hasRight := b["items"].(map[string]any)
		if hasLeft && hasRight {
			a["items"] = mergeInference(left, right)
		} else {
			delete(a, "items")
		}
	}
	return a
}
