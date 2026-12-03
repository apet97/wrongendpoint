package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/wrongendpoint/wrongendpoint/internal/outbound"
	"github.com/wrongendpoint/wrongendpoint/internal/store"
)

// Error is the error body of every API response with a 4xx or 5xx status.
// It follows RFC 9457 (problem details) and adds a stable machine-readable code.
type Error struct {
	Status    int                 `json:"status" doc:"HTTP status code."`
	Code      string              `json:"code" doc:"Stable machine-readable error code."`
	Title     string              `json:"title" doc:"Short summary of the status."`
	Detail    string              `json:"detail,omitempty" doc:"Explanation of this occurrence."`
	Errors    []*huma.ErrorDetail `json:"errors,omitempty" doc:"Field-level validation problems."`
	RequestID string              `json:"request_id,omitempty" doc:"Correlation identifier; also sent in the X-Request-Id header."`
}

func (e *Error) Error() string  { return e.Detail }
func (e *Error) GetStatus() int { return e.Status }

// ContentType implements huma.ContentTypeFilter.
func (e *Error) ContentType(ct string) string {
	if ct == "application/json" {
		return "application/problem+json"
	}
	return ct
}

var defaultCodes = map[int]string{
	http.StatusBadRequest:            "bad_request",
	http.StatusUnauthorized:          "unauthorized",
	http.StatusForbidden:             "forbidden",
	http.StatusNotFound:              "not_found",
	http.StatusMethodNotAllowed:      "method_not_allowed",
	http.StatusNotAcceptable:         "not_acceptable",
	http.StatusConflict:              "conflict",
	http.StatusGone:                  "gone",
	http.StatusRequestEntityTooLarge: "payload_too_large",
	http.StatusUnsupportedMediaType:  "unsupported_media_type",
	http.StatusUnprocessableEntity:   "validation_failed",
	http.StatusTooManyRequests:       "rate_limited",
	http.StatusInternalServerError:   "internal_error",
	http.StatusServiceUnavailable:    "unavailable",
}

func newError(status int, code, msg string, errs ...error) *Error {
	if code == "" {
		code = defaultCodes[status]
		if code == "" {
			code = "error"
		}
	}
	e := &Error{Status: status, Code: code, Title: http.StatusText(status), Detail: msg}
	for _, err := range errs {
		if err == nil {
			continue
		}
		if d, ok := err.(huma.ErrorDetailer); ok {
			e.Errors = append(e.Errors, d.ErrorDetail())
		} else {
			e.Errors = append(e.Errors, &huma.ErrorDetail{Message: err.Error()})
		}
	}
	return e
}

func init() {
	huma.NewError = func(status int, msg string, errs ...error) huma.StatusError {
		return newError(status, "", msg, errs...)
	}
	huma.NewErrorWithContext = func(ctx huma.Context, status int, msg string, errs ...error) huma.StatusError {
		e := newError(status, "", msg, errs...)
		if ctx != nil {
			if info := infoFrom(ctx.Context()); info != nil {
				e.RequestID = info.ID
			}
		}
		return e
	}
}

func errBadRequest(msg string) error { return newError(http.StatusBadRequest, "", msg) }
func errNotFound(what string) error  { return newError(http.StatusNotFound, "", what+" was not found.") }
func errForbidden(msg string) error  { return newError(http.StatusForbidden, "", msg) }
func errConflict(code, msg string) error {
	return newError(http.StatusConflict, code, msg)
}

// errInvalid reports a semantic validation failure on a field.
func errInvalid(field, msg string) error {
	e := newError(http.StatusUnprocessableEntity, "", msg)
	if field != "" {
		e.Errors = []*huma.ErrorDetail{{Message: msg, Location: "body." + field}}
	}
	return e
}

func errLimit(msg string) error {
	return newError(http.StatusUnprocessableEntity, "limit_exceeded", msg)
}

// mapStoreErr converts storage errors into API errors. Rows of other workspaces are
// reported exactly like rows that do not exist.
func (s *Server) mapStoreErr(err error, what string) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrNotFound):
		return errNotFound(what)
	case errors.Is(err, store.ErrConflict):
		return errConflict("conflict", what+" conflicts with an existing resource.")
	case outbound.IsBlocked(err):
		return newError(http.StatusUnprocessableEntity, "destination_not_allowed", err.Error())
	}
	var apiErr *Error
	if errors.As(err, &apiErr) {
		return apiErr
	}
	if errors.Is(err, context.Canceled) {
		// The client went away; nobody reads this response and it is not a server fault.
		return newError(499, "client_closed_request", "The request was cancelled by the client.")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		s.log.Warn("request timed out", "what", what)
		return newError(http.StatusGatewayTimeout, "timeout", "The request took too long. Try again.")
	}
	s.log.Error("request failed", "error", err, "what", what)
	return newError(http.StatusInternalServerError, "", "An internal error occurred.")
}
