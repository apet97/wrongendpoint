package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"go.yaml.in/yaml/v3"
)

type object = map[string]any

type CustomerContract struct {
	root       object
	version    string
	operations []contractOperation
	unresolved bool
}

type contractOperation struct {
	method, path      string
	segments          []string
	fields, inherited object
}

type ContractExchange struct {
	Method, Path, Query                         string
	RequestHeaders, ResponseHeaders             http.Header
	RequestBody, ResponseBody                   []byte
	Status                                      int
	RequestUnknown, ResponseUnknown             bool
	ProtectedRequestBody, ProtectedResponseBody bool
	ResponseFieldsOmitted                       bool
	ProtectedRequestParameter                   func(location, name string) bool
	ProtectedResponseHeader                     func(name string) bool
}

func ParseCustomerContract(raw []byte) (*CustomerContract, error) {
	doc, err := decodeContract(raw)
	if err != nil {
		return nil, err
	}
	root, _ := doc.(object)
	version, _ := root["openapi"].(string)
	paths, _ := root["paths"].(object)
	if !(strings.HasPrefix(version, "3.0.") || strings.HasPrefix(version, "3.1.")) || len(paths) == 0 {
		return nil, errors.New("provide an OpenAPI 3.0 or 3.1 document with paths")
	}
	c := &CustomerContract{root: root, version: version}
	for path, value := range paths {
		if strings.HasPrefix(path, "x-") {
			continue
		}
		segments := splitContractPath(path)
		if !strings.HasPrefix(path, "/") || len(path) > 512 || !validContractSegments(segments) {
			return nil, errors.New("unsupported OpenAPI path template")
		}
		item, ok := c.resolve(value)
		if !ok {
			c.unresolved = true
			continue
		}
		for _, method := range []string{"get", "put", "post", "delete", "options", "head", "patch", "trace"} {
			if definition, found := item[method]; found {
				fields, _ := definition.(object)
				c.operations = append(c.operations, contractOperation{strings.ToUpper(method), path, segments, fields, item})
			}
		}
	}
	if len(c.operations) > 500 || (len(c.operations) == 0 && !c.unresolved) {
		return nil, errors.New("a contract must contain between 1 and 500 supported operations")
	}
	return c, nil
}

// Export only validation inputs. Descriptions, examples, defaults, server URLs
// and security flows are unnecessary for matching and can contain secrets.
func (c *CustomerContract) Document() ([]byte, error) {
	return json.Marshal(c.root)
}

func decodeContract(raw []byte) (any, error) {
	bad := errors.New("invalid or oversized OpenAPI document")
	if len(raw) > maxSchemaBytes {
		return nil, bad
	}
	if json.Valid(raw) {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		budget := 16000
		value, ok := readContractJSON(d, 0, &budget)
		if !ok {
			return nil, bad
		}
		return sanitizeContract(value, false), nil
	}
	d := yaml.NewDecoder(bytes.NewReader(raw))
	var root, more yaml.Node
	if d.Decode(&root) != nil || d.Decode(&more) != io.EOF || len(root.Content) != 1 {
		return nil, bad
	}
	nodes := 16000
	var read func(*yaml.Node, int) (any, bool)
	read = func(n *yaml.Node, depth int) (any, bool) {
		nodes--
		if nodes < 0 || depth > 40 || n.Anchor != "" {
			return nil, false
		}
		switch n.Kind {
		case yaml.MappingNode:
			result := object{}
			for i := 0; i < len(n.Content); i += 2 {
				k := n.Content[i]
				if k.Kind != yaml.ScalarNode || k.Tag == "!!merge" || k.Anchor != "" {
					return nil, false
				}
				if _, duplicate := result[k.Value]; duplicate {
					return nil, false
				}
				v, ok := read(n.Content[i+1], depth+1)
				if !ok {
					return nil, false
				}
				result[k.Value] = v
			}
			return result, true
		case yaml.SequenceNode:
			result := make([]any, 0, len(n.Content))
			for _, child := range n.Content {
				v, ok := read(child, depth+1)
				if !ok {
					return nil, false
				}
				result = append(result, v)
			}
			return result, true
		case yaml.ScalarNode:
			if (n.Tag == "!!int" || n.Tag == "!!float") && json.Valid([]byte(n.Value)) {
				return json.Number(n.Value), boundedContractNumber(n.Value)
			}
			if n.Tag == "!!timestamp" {
				return n.Value, true
			}
			var v any
			if n.Decode(&v) != nil {
				return nil, false
			}
			return v, true
		}
		return nil, false
	}
	parsed, ok := read(root.Content[0], 0)
	if !ok {
		return nil, bad
	}
	// Strip annotations contextually so a property or component named
	// "example" is still a real contract field.
	return sanitizeContract(parsed, false), nil
}

