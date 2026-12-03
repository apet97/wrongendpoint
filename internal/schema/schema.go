// Package schema validates JSON documents against JSON Schema (draft 2020-12 by default).
// Schemas are self-contained: references to files or URLs are refused.
package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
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

// Schema is a compiled JSON Schema.
type Schema struct {
	s *jsonschema.Schema
}

const maxSchemaBytes = 256 << 10

// Compile compiles a schema given as decoded JSON (map, bool, ...).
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

// ValidateBytes validates a JSON document. It returns a list of readable violations;
// an empty list means the document is valid.
func (s *Schema) ValidateBytes(data []byte) []string {
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return []string{"the document is not valid JSON"}
	}
	return s.validate(inst)
}

// Validate validates a decoded JSON value.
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

// collect gathers the leaf causes, which carry the specific messages.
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
