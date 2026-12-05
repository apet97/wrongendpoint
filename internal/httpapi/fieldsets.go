package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/danielgtaylor/huma/v2"
	"reflect"
	"strings"
)

const sparseMedia = "application/vnd.wrongendpoint.sparse+json"

type FieldSet struct {
	Fields string `query:"fields" maxLength:"512" doc:"Comma-separated top-level item fields. The page envelope is unchanged. Selected pages use application/vnd.wrongendpoint.sparse+json."`
}

func (f FieldSet) fieldSet() string { return f.Fields }

type projectedPage[T any] struct {
	page   api.Page[T]
	fields []string
}

func (p projectedPage[T]) Schema(r huma.Registry) *huma.Schema {
	return r.Schema(reflect.TypeFor[api.Page[T]](), true, "")
}
func (p projectedPage[T]) ContentType(ct string) string {
	if len(p.fields) > 0 {
		return sparseMedia
	}
	return ct
}
func marshalDisplay(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte{'\n'}), nil
}
func (p projectedPage[T]) MarshalJSON() ([]byte, error) {
	if len(p.fields) == 0 {
		return marshalDisplay(p.page)
	}
	v := api.Page[map[string]json.RawMessage]{Items: make([]map[string]json.RawMessage, 0, len(p.page.Items)), NextCursor: p.page.NextCursor, HasMore: p.page.HasMore}
	for _, i := range p.page.Items {
		data, err := marshalDisplay(i)
		if err != nil {
			return nil, err
		}
		var item map[string]json.RawMessage
		if err = json.Unmarshal(data, &item); err != nil {
			return nil, err
		}
		selected := map[string]json.RawMessage{}
		for _, name := range p.fields {
			if value, ok := item[name]; ok {
				selected[name] = value
			}
		}
		v.Items = append(v.Items, selected)
	}
	return marshalDisplay(v)
}
func regFieldList[I interface{ fieldSet() string }, T any](s *Server, method, path, id, tag, summary string, perm auth.Permission, handler func(context.Context, *I) (*Out[api.Page[T]], error), opts ...opOption) {
	registry := s.OpenAPI().Components.Schemas
	item := registry.Schema(reflect.TypeFor[T](), false, "")
	reg(s, method, path, id, tag, summary, perm, func(ctx context.Context, in *I) (*Out[projectedPage[T]], error) {
		var names []string
		if csv := (*in).fieldSet(); csv != "" {
			names = strings.Split(csv, ",")
			for i, n := range names {
				names[i] = strings.TrimSpace(n)
				if item.Properties[names[i]] == nil {
					return nil, errBadRequest("Unknown field in fields: " + names[i] + ".")
				}
			}
		}
		p, e := handler(ctx, in)
		if e != nil {
			return nil, e
		}
		return out(projectedPage[T]{p.Body, names}), nil
	}, opts...)
	partial := *item
	partial.Required = nil
	page := *registry.Schema(reflect.TypeFor[api.Page[T]](), false, "")
	page.Properties = map[string]*huma.Schema{"items": {Type: "array", Items: &partial}, "next_cursor": page.Properties["next_cursor"], "has_more": page.Properties["has_more"]}
	s.OpenAPI().Paths[path].Get.Responses["200"].Content[sparseMedia] = &huma.MediaType{Schema: &page}
}
