package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/tomato-live/tomato/internal/platform/logging"
)

// Canonical error codes matching IMPLEMENTATION_PLAN.md section 6.2.
const (
	CodeValidationFailed       = "VALIDATION_FAILED"
	CodeIdempotencyKeyRequired = "IDEMPOTENCY_KEY_REQUIRED"
	CodeMalformedJSON          = "MALFORMED_JSON"
	CodeInvalidSignatureHeader = "INVALID_SIGNATURE_HEADER"
	CodeUnauthenticated        = "UNAUTHENTICATED"
	CodeTokenExpired           = "TOKEN_EXPIRED"
	CodeInvalidSignature       = "INVALID_SIGNATURE"
	CodeSignatureExpired       = "SIGNATURE_EXPIRED"
	CodeForbidden              = "FORBIDDEN"
	CodeNotAssignedRider       = "NOT_ASSIGNED_RIDER"
	CodeNotFound               = "NOT_FOUND"
	CodeOrderNotFound          = "ORDER_NOT_FOUND"
	CodeOfferNotFound          = "OFFER_NOT_FOUND"
	CodeRestaurantNotFound     = "RESTAURANT_NOT_FOUND"
	CodeInvalidTransition      = "INVALID_TRANSITION"
	CodePaymentRequired        = "PAYMENT_REQUIRED"
	CodeOfferExpired           = "OFFER_EXPIRED"
	CodeOfferNotPending        = "OFFER_NOT_PENDING"
	CodeOrderNotAvailable      = "ORDER_NOT_AVAILABLE"
	CodeRiderAtCapacity        = "RIDER_AT_CAPACITY"
	CodeIdempotencyKeyReused   = "IDEMPOTENCY_KEY_REUSED"
	CodeAmountMismatch         = "AMOUNT_MISMATCH"
	CodeRateLimited            = "RATE_LIMITED"
	CodeInternal               = "INTERNAL"
)

// ErrorBody is the inner payload of the standard API error envelope.
type ErrorBody struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Details   any    `json:"details,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

// ValidationIssue describes a single field validation failure.
type ValidationIssue struct {
	Field string `json:"field"`
	Issue string `json:"issue"`
}

// APIError implements huma.StatusError and marshals into the single canonical envelope:
// {"error":{"code":"...","message":"...","details":...,"request_id":"..."}}.
type APIError struct {
	Status int       `json:"-"`
	Err    ErrorBody `json:"error"`
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s: %s", e.Err.Code, e.Err.Message)
}

func (e *APIError) GetStatus() int {
	if e.Status <= 0 {
		return http.StatusInternalServerError
	}
	return e.Status
}

// WithRequestID attaches the request ID to the error envelope if missing.
func (e *APIError) WithRequestID(ctx context.Context) *APIError {
	if e == nil {
		return nil
	}
	if e.Err.RequestID == "" {
		e.Err.RequestID = logging.RequestID(ctx)
	}
	return e
}

// NewAPIError constructs an APIError with explicit status, code, message, and optional details.
func NewAPIError(status int, code, message string, details any) *APIError {
	return &APIError{
		Status: status,
		Err: ErrorBody{
			Code:    code,
			Message: message,
			Details: details,
		},
	}
}

// InstallHumaErrorHandler overrides huma.NewError so all framework validation and
// routing errors use the Tomato Live canonical envelope instead of RFC 9457 problem+json.
func InstallHumaErrorHandler() {
	huma.NewError = func(status int, msg string, errs ...error) huma.StatusError {
		code := statusToDefaultCode(status)
		var details any

		if status == http.StatusBadRequest || status == http.StatusUnprocessableEntity {
			var issues []ValidationIssue
			for _, err := range errs {
				if err == nil {
					continue
				}
				var ed huma.ErrorDetailer
				if errors.As(err, &ed) {
					d := ed.ErrorDetail()
					field := strings.TrimPrefix(d.Location, "body.")
					if field == "" {
						field = d.Location
					}
					issues = append(issues, ValidationIssue{
						Field: field,
						Issue: d.Message,
					})
				} else {
					issues = append(issues, ValidationIssue{
						Field: "request",
						Issue: err.Error(),
					})
				}
			}
			if len(issues) > 0 {
				details = issues
				if status == http.StatusUnprocessableEntity && strings.Contains(strings.ToLower(msg), "validation") {
					status = http.StatusBadRequest
					code = CodeValidationFailed
				}
			}
			if strings.Contains(strings.ToLower(msg), "json") && len(issues) == 0 {
				code = CodeMalformedJSON
			}
		}

		if status >= 500 {
			code = CodeInternal
			msg = "Internal server error"
			details = nil
		}

		return &APIError{
			Status: status,
			Err: ErrorBody{
				Code:    code,
				Message: msg,
				Details: details,
			},
		}
	}
}

func statusToDefaultCode(status int) string {
	switch status {
	case http.StatusBadRequest:
		return CodeValidationFailed
	case http.StatusUnauthorized:
		return CodeUnauthenticated
	case http.StatusForbidden:
		return CodeForbidden
	case http.StatusNotFound:
		return CodeNotFound
	case http.StatusConflict:
		return CodeInvalidTransition
	case http.StatusUnprocessableEntity:
		return CodeValidationFailed
	case http.StatusTooManyRequests:
		return CodeRateLimited
	default:
		if status >= 500 {
			return CodeInternal
		}
		return CodeValidationFailed
	}
}

// WriteError writes an APIError directly to an http.ResponseWriter.
func WriteError(w http.ResponseWriter, r *http.Request, err *APIError) {
	if err == nil {
		err = NewAPIError(http.StatusInternalServerError, CodeInternal, "Internal server error", nil)
	}
	err = err.WithRequestID(r.Context())
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(err.GetStatus())
	_ = json.NewEncoder(w).Encode(err)
}

// FromErr normalizes any error into an *APIError for HTTP responses.
func FromErr(ctx context.Context, err error) *APIError {
	if err == nil {
		return nil
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.WithRequestID(ctx)
	}
	return NewAPIError(http.StatusInternalServerError, CodeInternal, "Internal server error", nil).WithRequestID(ctx)
}

// Convenience constructors.
func ErrBadRequest(code, msg string, details any) *APIError {
	return NewAPIError(http.StatusBadRequest, code, msg, details)
}

func ErrUnauthorized(code, msg string) *APIError {
	return NewAPIError(http.StatusUnauthorized, code, msg, nil)
}

func ErrForbidden(code, msg string) *APIError {
	return NewAPIError(http.StatusForbidden, code, msg, nil)
}

func ErrNotFound(code, msg string) *APIError {
	return NewAPIError(http.StatusNotFound, code, msg, nil)
}

func ErrConflict(code, msg string, details any) *APIError {
	return NewAPIError(http.StatusConflict, code, msg, details)
}

func ErrUnprocessable(code, msg string, details any) *APIError {
	return NewAPIError(http.StatusUnprocessableEntity, code, msg, details)
}

func ErrInternal() *APIError {
	return NewAPIError(http.StatusInternalServerError, CodeInternal, "Internal server error", nil)
}
