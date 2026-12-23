package api

import (
	"fmt"
	"net/http"
)

// Standard typed error codes returned by the Compute API.
const (
	ErrCodeUnauthenticated       = "unauthenticated"
	ErrCodePermissionDenied      = "permission_denied"
	ErrCodeNotFound              = "not_found"
	ErrCodeQuotaExceeded         = "quota_exceeded"
	ErrCodeConflict              = "conflict"
	ErrCodePreconditionFailed    = "precondition_failed"
	ErrCodeBadRequest            = "bad_request"
	ErrCodeRateLimited           = "rate_limited"
	ErrCodeTimeout               = "timeout"
	ErrCodeServiceUnavailable    = "service_unavailable"
	ErrCodeInternalError         = "internal_error"
	ErrCodeResourceLimitExceeded = "RESOURCE_LIMIT_EXCEEDED"
)

// APIError is the standard structured error envelope returned by REST and WS APIs.
type APIError struct {
	Code            string         `json:"code"`
	Message         string         `json:"message"`
	Details         map[string]any `json:"details,omitempty"`
	ResourceVersion int64          `json:"resource_version,omitempty"`
	TraceID         string         `json:"trace_id,omitempty"`
}

func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("[%s] %s", e.Code, e.Message)
}

// HTTPStatus returns the HTTP status code corresponding to e.Code.
func (e *APIError) HTTPStatus() int {
	if e == nil {
		return http.StatusInternalServerError
	}
	return HTTPStatusForCode(e.Code)
}

// HTTPStatusForCode maps a typed API error code to an HTTP status code.
func HTTPStatusForCode(code string) int {
	switch code {
	case ErrCodeBadRequest:
		return http.StatusBadRequest
	case ErrCodeUnauthenticated:
		return http.StatusUnauthorized
	case ErrCodePermissionDenied, ErrCodeQuotaExceeded, ErrCodeResourceLimitExceeded:
		return http.StatusForbidden
	case ErrCodeNotFound:
		return http.StatusNotFound
	case ErrCodeConflict:
		return http.StatusConflict
	case ErrCodePreconditionFailed:
		return http.StatusPreconditionFailed
	case ErrCodeRateLimited:
		return http.StatusTooManyRequests
	case ErrCodeTimeout:
		return http.StatusGatewayTimeout
	case ErrCodeServiceUnavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

// NewAPIError constructs a standard APIError.
func NewAPIError(code, message, traceID string) *APIError {
	return &APIError{
		Code:    code,
		Message: message,
		TraceID: traceID,
	}
}

// NewConflictError constructs an optimistic-concurrency conflict APIError.
func NewConflictError(message string, resourceVersion int64, traceID string) *APIError {
	return &APIError{
		Code:            ErrCodeConflict,
		Message:         message,
		ResourceVersion: resourceVersion,
		TraceID:         traceID,
	}
}

// NewQuotaError constructs a quota-exceeded APIError with resource usage details.
func NewQuotaError(resource string, limit, used, requested int64, traceID string) *APIError {
	return &APIError{
		Code:    ErrCodeQuotaExceeded,
		Message: fmt.Sprintf("quota exceeded for resource %s: limit %d, used %d, requested %d", resource, limit, used, requested),
		Details: map[string]any{
			"resource":  resource,
			"limit":     limit,
			"used":      used,
			"requested": requested,
		},
		TraceID: traceID,
	}
}