func sanitizeContract(v any, names bool) any {
	switch x := v.(type) {
	case object:
		out := object{}
		for k, child := range x {
			if !names && (slices.Contains([]string{"example", "examples", "default", "description", "summary", "externalDocs", "servers", "security", "securitySchemes", "info", "tags"}, k) || strings.HasPrefix(k, "x-")) {
				continue
			}
			// Literal JSON values in validation keywords must retain their keys.
			if !names && (k == "const" || k == "enum") {
				out[k] = child
			} else {
				dictionary := !names && slices.Contains([]string{"paths", "properties", "patternProperties", "$defs", "definitions", "schemas", "parameters", "headers", "responses", "requestBodies", "content", "dependentSchemas"}, k)
				out[k] = sanitizeContract(child, dictionary)
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, child := range x {
			out[i] = sanitizeContract(child, false)
		}
		return out
	default:
		return v
	}
}

func (c *CustomerContract) resolve(value any) (object, bool) {
	for range 12 {
		o, ok := value.(object)
		if !ok {
			return nil, false
		}
		raw, ref := o["$ref"]
		if !ref {
			return o, true
		}
		r, _ := raw.(string)
		if !strings.HasPrefix(r, "#/") || len(o) != 1 {
			return nil, false
		}
		value = c.root
		for _, key := range strings.Split(r[2:], "/") {
			m, ok := value.(object)
			if !ok {
				return nil, false
			}
			value = m[strings.ReplaceAll(strings.ReplaceAll(key, "~1", "/"), "~0", "~")]
		}
	}
	return nil, false
}

func splitContractPath(path string) []string {
	if path == "/" || path == "" {
		return nil
	}
	return strings.Split(strings.TrimPrefix(path, "/"), "/")
}

func isContractParameter(s string) bool {
	return strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") && len(s) > 2 && !strings.ContainsAny(s[1:len(s)-1], "{}")
}

func validContractSegments(segments []string) bool {
	seen := map[string]bool{}
	for _, segment := range segments {
		if isContractParameter(segment) {
			if seen[segment] {
				return false
			}
			seen[segment] = true
		} else if strings.ContainsAny(segment, "{}?#") {
			return false
		}
	}
	return true
}

func (c *CustomerContract) match(method, path string) (*contractOperation, map[string]string) {
	segments := splitContractPath(path)
	best := -1
	var matched *contractOperation
	var values map[string]string
	for i := range c.operations {
		op := &c.operations[i]
		if op.method != method || len(op.segments) != len(segments) {
			continue
		}
		params := map[string]string{}
		score := 0
		ok := true
		for j, part := range op.segments {
			value, err := url.PathUnescape(segments[j])
			if err != nil {
				ok = false
				break
			}
			if isContractParameter(part) && value != "" {
				params[part[1:len(part)-1]] = value
			} else {
				literal, err := url.PathUnescape(part)
				if err != nil || literal != value {
					ok = false
					break
				}
				score++
			}
		}
		if !ok {
			continue
		}
		if score == best {
			matched = nil
		} else if score > best {
			best, matched, values = score, op, params
		}
	}
	// A completely literal path cannot be superseded by an unresolved template.
	if c.unresolved && best != len(segments) {
		return nil, nil
	}
	return matched, values
}

type contractCheck struct {
	api.ContractFinding
	unknown  bool
	violated bool
}

func (f *contractCheck) issue(location, code string) {
	f.violated = true
	if len(location) > 768 {
		location = "schema"
	}
	if len(f.Issues) < 25 {
		f.Issues = append(f.Issues, api.ContractIssue{Location: location, Code: code})
	}
}

func (c *CustomerContract) Validate(e ContractExchange, direction string) api.ContractFinding {
	f := contractCheck{ContractFinding: api.ContractFinding{Outcome: "indeterminate", Issues: []api.ContractIssue{}}}
	op, path := c.match(e.Method, e.Path)
	if op == nil || op.fields == nil {
		f.issue("operation", "unmatched_or_ambiguous")
		return f.ContractFinding
	}
	f.Operation = op.method + " " + op.path
	switch direction {
	case "request":
		if e.RequestUnknown {
			f.issue("request", "incomplete")
			return f.ContractFinding
		}
		c.checkRequest(&f, op, path, e)
	case "response":
		if e.ResponseUnknown || e.Status == 0 {
			f.issue("response", "incomplete")
			return f.ContractFinding
		}
		c.checkResponse(&f, op, e)
	default:
		return f.ContractFinding
	}
	switch {
	case f.unknown:
		f.Outcome = "indeterminate"
	case f.violated:
		f.Outcome = "violation"
	default:
		f.Outcome = "compatible"
	}
	return f.ContractFinding
}

func (f *contractCheck) unsupported(location string) {
	f.unknown = true
	f.issue(location, "unsupported")
}

func keys(o object) []string {
	result := make([]string, 0, len(o))
	for k := range o {
		result = append(result, k)
	}
	sort.Strings(result)
	return result
}

func (c *CustomerContract) parameters(op *contractOperation) (object, bool) {
	result := object{}
	for _, scope := range []object{op.inherited, op.fields} {
		raw, exists := scope["parameters"]
		if !exists {
			continue
		}
		params, ok := raw.([]any)
		if !ok || len(params) > 100 {
			return nil, false
		}
		seen := map[string]bool{}
		for _, p := range params {
			def, ok := c.resolve(p)
			name, _ := def["name"].(string)
			loc, _ := def["in"].(string)
			if loc == "header" {
				name = strings.ToLower(name)
			}
			key := loc + "/" + name
			if !ok || name == "" || len(key) > 512 || seen[key] {
				return nil, false
			}
			result[key] = def
			seen[key] = true
		}
	}
	return result, true
}

func (c *CustomerContract) checkRequest(f *contractCheck, op *contractOperation, path map[string]string, e ContractExchange) {
	params, ok := c.parameters(op)
	if !ok {
		f.unsupported("parameters")
		return
	}
	query, err := url.ParseQuery(e.Query)
	if err != nil {
		f.unsupported("query")
		return
	}
	cookies := (&http.Request{Header: e.RequestHeaders}).Cookies()
	for _, key := range keys(params) {
		loc, name, _ := strings.Cut(key, "/")
		if e.ProtectedRequestParameter != nil && e.ProtectedRequestParameter(loc, name) {
			f.unsupported(key)
			continue
		}
		var values []string
		switch loc {
		case "path":
			if value, found := path[name]; found {
				values = []string{value}
			}
		case "query":
			values = query[name]
		case "header":
			values = e.RequestHeaders.Values(name)
		case "cookie":
			if slices.Contains(e.RequestHeaders.Values("Cookie"), "[REDACTED]") {
				f.unsupported(key)
				continue
			}
			for _, cookie := range cookies {
				if cookie.Name == name {
					values = append(values, cookie.Value)
				}
			}
		default:
			f.unsupported(key)
			continue
		}
		c.checkParameter(f, key, loc, params[key].(object), values)
	}
	if e.ProtectedRequestBody {
		f.unsupported("body")
		return
	}
	if raw, present := op.fields["requestBody"]; present {
		body, ok := c.resolve(raw)
		if !ok {
			f.unsupported("body")
			return
		}
		if len(e.RequestBody) == 0 {
			if body["required"] == true {
				f.issue("body", "required")
			}
			return
		}
		c.checkContent(f, body["content"], e.RequestHeaders, e.RequestBody, false)
	} else if len(e.RequestBody) > 0 {
		f.issue("body", "undeclared_body")
	}
}

func (c *CustomerContract) checkResponse(f *contractCheck, op *contractOperation, e ContractExchange) {
	responses, ok := op.fields["responses"].(object)
	if !ok {
		f.unsupported("status")
		return
	}
	match, found := responses[strconv.Itoa(e.Status)]
	if !found {
		match, found = responses[strconv.Itoa(e.Status/100)+"XX"]
	}
	if !found {
		match, found = responses["default"]
	}
	if !found {
		f.issue("status", "undeclared_status")
		return
	}
	response, ok := c.resolve(match)
	if !ok {
		f.unsupported("response")
		return
	}
	headers, _ := response["headers"].(object)
	for _, name := range keys(headers) {
		if strings.EqualFold(name, "content-type") {
			continue
		}
		location := "header/" + strings.ToLower(name)
		if e.ProtectedResponseHeader != nil && e.ProtectedResponseHeader(name) {
			f.unsupported(location)
			continue
		}
		def, ok := c.resolve(headers[name])
		if !ok {
			f.unsupported(location)
			continue
		}
		values := e.ResponseHeaders.Values(name)
		if len(values) == 0 && e.ResponseFieldsOmitted {
			f.unsupported(location)
			continue
		}
		c.checkParameter(f, location, "header", def, values)
	}
	if op.method == "HEAD" || e.Status == 204 || e.Status == 304 {
		if len(e.ResponseBody) > 0 {
			f.issue("body", "unexpected_body")
		}
		return
	}
	if response["content"] != nil {
		if (e.ResponseFieldsOmitted && len(e.ResponseHeaders.Values("Content-Type")) == 0) ||
			(e.ProtectedResponseHeader != nil && e.ProtectedResponseHeader("Content-Type")) {
			f.unsupported("media_type")
			return
		}
		c.checkContent(f, response["content"], e.ResponseHeaders, e.ResponseBody, e.ProtectedResponseBody)
	} else if len(e.ResponseBody) > 0 {
		f.issue("body", "undeclared_body")
	}
}

func supportedParameterStyle(loc string, p object) bool {
	defaultStyle := "simple"
	if loc == "query" || loc == "cookie" {
		defaultStyle = "form"
	}
	return p["content"] == nil && (p["style"] == nil || p["style"] == defaultStyle) && p["allowReserved"] != true
}

type parameterEncoding uint8

const (
	parameterUnsupported parameterEncoding = iota
	parameterScalar
	parameterRepeated
	parameterCommaSeparated
)

func (c *CustomerContract) parameterSerialization(loc string, p object) (parameterEncoding, object, any) {
	if !supportedParameterStyle(loc, p) {
		return parameterUnsupported, nil, nil
	}
	sc, ok := c.resolve(p["schema"])
	if !ok {
		return parameterUnsupported, nil, nil
	}
	t := sc["type"]
	if t == nil || scalarType(t) {
		return parameterScalar, sc, t
	}
	if t == "array" {
		item, ok := c.resolve(sc["items"])
		if ok && scalarType(item["type"]) {
			switch loc {
			case "header":
				return parameterCommaSeparated, sc, item["type"]
			case "query":
				if p["explode"] == nil || p["explode"] == true {
					return parameterRepeated, sc, item["type"]
				}
			}
		}
	}
	return parameterUnsupported, nil, nil
}

func (c *CustomerContract) checkParameter(f *contractCheck, key, loc string, p object, values []string) {
	if !supportedParameterStyle(loc, p) {
		f.unsupported(key)
		return
	}
	if len(values) == 0 {
		if p["required"] == true || loc == "path" {
			f.issue(key, "required")
		}
		return
	}
	if slices.Contains(values, "[REDACTED]") {
		f.unsupported(key)
		return
	}
	encoding, sc, t := c.parameterSerialization(loc, p)
	if encoding == parameterUnsupported {
		f.unsupported(key)
		return
	}
	var value any
	var valid bool
	if encoding != parameterScalar {
		if encoding == parameterCommaSeparated {
			values = strings.Split(strings.Join(values, ","), ",")
		}
		array := make([]any, len(values))
		for i, raw := range values {
			array[i], valid = scalarParameter(raw, t)
			if !valid {
				f.issue(key, "invalid_serialization")
				return
			}
		}
		value = array
	} else {
		if len(values) != 1 {
			f.unsupported(key)
			return
		}
		value, valid = scalarParameter(values[0], t)
		if !valid {
			f.issue(key, "invalid_serialization")
			return
		}
	}
	c.checkSchema(f, key, sc, value)
}

func scalarType(t any) bool {
	switch t {
	case "integer", "number", "boolean", "string":
		return true
	default:
		return false
	}
}

// Bound exact-rational work in the JSON Schema evaluator, including for
// exponent forms whose on-wire length understates their expanded size.
func boundedContractNumber(raw string) bool {
	if len(raw) > 1024 {
		return false
	}
	i := strings.IndexAny(raw, "eE")
	if i < 0 {
		return true
	}
	exponent, err := strconv.Atoi(raw[i+1:])
	return err == nil && exponent >= -512 && exponent <= 512
}

func scalarParameter(raw string, t any) (any, bool) {
	switch t {
	case "integer", "number":
		if len(raw) > 100 || !boundedContractNumber(raw) || !json.Valid([]byte(raw)) || strings.TrimSpace(raw) != raw {
			return nil, false
		}
		n := json.Number(raw)
		_, err := n.Float64()
		return n, err == nil
	case "boolean":
		return raw == "true", raw == "true" || raw == "false"
	case nil, "string":
		return raw, true
	default:
		return nil, false
	}
}

func normalizeContractContent(raw any) (object, bool) {
	if raw == nil {
		return nil, true
	}
	content, ok := raw.(object)
	if !ok || len(content) == 0 {
		return nil, false
	}
	canonical := make(object, len(content))
	for name, v := range content {
		key, params, err := mime.ParseMediaType(name)
		if _, duplicate := canonical[key]; duplicate || err != nil || len(params) > 0 {
			return nil, false
		}
		canonical[key] = v
	}
	return canonical, true
}

func contractJSONMedia(media string) bool {
	return media == "application/json" || strings.HasSuffix(media, "+json")
}

func (c *CustomerContract) checkContent(f *contractCheck, raw any, h http.Header, body []byte, protected bool) {
	canonical, ok := normalizeContractContent(raw)
	if !ok || len(canonical) == 0 {
		f.unsupported("media_type")
		return
	}
	types := h.Values("Content-Type")
	if len(types) != 1 {
		if len(types) == 0 {
			f.issue("media_type", "required")
		} else {
			f.unsupported("media_type")
		}
		return
	}
	media, _, err := mime.ParseMediaType(types[0])
	if err != nil {
		f.issue("media_type", "invalid_media_type")
		return
	}
	major, _, _ := strings.Cut(media, "/")
	var selected any
	for _, candidate := range []string{media, major + "/*", "*/*"} {
		if v, present := canonical[candidate]; present {
			selected = v
			break
		}
	}
	if selected == nil {
		f.issue("media_type", "undeclared_media_type")
		return
	}
	spec, ok := selected.(object)
	if !ok {
		f.unsupported("body")
		return
	}
	if spec["schema"] == nil {
		return
	}
	if protected || len(body) > maxSchemaBytes {
		f.unsupported("body")
		return
	}
	if encoding := h.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(encoding, "identity") {
		f.unsupported("body")
		return
	}
	var value any
	switch {
	case contractJSONMedia(media):
		if !json.Valid(body) {
			f.issue("body", "invalid_json")
			return
		}
		d := json.NewDecoder(bytes.NewReader(body))
		d.UseNumber()
		budget := 4096
		var ok bool
		value, ok = readContractJSON(d, 0, &budget)
		if !ok {
			f.unsupported("body")
			return
		}
	case media == "text/plain":
		value = string(body)
	default:
		f.unsupported("body")
		return
	}
	c.checkSchema(f, "body", spec["schema"], value)
}

func (c *CustomerContract) checkSchema(f *contractCheck, location string, raw, value any) {
	budget := 1024
	normalized, ok := c.normalizeSchema(raw, 0, &budget)
	if !ok {
		f.unsupported(location)
		return
	}
	compiled, err := Compile(normalized)
	if err != nil {
		f.unsupported(location)
		return
	}
	// Diagnostics contain contract-controlled locations and stable codes only.
	// Instance property names and values never enter retained observations.
	err = compiled.s.Validate(value)
	if err == nil {
		return
	}
	var validation *jsonschema.ValidationError
	if !errors.As(err, &validation) {
		f.unsupported(location)
		return
	}
	f.schemaIssues(location, validation)
}

func (f *contractCheck) schemaIssues(location string, v *jsonschema.ValidationError) {
	if len(f.Issues) >= 25 {
		return
	}
	if len(v.Causes) > 0 {
		for _, child := range v.Causes {
			f.schemaIssues(location, child)
		}
		return
	}
	pointer := schemaFindingPointer(v.SchemaURL)
	if required, ok := v.ErrorKind.(*kind.Required); ok {
		for _, name := range required.Missing {
			f.issue(location+pointer+"/"+escapePointer(name), "required")
		}
		return
	}
	code := "schema_mismatch"
	if parts := v.ErrorKind.KeywordPath(); len(parts) > 0 && len(parts[0]) <= 32 {
		code = "schema_" + parts[0]
	}
	f.issue(location+pointer, code)
}

// SchemaURL is an address in the normalized contract. InstanceLocation can
// contain private, receiver-controlled property names and is never retained.
func schemaFindingPointer(raw string) string {
	_, fragment, ok := strings.Cut(raw, "#")
	if !ok {
		return ""
	}
	path := strings.Split(strings.TrimPrefix(fragment, "/"), "/")
	var out strings.Builder
	for i := 0; i < len(path); i++ {
		switch path[i] {
		case "properties":
			if i+1 < len(path) {
				i++
				out.WriteByte('/')
				out.WriteString(path[i])
			}
		case "items", "additionalProperties":
			out.WriteString("/*")
		}
	}
	return out.String()
}

func escapePointer(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

// Reject duplicate keys and bound the instance tree before validating it.
func readContractJSON(d *json.Decoder, depth int, budget *int) (any, bool) {
	*budget--
	if *budget < 0 || depth > 40 {
		return nil, false
	}
	token, err := d.Token()
	if err != nil {
		return nil, false
	}
	switch token {
	case json.Delim('{'):
		m := object{}
		for d.More() {
			key, err := d.Token()
			name, ok := key.(string)
			if err != nil || !ok {
				return nil, false
			}
			if _, duplicate := m[name]; duplicate {
				return nil, false
			}
			value, ok := readContractJSON(d, depth+1, budget)
			if !ok {
				return nil, false
			}
			m[name] = value
		}
		_, err = d.Token()
		return m, err == nil
	case json.Delim('['):
		x := []any{}
		for d.More() {
			value, ok := readContractJSON(d, depth+1, budget)
			if !ok {
				return nil, false
			}
			x = append(x, value)
		}
		_, err = d.Token()
		return x, err == nil
	default:
		if n, ok := token.(json.Number); ok {
			return n, boundedContractNumber(string(n))
		}
		return token, true
	}
}

func (c *CustomerContract) normalizeSchema(raw any, depth int, budget *int) (any, bool) {
	*budget--
	if depth > 20 || *budget < 0 {
		return nil, false
	}
	if b, ok := raw.(bool); ok {
		return b, strings.HasPrefix(c.version, "3.1.")
	}
	s, ok := c.resolve(raw)
	if !ok {
		return nil, false
	}
	o := object{}
	for k, v := range s {
		switch k {
		case "type", "required", "enum", "const", "minimum", "maximum", "minLength", "maxLength", "minItems", "maxItems", "uniqueItems", "minProperties", "maxProperties", "multipleOf", "pattern":
			o[k] = v
		case "title", "deprecated":
		case "nullable":
			if !strings.HasPrefix(c.version, "3.0.") || (v == true && s["type"] == nil) {
				return nil, false
			}
		case "exclusiveMinimum", "exclusiveMaximum":
			if b, boolean := v.(bool); boolean {
				bound := strings.ToLower(k[len("exclusive"):])
				if !strings.HasPrefix(c.version, "3.0.") {
					return nil, false
				}
				if b {
					if s[bound] == nil {
						return nil, false
					}
					o[k] = s[bound]
				}
			} else {
				o[k] = v
			}
		case "properties":
			m, ok := v.(object)
			if !ok {
				return nil, false
			}
			props := object{}
			for name, child := range m {
				n, ok := c.normalizeSchema(child, depth+1, budget)
				if !ok {
					return nil, false
				}
				props[name] = n
			}
			o[k] = props
		case "items", "additionalProperties", "not":
			if b, ok := v.(bool); ok && k == "additionalProperties" {
				o[k] = b
				continue
			}
			n, ok := c.normalizeSchema(v, depth+1, budget)
			if !ok {
				return nil, false
			}
			o[k] = n
		case "allOf", "anyOf", "oneOf":
			items, ok := v.([]any)
			if !ok || len(items) > 8 {
				return nil, false
			}
			list := make([]any, len(items))
			for i, child := range items {
				n, ok := c.normalizeSchema(child, depth+1, budget)
				if !ok {
					return nil, false
				}
				list[i] = n
			}
			o[k] = list
		default:
			return nil, false
		}
	}
	if s["nullable"] == true {
		o["type"] = []any{s["type"], "null"}
	}
	return o, true
}
