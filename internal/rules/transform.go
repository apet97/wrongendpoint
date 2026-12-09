package rules

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
)

type PinnedInputs struct {
	Clock *time.Time `json:"clock,omitempty"`
	ID    string     `json:"id,omitempty" maxLength:"100"`
	Draw  *int64     `json:"draw,omitempty"`
}

type MappingReference struct {
	ID       string        `json:"id" format:"uuid"`
	Revision int64         `json:"revision" minimum:"1"`
	Pinned   *PinnedInputs `json:"pinned,omitempty" doc:"Explicit clock, ID and draw for reproducible execution. Omitted pins use the consumer's default."`
}

type Transform struct {
	Mapping        *MappingReference `json:"mapping,omitempty" doc:"Pinned mapping profile revision for the outgoing body."`
	Method         string            `json:"method,omitempty" enum:"GET,POST,PUT,PATCH,DELETE" doc:"Override the HTTP method."`
	Path           string            `json:"path,omitempty" maxLength:"1024" doc:"Text appended to the destination URL path. Supports {{ expression }} placeholders."`
	ForwardPath    bool              `json:"forward_path,omitempty" doc:"Append the path the event was received on (below the endpoint URL)."`
	ForwardQuery   bool              `json:"forward_query,omitempty" doc:"Append the query string of the event."`
	SetHeaders     map[string]string `json:"set_headers,omitempty" doc:"Headers to add or replace. Values support {{ expression }} placeholders."`
	RemoveHeaders  []string          `json:"remove_headers,omitempty" maxItems:"50" doc:"Headers to drop from the forwarded request."`
	BodyExpression string            `json:"body_expression,omitempty" maxLength:"4096" doc:"CEL expression whose result becomes the JSON body. Mutually exclusive with body_template."`
	BodyTemplate   any               `json:"body_template,omitempty" doc:"JSON document whose string values may contain {{ expression }} placeholders. Mutually exclusive with body_expression."`
}

func (t Transform) IsZero() bool {
	return t.Method == "" && t.Path == "" && !t.ForwardPath && !t.ForwardQuery && len(t.SetHeaders) == 0 &&
		len(t.RemoveHeaders) == 0 && t.BodyExpression == "" && t.BodyTemplate == nil && t.Mapping == nil
}

type OutRequest struct {
	Method       string
	URL          string
	Headers      [][2]string
	Body         []byte
	BodyModified bool
	Protected    bool
}

var droppedForwardHeaders = map[string]bool{
	"Forwarded": true, "X-Forwarded-For": true, "X-Forwarded-Host": true, "X-Forwarded-Proto": true,
	"X-Forwarded-Port": true, "X-Real-Ip": true, "Via": true, "Accept-Encoding": true,
}

var forbiddenSetHeaders = map[string]bool{
	"Host": true, "Content-Length": true, "Transfer-Encoding": true, "Connection": true, "Upgrade": true,
	"Te": true, "Trailer": true, "Expect": true, "Proxy-Authorization": true, "Keep-Alive": true,
}

type compiledHeader struct {
	name string
	tpl  *Template
}

type CompiledTransform struct {
	spec     Transform
	path     *Template
	headers  []compiledHeader
	remove   map[string]bool
	bodyExpr *Expression
	bodyTpl  *JSONTemplate
}

func ValidHeaderName(name string) bool {
	if name == "" || len(name) > 256 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0) {
			return false
		}
	}
	return true
}

func ValidHeaderValue(v string) bool {
	if len(v) > 8192 {
		return false
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; c == '\r' || c == '\n' || c == 0 {
			return false
		}
	}
	return true
}

func CompileTransform(t Transform) (*CompiledTransform, error) {
	return CompileTransformProfile(t, StrictCEL)
}

func CompileTransformProfile(t Transform, profile CELProfile) (*CompiledTransform, error) {
	if t.Mapping != nil {
		if !ids.Valid(t.Mapping.ID) || t.Mapping.Revision < 1 {
			return nil, errors.New("mapping requires a valid profile ID and pinned revision")
		}
		if t.BodyExpression != "" || t.BodyTemplate != nil {
			return nil, errors.New("mapping, body_expression and body_template are mutually exclusive")
		}
	}
	c := &CompiledTransform{spec: t, remove: map[string]bool{}}
	switch t.Method {
	case "", "GET", "POST", "PUT", "PATCH", "DELETE":
	default:
		return nil, fmt.Errorf("method %q is not supported", t.Method)
	}
	if t.Path != "" {
		tpl, err := CompileTemplateProfile(t.Path, profile)
		if err != nil {
			return nil, fmt.Errorf("path: %w", err)
		}
		c.path = tpl
	}
	if len(t.SetHeaders) > 50 {
		return nil, errors.New("set_headers has more than 50 entries")
	}
	for name, value := range t.SetHeaders {
		if !ValidHeaderName(name) {
			return nil, fmt.Errorf("set_headers: %q is not a valid header name", name)
		}
		if forbiddenSetHeaders[http.CanonicalHeaderKey(name)] {
			return nil, fmt.Errorf("set_headers: %s is managed by the delivery engine and cannot be set", name)
		}
		tpl, err := CompileTemplateProfile(value, profile)
		if err != nil {
			return nil, fmt.Errorf("set_headers %s: %w", name, err)
		}
		c.headers = append(c.headers, compiledHeader{name: name, tpl: tpl})
	}
	sort.Slice(c.headers, func(i, j int) bool { return c.headers[i].name < c.headers[j].name })
	for _, name := range t.RemoveHeaders {
		if !ValidHeaderName(name) {
			return nil, fmt.Errorf("remove_headers: %q is not a valid header name", name)
		}
		c.remove[http.CanonicalHeaderKey(name)] = true
	}
	if t.BodyExpression != "" && t.BodyTemplate != nil {
		return nil, errors.New("body_expression and body_template are mutually exclusive")
	}
	if t.BodyExpression != "" {
		e, err := CompileExpressionProfile(t.BodyExpression, false, profile)
		if err != nil {
			return nil, fmt.Errorf("body_expression: %w", err)
		}
		c.bodyExpr = e
	}
	if t.BodyTemplate != nil {
		tpl, err := CompileJSONTemplateProfile(t.BodyTemplate, profile)
		if err != nil {
			return nil, fmt.Errorf("body_template: %w", err)
		}
		c.bodyTpl = tpl
	}
	return c, nil
}

