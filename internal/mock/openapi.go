package mock

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

// MaxImportedRules bounds the number of rules created by one import.
const MaxImportedRules = 500

// ImportOpenAPI converts an OpenAPI 3.0 or 3.1 document into mock rules: one rule per
// operation, answering with the documented example (or a sample generated from the
// response schema) of its first successful response.
//
// Only local references ("#/components/...") are resolved. External references are never
// fetched; they produce a warning.
func ImportOpenAPI(document string) ([]api.MockRule, []string, error) {
	var doc map[string]any
	trimmed := strings.TrimSpace(document)
	if strings.HasPrefix(trimmed, "{") {
		if err := json.Unmarshal([]byte(trimmed), &doc); err != nil {
			return nil, nil, fmt.Errorf("the document is not valid JSON: %w", err)
		}
	} else {
		var raw any
		if err := yaml.Unmarshal([]byte(trimmed), &raw); err != nil {
			return nil, nil, fmt.Errorf("the document is not valid YAML: %w", err)
		}
		m, ok := normalizeYAML(raw).(map[string]any)
		if !ok {
			return nil, nil, errors.New("the document is not an OpenAPI object")
		}
		doc = m
	}
	version, _ := doc["openapi"].(string)
	if !strings.HasPrefix(version, "3.") {
		if _, swagger := doc["swagger"]; swagger {
			return nil, nil, errors.New("Swagger 2.0 documents are not supported; convert the document to OpenAPI 3")
		}
		return nil, nil, errors.New("the document has no openapi version field (OpenAPI 3.0 and 3.1 are supported)")
	}
	paths, _ := doc["paths"].(map[string]any)
	if len(paths) == 0 {
		return nil, nil, errors.New("the document has no paths")
	}
	imp := &importer{doc: doc}
	var out []api.MockRule
	pathNames := sortedKeys(paths)
	for _, p := range pathNames {
		item, _ := imp.deref(paths[p]).(map[string]any)
		if item == nil {
			continue
		}
		if _, err := ParsePattern(p); err != nil {
			imp.warn("path %s skipped: %v", p, err)
			continue
		}
		for _, method := range []string{"get", "post", "put", "patch", "delete", "head", "options"} {
			op, _ := item[method].(map[string]any)
			if op == nil {
				continue
			}
			if len(out) >= MaxImportedRules {
				imp.warn("the document has more than %d operations; the rest were skipped", MaxImportedRules)
				return out, imp.warnings, nil
			}
			rule := api.MockRule{Enabled: true, Method: strings.ToUpper(method), Path: p, SequenceMode: "cycle"}
			rule.Name, _ = op["operationId"].(string)
			if rule.Name == "" {
				rule.Name, _ = op["summary"].(string)
			}
			if rule.Name == "" {
				rule.Name = strings.ToUpper(method) + " " + p
			}
			if len(rule.Name) > 100 {
				rule.Name = rule.Name[:100]
			}
			rule.Responses = []api.MockResponse{imp.response(op, strings.ToUpper(method)+" "+p)}
			out = append(out, rule)
		}
	}
	if len(out) == 0 {
		return nil, imp.warnings, errors.New("the document defines no operations")
	}
	return out, imp.warnings, nil
}

type importer struct {
	doc      map[string]any
	warnings []string
}

func (i *importer) warn(format string, args ...any) {
	if len(i.warnings) < 50 {
		i.warnings = append(i.warnings, fmt.Sprintf(format, args...))
	}
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// normalizeYAML converts YAML maps with non-string keys (for example status codes) into
// string-keyed maps.
func normalizeYAML(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			t[k] = normalizeYAML(e)
		}
		return t
	case map[any]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[fmt.Sprint(k)] = normalizeYAML(e)
		}
		return out
	case []any:
		for idx, e := range t {
			t[idx] = normalizeYAML(e)
		}
	}
	return v
}

// deref follows local $ref pointers (bounded to avoid cycles).
func (i *importer) deref(v any) any {
	for hops := 0; hops < 20; hops++ {
		m, ok := v.(map[string]any)
		if !ok {
			return v
		}
		ref, ok := m["$ref"].(string)
		if !ok {
			return v
		}
		if !strings.HasPrefix(ref, "#/") {
			i.warn("external reference %s was not resolved", ref)
			return nil
		}
		var cur any = i.doc
		for _, part := range strings.Split(ref[2:], "/") {
			part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
			cm, ok := cur.(map[string]any)
			if !ok {
				cur = nil
				break
			}
			cur = cm[part]
		}
		if cur == nil {
			i.warn("reference %s does not exist", ref)
			return nil
		}
		v = cur
	}
	return nil
}

