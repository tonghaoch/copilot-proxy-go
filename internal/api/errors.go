package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
)

// HTTPError wraps an HTTP response error.
type HTTPError struct {
	Message    string
	Type       string
	StatusCode int
	Body       string
	Cause      error
	Header     http.Header

	PriorAttemptUncertain bool
}

func (e *HTTPError) Error() string {
	if e.Body != "" {
		return fmt.Sprintf("HTTP %d: %s — %s", e.StatusCode, e.Message, e.Body)
	}
	return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Message)
}

func (e *HTTPError) Unwrap() error { return e.Cause }

// ParseUpstreamError prefers error.message over the top-level message.
// Only a nested error type overrides the status-derived type in ForwardError.
func ParseUpstreamError(body string) (detail ErrorDetail, nested bool) {
	var envelope struct {
		ErrorDetail
		Error ErrorDetail `json:"error"`
	}
	if json.Unmarshal([]byte(body), &envelope) != nil {
		return ErrorDetail{}, false
	}
	if envelope.Error.Message != "" {
		return envelope.Error, true
	}
	return envelope.ErrorDetail, false
}

// IncompleteRequestBody reports the upstream rejection that precedes inference.
func (e *HTTPError) IncompleteRequestBody() bool {
	if e.StatusCode != http.StatusRequestTimeout {
		return false
	}
	detail, _ := ParseUpstreamError(e.Body)
	return strings.EqualFold(strings.TrimSpace(detail.Message), "Timed out reading request body. Try again, or use a smaller request size.")
}

// InvalidRequest creates a client-facing 400 error for malformed or invalid
// request data while retaining the underlying cause for logs and inspection.
func InvalidRequest(message string, cause error) *HTTPError {
	return &HTTPError{
		Message:    message,
		Type:       "invalid_request_error",
		StatusCode: http.StatusBadRequest,
		Cause:      cause,
	}
}

// NewHTTPError creates an HTTPError from an HTTP response.
func NewHTTPError(resp *http.Response) *HTTPError {
	body, _ := io.ReadAll(resp.Body)
	return &HTTPError{
		Message:    resp.Status,
		Type:       ErrorTypeForStatus(resp.StatusCode),
		StatusCode: resp.StatusCode,
		Body:       string(body),
		Header:     resp.Header.Clone(),
	}
}

// ErrorTypeForStatus maps HTTP status codes to the error categories understood
// by OpenAI- and Anthropic-compatible clients.
func ErrorTypeForStatus(statusCode int) string {
	switch statusCode {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusConflict:
		return "conflict_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	default:
		if statusCode >= http.StatusInternalServerError {
			return "api_error"
		}
		return "invalid_request_error"
	}
}

// ErrorResponse is the JSON error format returned to clients.
type ErrorResponse struct {
	Error ErrorDetail `json:"error"`
}

type ErrorDetail struct {
	Message string `json:"message"`
	Type    string `json:"type"`
}

// ForwardError writes a structured JSON error response.
func ForwardError(w http.ResponseWriter, err error) {
	statusCode := http.StatusInternalServerError
	message := err.Error()
	errType := "internal_error"

	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		statusCode = httpErr.StatusCode
		message = httpErr.Message
		if httpErr.Type != "" {
			errType = httpErr.Type
		} else {
			errType = ErrorTypeForStatus(statusCode)
		}
		detail, nested := ParseUpstreamError(httpErr.Body)
		if detail.Message != "" {
			message = detail.Message
		}
		if nested && detail.Type != "" {
			errType = detail.Type
		}
	}

	slog.Error("request error", "status", statusCode, "message", message)

	w.Header().Set("Content-Type", "application/json")
	if httpErr != nil {
		copyResponseHeader(w.Header(), httpErr.Header, "Retry-After")
		copyResponseHeader(w.Header(), httpErr.Header, "X-Request-ID")
	}
	w.WriteHeader(statusCode)
	json.NewEncoder(w).Encode(ErrorResponse{
		Error: ErrorDetail{
			Message: message,
			Type:    errType,
		},
	})
}

func copyResponseHeader(dst, src http.Header, key string) {
	if value := src.Get(key); value != "" {
		dst.Set(key, value)
	}
}
