package mock

import (
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/apet97/wrongendpoint/pkg/api"
)

// ExportOpenAPI describes literal and parameterized operations and their
// response alternatives. It omits bearer URLs and executable templates.
func ExportOpenAPI(name string, rows []api.MockRule) api.MockOpenAPI {
	paths := map[string]any{}
	warnings := []string{}
	warn := func(value string) {
		if len(warnings) < 50 {
			warnings = append(warnings, value)
		}
	}
	methods := []string{"get", "post", "put", "patch", "delete", "head", "options"}
	type canonicalPath struct {
		template   string
		parameters []any
	}
	shapes := map[string]canonicalPath{}
	for _, row := range Ordered(rows) {
		if !row.Enabled {
			continue
		}
		pattern, err := ParsePattern(row.Path)
		if err != nil || pattern.wildcard {
			warn("Skipped unsupported path " + row.Path)
			continue
		}
		params := []any{}
		var shape strings.Builder
		for _, seg := range pattern.segs {
			shape.WriteByte('/')
			if seg.param == "" {
				shape.WriteString(seg.literal)
				continue
			}
			shape.WriteString("{}")
			params = append(params, map[string]any{"name": seg.param, "in": "path", "required": true, "schema": map[string]any{"type": "string"}})
		}
		canonical, exists := shapes[shape.String()]
		if !exists {
			canonical = canonicalPath{template: row.Path, parameters: params}
			shapes[shape.String()] = canonical
		}
		item, ok := paths[canonical.template].(map[string]any)
		if !ok {
			item = map[string]any{}
			paths[canonical.template] = item
		}
		for _, method := range methods {
			if row.Method != "*" && !strings.EqualFold(row.Method, method) {
				continue
			}
			op, exists := item[method].(map[string]any)
			if !exists {
				op = map[string]any{"responses": map[string]any{}}
				if len(canonical.parameters) > 0 {
					op["parameters"] = canonical.parameters
				}
				if row.Name != "" {
					op["summary"] = row.Name
				}
				item[method] = op
			}
			responses := op["responses"].(map[string]any)
			for _, res := range row.Responses {
				if res.Status < 200 {
					continue
				}
				code := strconv.Itoa(res.Status)
				if res.Fault != "" && res.Fault != "none" {
					warn("Transport fault omitted for " + row.Method + " " + row.Path)
					continue
				}
				if _, exists := responses[code]; exists {
					continue
				}
				description := http.StatusText(res.Status)
				if description == "" {
					description = "Mock response"
				}
				documented := map[string]any{"description": description}
				responses[code] = documented
				if res.Template || (res.Body == "" && res.JSON == nil) {
					continue
				}
				contentType, _ := lookupHeader(canonicalResponseHeaders(res.Headers), "Content-Type")
				mediaType, _, err := mime.ParseMediaType(contentType)
				if err != nil {
					mediaType = "text/plain"
					if res.JSON != nil {
						mediaType = "application/json"
					}
				}
				var example any = res.Body
				if res.JSON != nil {
					example = res.JSON
				}
				documented["content"] = map[string]any{mediaType: map[string]any{"example": example}}
			}
		}
	}
	for _, raw := range paths {
		for _, op := range raw.(map[string]any) {
			responses := op.(map[string]any)["responses"].(map[string]any)
			if len(responses) == 0 {
				responses["default"] = map[string]any{"description": "No HTTP response is configured for this operation."}
			}
		}
	}
	return api.MockOpenAPI{Document: map[string]any{
		"openapi": "3.1.0", "info": map[string]string{"title": name, "version": "1.0.0"}, "paths": paths,
	}, Warnings: warnings}
}