func (i *importer) response(op map[string]any, label string) api.MockResponse {
	out := api.MockResponse{Status: 200}
	responses, _ := op["responses"].(map[string]any)
	if len(responses) == 0 {
		return out
	}
	// Preference: 200, 201, lowest other 2xx, default, lowest remaining.
	codes := sortedKeys(responses)
	pick := ""
	for _, want := range []string{"200", "201"} {
		if _, ok := responses[want]; ok && pick == "" {
			pick = want
		}
	}
	if pick == "" {
		for _, c := range codes {
			if len(c) == 3 && c[0] == '2' {
				pick = c
				break
			}
		}
	}
	if pick == "" {
		if _, ok := responses["default"]; ok {
			pick = "default"
		} else {
			pick = codes[0]
		}
	}
	var status int
	if _, err := fmt.Sscanf(pick, "%d", &status); err == nil && status >= 100 && status <= 599 {
		out.Status = status
	} else if strings.EqualFold(pick, "2XX") {
		out.Status = 200
	}
	resp, _ := i.deref(responses[pick]).(map[string]any)
	if resp == nil {
		return out
	}
	content, _ := resp["content"].(map[string]any)
	if len(content) == 0 {
		return out
	}
	mediaType := ""
	for _, mt := range sortedKeys(content) {
		if mt == "application/json" || strings.HasSuffix(mt, "+json") {
			mediaType = mt
			break
		}
	}
	if mediaType == "" {
		mediaType = sortedKeys(content)[0]
	}
	media, _ := i.deref(content[mediaType]).(map[string]any)
	out.Headers = map[string]string{"Content-Type": mediaType}
	if media == nil {
		return out
	}
	var example any
	if ex, ok := media["example"]; ok {
		example = ex
	} else if exs, ok := media["examples"].(map[string]any); ok && len(exs) > 0 {
		first, _ := i.deref(exs[sortedKeys(exs)[0]]).(map[string]any)
		if first != nil {
			example = first["value"]
		}
	}
	if example == nil {
		if schema := i.deref(media["schema"]); schema != nil {
			budget := 2000
			example = i.sample(schema, 0, &budget)
		}
	}
	if example == nil {
		return out
	}
	if strings.Contains(mediaType, "json") {
		out.JSON = example
	} else if s, ok := example.(string); ok {
		out.Body = s
	} else {
		b, _ := json.Marshal(example)
		out.Body = string(b)
	}
	if b, _ := json.Marshal(example); len(b) > 200_000 {
		i.warn("%s: the example response is too large and was dropped", label)
		out.JSON, out.Body = nil, ""
	}
	return out
}

// sample generates a representative value for a schema.
func (i *importer) sample(schema any, depth int, budget *int) any {
	*budget--
	s, _ := i.deref(schema).(map[string]any)
	if s == nil || depth > 8 || *budget < 0 {
		return nil
	}
	for _, key := range []string{"example", "default", "const"} {
		if v, ok := s[key]; ok {
			return v
		}
	}
	if exs, ok := s["examples"].([]any); ok && len(exs) > 0 {
		return exs[0]
	}
	if enum, ok := s["enum"].([]any); ok && len(enum) > 0 {
		return enum[0]
	}
	if all, ok := s["allOf"].([]any); ok && len(all) > 0 {
		merged := map[string]any{}
		for _, part := range all {
			if m, ok := i.sample(part, depth+1, budget).(map[string]any); ok {
				for k, v := range m {
					merged[k] = v
				}
			}
		}
		if props, ok := s["properties"].(map[string]any); ok {
			for _, name := range sortedKeys(props) {
				merged[name] = i.sample(props[name], depth+1, budget)
			}
		}
		return merged
	}
	for _, key := range []string{"oneOf", "anyOf"} {
		if alts, ok := s[key].([]any); ok && len(alts) > 0 {
			return i.sample(alts[0], depth+1, budget)
		}
	}
	typ, _ := s["type"].(string)
	if list, ok := s["type"].([]any); ok { // OpenAPI 3.1: type may be an array
		for _, t := range list {
			if ts, _ := t.(string); ts != "" && ts != "null" {
				typ = ts
				break
			}
		}
	}
	if typ == "" {
		if _, ok := s["properties"]; ok {
			typ = "object"
		} else if _, ok := s["items"]; ok {
			typ = "array"
		}
	}
	switch typ {
	case "object":
		out := map[string]any{}
		props, _ := s["properties"].(map[string]any)
		for _, name := range sortedKeys(props) {
			out[name] = i.sample(props[name], depth+1, budget)
		}
		return out
	case "array":
		if items, ok := s["items"]; ok {
			return []any{i.sample(items, depth+1, budget)}
		}
		return []any{}
	case "string":
		switch format, _ := s["format"].(string); format {
		case "date-time":
			return "2025-01-01T00:00:00Z"
		case "date":
			return "2025-01-01"
		case "uuid":
			return "3fa85f64-5717-4562-b3fc-2c963f66afa6"
		case "email":
			return "user@example.com"
		case "uri", "url":
			return "https://example.com"
		case "byte":
			return "c2FtcGxl"
		}
		return "string"
	case "integer":
		return 0
	case "number":
		return 0.0
	case "boolean":
		return true
	case "null":
		return nil
	}
	return nil
}
