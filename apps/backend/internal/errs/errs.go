// Package errs defines the error type that handlers turn into HTTP responses.
package errs

import "net/http"

type FieldError struct {
	Field string `json:"field"`
	Error string `json:"error"`
}

type HTTPError struct {
	Code    string       `json:"code"`
	Message string       `json:"message"`
	Status  int          `json:"status"`
	Errors  []FieldError `json:"errors,omitempty"`
	// RetryAfter is sent as a header, in seconds, when positive.
	RetryAfter int `json:"-"`
}

func (e *HTTPError) Error() string { return e.Message }

func BadRequest(code, message string, fields ...FieldError) *HTTPError {
	return &HTTPError{Code: code, Message: message, Status: http.StatusBadRequest, Errors: fields}
}

func Unauthorized() *HTTPError {
	return &HTTPError{Code: "UNAUTHORIZED", Message: "Unauthorized", Status: http.StatusUnauthorized}
}

func Forbidden() *HTTPError {
	return &HTTPError{Code: "FORBIDDEN", Message: "Forbidden", Status: http.StatusForbidden}
}

// NotFound is also the answer for things the caller may not see, so it carries no detail.
func NotFound() *HTTPError {
	return &HTTPError{Code: "NOT_FOUND", Message: "Resource not found", Status: http.StatusNotFound}
}

func Conflict(code, message string) *HTTPError {
	return &HTTPError{Code: code, Message: message, Status: http.StatusConflict}
}

func TooManyRequests(retryAfter int) *HTTPError {
	return &HTTPError{Code: "RATE_LIMITED", Message: "Too many requests", Status: http.StatusTooManyRequests, RetryAfter: retryAfter}
}

func Unavailable(retryAfter int) *HTTPError {
	return &HTTPError{Code: "UNAVAILABLE", Message: "Service temporarily unavailable", Status: http.StatusServiceUnavailable, RetryAfter: retryAfter}
}

func Internal() *HTTPError {
	return &HTTPError{Code: "INTERNAL_SERVER_ERROR", Message: "Internal server error", Status: http.StatusInternalServerError}
}
