package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/danielgtaylor/huma/v2"

	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/jackc/pgx/v5/pgconn"
)

type Error struct {
	Challenge string              `json:"challenge,omitempty" doc:"Short-lived second-factor challenge. Never log or share this value."`
	Status    int                 `json:"status" doc:"HTTP status code."`
	Code      string              `json:"code" doc:"Stable machine-readable error code."`
	Hint      string              `json:"hint" doc:"One action to take next."`
	DocsURL   string              `json:"docs_url" doc:"A documentation URL relative to this installation."`
	Title     string              `json:"title" doc:"Short summary of the status."`
	Detail    string              `json:"detail,omitempty" doc:"Explanation of this occurrence."`
	Errors    []*huma.ErrorDetail `json:"errors,omitempty" doc:"Field-level validation problems."`
	RequestID string              `json:"request_id,omitempty" doc:"Correlation identifier; also sent in the X-Request-Id header."`
}

func (e *Error) Error() string  { return e.Detail }
func (e *Error) GetStatus() int { return e.Status }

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
	hint := problemHints[code]
	if hint == "" {
		hint = problemHints["error"]
	}
	e := &Error{Status: status, Code: code, Title: http.StatusText(status), Detail: msg, Hint: hint, DocsURL: "/api/v1/openapi.json#/components/schemas/Error/properties/code"}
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
		// Decoder errors may include the entire request, including the setup token and password.
		if ctx != nil && ctx.Operation() != nil && (ctx.Operation().OperationID == "setup-instance" || ctx.Operation().OperationID == "create-environment-secret" || ctx.Operation().OperationID == "rotate-environment-secret" || ctx.Operation().OperationID == "enroll-connector" || ctx.Operation().OperationID == "reconcile-connector-invocation" || ctx.Operation().OperationID == "invoke-connector" || ctx.Operation().OperationID == "plan-configuration" || ctx.Operation().OperationID == "apply-configuration" || ctx.Operation().OperationID == "read-git-configuration") {
			errs = nil
		}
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

func (s *Server) mapStoreErr(err error, what string) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrNotFound):
		return errNotFound(what)
	case errors.Is(err, store.ErrProtectedCapture):
		return errForbidden("The capture contains a protected request target.")
	case errors.Is(err, store.ErrNotRetryable):
		return errConflict("not_retryable", "Only dead or cancelled deliveries can be retried.")
	case errors.Is(err, store.ErrRetryRequiresReplay):
		return errConflict("reviewed_replay_required", "This delivery cannot be retried with its recorded authority. Create a newly reviewed replay.")
	case errors.Is(err, store.ErrEffectUnavailable):
		return newError(http.StatusServiceUnavailable, "", err.Error())
	case errors.Is(err, store.ErrEffectKeyConflict):
		return errConflict("idempotency_key_reused", err.Error())
	case errors.Is(err, store.ErrProfileLimit):
		return errLimit("This workspace has reached the credential resource limit.")
	case errors.Is(err, store.ErrActiveSecretLimit):
		return errLimit("An endpoint can have at most five active signing secrets. Remove a key or rotate with zero hours of overlap.")
	case errors.Is(err, store.ErrPublisherWriteActive):
		return errConflict("transmission_active", "Wait for the in-flight transmission window to close.")
	case errors.Is(err, store.ErrConflict):
		return errConflict("conflict", what+" conflicts with an existing resource.")
	case errors.Is(err, store.ErrStartInProgress):
		return errConflict("idempotency_in_progress", "A request with this Idempotency-Key is still in progress.")
	case errors.Is(err, store.ErrExecutionApproval):
		return errForbidden(err.Error())
	case errors.Is(err, store.ErrGatewayReplayDestination):
		return errConflict("gateway_replay_requires_destination", err.Error())
	case errors.Is(err, store.ErrUpgradeDeliveryHeld):
		return errConflict("conflict", err.Error())
	case errors.Is(err, store.ErrDestinationBinding):
		return errConflict("conflict", err.Error())
	case errors.Is(err, store.ErrDestinationCapacity):
		return newError(http.StatusTooManyRequests, "rate_limited", err.Error())
	case errors.Is(err, store.ErrCaptureBudget):
		return newError(http.StatusInsufficientStorage, "quota_exceeded", "The workspace storage quota is exhausted.")
	case errors.Is(err, store.ErrTransmissionBudget):
		return newError(http.StatusTooManyRequests, "rate_limited", "The workspace transmission budget is exhausted.")
	case errors.Is(err, store.ErrVerificationBudget):
		return newError(http.StatusTooManyRequests, "verification_budget_exhausted", "The verification probe budget is exhausted. Try again in five minutes.")
	case outbound.IsBlocked(err):
		return newError(http.StatusUnprocessableEntity, "destination_not_allowed", err.Error())
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "mock_rules_bytes_limit" {
		return errLimit("A mock can store up to 8 MiB of rule configuration.")
	}
	var headerErr huma.HeadersError
	if errors.As(err, &headerErr) {
		return err
	}
	var apiErr *Error
	if errors.As(err, &apiErr) {
		return apiErr
	}
	if errors.Is(err, context.Canceled) {
		return newError(499, "client_closed_request", "The request was cancelled by the client.")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		s.log.Warn("request timed out", "what", what)
		return newError(http.StatusGatewayTimeout, "timeout", "The request took too long. Try again.")
	}
	s.log.Error("request failed", "error", err, "what", what)
	return newError(http.StatusInternalServerError, "", "An internal error occurred.")
}

func captureRefusal(status int, code string, retryAfter int) error {
	problem := newError(status, code, "The endpoint refused the request: "+code+".")
	if retryAfter > 0 {
		return huma.ErrorWithHeaders(problem, http.Header{"Retry-After": {strconv.Itoa(retryAfter)}})
	}
	return problem
}
