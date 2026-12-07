package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strconv"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/danielgtaylor/huma/v2"
)

const validationMedia = "application/vnd.wrongendpoint.validation+json"

type DryRun struct {
	ValidateOnly bool `query:"dry_run" doc:"Validate without writing or sending. Returns a validation result rather than a resource."`
	checked      int
}

func (d *DryRun) preview() *DryRun { return d }
func (d *DryRun) checkURL(s *Server, raw string) error {
	if !d.ValidateOnly {
		return nil
	}
	if _, err := s.outbound.Policy().CheckURL(raw); err != nil {
		return newError(422, "destination_not_allowed", "The outbound policy denies this URL.")
	}
	d.checked++
	return nil
}

func (d *DryRun) validateDestination(ctx context.Context, s *Server, raw string) error {
	// Offline validation checks the final candidate with checkURL.
	if d.ValidateOnly {
		return nil
	}
	return s.checkDestinationURL(ctx, raw)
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
	apply := func(ctx context.Context, in *I) (*mutationOut[T], error) {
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
					policy = "static_checks_passed"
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
		} else if dry.ValidateOnly {
			err = run(ctx)
		} else {
			err = s.atomic(ctx, run)
		}
		return result, err
	}
	reg(s, method, path, id, tag, summary, p, apply, opts...)
	reg(s, http.MethodPost, "/previews"+path, "offline-"+id, tag, "Validate without writing or resolving destinations", p, func(ctx context.Context, in *I) (*Out[api.ValidationResult], error) {
		any(in).(interface{ preview() *DryRun }).preview().ValidateOnly = true
		v, err := apply(ctx, in)
		if err != nil {
			return nil, err
		}
		return out(*v.Body.validation), nil
	}, func(op *huma.Operation) { op.Metadata["offline"] = true })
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