const MaxTransformedBody = 8 << 20

func (c *CompiledTransform) Apply(ctx context.Context, in *Input, destURL string) (*OutRequest, error) {
	out := &OutRequest{Method: in.Method, Body: in.Body}
	if c.spec.Method != "" {
		out.Method = c.spec.Method
	}
	var vars map[string]any
	lazyVars := func() map[string]any {
		if vars == nil {
			vars = in.Vars()
		}
		return vars
	}

	u, err := url.Parse(destURL)
	if err != nil {
		return nil, errors.New("destination URL is invalid")
	}
	if c.spec.ForwardPath && in.Path != "" && in.Path != "/" {
		u.Path = strings.TrimRight(u.Path, "/") + "/" + strings.TrimLeft(in.Path, "/")
		u.RawPath = ""
	}
	if c.path != nil {
		suffix, err := c.path.Render(ctx, lazyVars())
		if err != nil {
			return nil, fmt.Errorf("path: %w", err)
		}
		if strings.ContainsAny(suffix, "?#\r\n") || strings.Contains(suffix, "..") {
			return nil, errors.New("path: the rendered path must not contain ?, #, line breaks or '..'")
		}
		if suffix != "" {
			u.Path = strings.TrimRight(u.Path, "/") + "/" + strings.TrimLeft(suffix, "/")
			u.RawPath = ""
		}
	}
	if c.spec.ForwardQuery && in.RawQuery != "" {
		if u.RawQuery == "" {
			u.RawQuery = in.RawQuery
		} else {
			u.RawQuery += "&" + in.RawQuery
		}
	}
	out.URL = u.String()

	switch {
	case c.bodyExpr != nil:
		v, err := c.bodyExpr.Eval(ctx, lazyVars())
		if err != nil {
			return nil, fmt.Errorf("body_expression: %w", err)
		}
		if out.Body, err = marshalBody(v); err != nil {
			return nil, err
		}
		out.BodyModified = true
	case c.bodyTpl != nil:
		v, err := c.bodyTpl.Render(ctx, lazyVars())
		if err != nil {
			return nil, fmt.Errorf("body_template: %w", err)
		}
		if out.Body, err = marshalBody(v); err != nil {
			return nil, err
		}
		out.BodyModified = true
	}

	set := map[string]string{}
	for _, h := range c.headers {
		v, err := h.tpl.Render(ctx, lazyVars())
		if err != nil {
			return nil, fmt.Errorf("set_headers %s: %w", h.name, err)
		}
		if !ValidHeaderValue(v) {
			return nil, fmt.Errorf("set_headers %s: the rendered value is not a valid header value", h.name)
		}
		set[http.CanonicalHeaderKey(h.name)] = v
	}
	for _, h := range in.Headers {
		name := http.CanonicalHeaderKey(h[0])
		if droppedForwardHeaders[name] || forbiddenSetHeaders[name] || c.remove[name] {
			continue
		}
		if _, replaced := set[name]; replaced {
			continue
		}
		if out.BodyModified && (name == "Content-Type" || name == "Content-Encoding" || name == "Content-Md5") {
			continue
		}
		if !ValidHeaderName(h[0]) || !ValidHeaderValue(h[1]) {
			continue
		}
		out.Headers = append(out.Headers, [2]string{name, h[1]})
	}
	if out.BodyModified {
		if _, ok := set["Content-Type"]; !ok {
			out.Headers = append(out.Headers, [2]string{"Content-Type", "application/json"})
		}
	}
	for _, h := range c.headers {
		name := http.CanonicalHeaderKey(h.name)
		if v, ok := set[name]; ok {
			out.Headers = append(out.Headers, [2]string{name, v})
			delete(set, name)
		}
	}
	return out, nil
}

func marshalBody(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("the transformed body cannot be encoded as JSON: %w", err)
	}
	b := bytes.TrimRight(buf.Bytes(), "\n")
	if len(b) > MaxTransformedBody {
		return nil, fmt.Errorf("the transformed body is larger than %d bytes", MaxTransformedBody)
	}
	return b, nil
}

// TransformUsesLegacyCEL identifies transforms that compile only with the
// legacy declarations. Invalid definitions keep their ordinary diagnostics.
func TransformUsesLegacyCEL(t Transform) bool {
	if _, err := CompileTransform(t); err == nil {
		return false
	}
	_, err := CompileTransformProfile(t, LegacyRouteCEL)
	return err == nil
}
