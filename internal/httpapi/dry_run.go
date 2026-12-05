package httpapi

import (
	"context"
	"encoding/json"
	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/danielgtaylor/huma/v2"
	"net/http"
	"reflect"
	"strconv"
)

const validationMedia = "application/vnd.wrongendpoint.validation+json"

type DryRun struct {
	ValidateOnly bool `query:"dry_run" doc:"Validate without writing or sending. Returns a validation result rather than a resource."`
	checked      int
}

func (d *DryRun) preview() *DryRun { return d }
func (d *DryRun) checkURL(ctx context.Context, s *Server, raw string) error {
	if !d.ValidateOnly {
		return nil
	}
	if err := s.outbound.Resolve(ctx, raw); err != nil {
		if outbound.IsBlocked(err) {
			return newError(422, "destination_not_allowed", "The outbound policy denies this URL.")
		}
		return newError(503, "unavailable", "The destination address could not be resolved.")
	}
	d.checked++
	return nil
}

type mutationValue[T any] struct {
	value      *T
	validation *api.ValidationResult
}

func (v mutationValue[T]) Schema(r huma.Registry) *huma.Schema {
	return r.Schema(reflect.TypeFor[T](), true, "")
}
func (v mutationValue[T]) ContentType(ct string) string {
	if v.validation != nil {
		return validationMedia
	}
	return ct
}
func (v mutationValue[T]) MarshalJSON() ([]byte, error) {
	if v.validation != nil {
		return json.Marshal(v.validation)
	}
	return json.Marshal(v.value)
}

type mutationOut[T any] struct {
	Status int
	ETag   string `header:"ETag"`
	Body   mutationValue[T]
}

func regMutation[I, T any](s *Server, method, path, id, tag, summary string, p auth.Permission, h func(context.Context, *I) (*Out[T], error), opts ...opOption) {
	patch := method == http.MethodPatch
	if patch {
		opts = append(opts, editErrors)
	}
	opts = append(opts, func(op *huma.Operation) { op.Metadata["dry_run"] = true })
	reg(s, method, path, id, tag, summary, p, func(ctx context.Context, in *I) (*mutationOut[T], error) {
		dry := any(in).(interface{ preview() *DryRun }).preview()
		result := &mutationOut[T]{Status: 200}
		run := func(c context.Context) error {
			v, e := h(c, in)
			if e != nil {
				return e
			}
			if dry.ValidateOnly {
				if v != nil {
					return newError(500, "internal_error", "Unexpected result from validation.")
				}
				policy := "not_applicable"
				if dry.checked > 0 {
					policy = "allowed"
				}
				result.Body.validation = &api.ValidationResult{Valid: true, OutboundPolicy: policy, CheckedDestinations: dry.checked}
				return nil
			}
			result.Body.value = &v.Body
			if patch {
				result.ETag, e = entityTag(v.Body)
				return e
			}
			result.Status = 201
			return nil
		}
		var err error
		if patch {
			_, err = s.runEdit(ctx, path, in, run)
		} else {
			err = run(ctx)
		}
		return result, err
	}, opts...)
	item := s.OpenAPI().Paths[path]
	op := item.Post
	if patch {
		op = item.Patch
	}
	r := op.Responses["200"]
	if r == nil {
		r = &huma.Response{Description: "Validation result", Content: map[string]*huma.MediaType{}}
		op.Responses["200"] = r
	}
	r.Content[validationMedia] = &huma.MediaType{Schema: s.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[api.ValidationResult](), true, "")}
}
func dryRequested(ctx huma.Context) bool {
	enabled, _ := ctx.Operation().Metadata["dry_run"].(bool)
	v, _ := strconv.ParseBool(ctx.Query("dry_run"))
	return enabled && v
}
