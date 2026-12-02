// Package apierr defines the stable client errors of the gateway
// (docs/contracts.md section 6.1) and writes them in the OpenAI error shape.
package apierr

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// Stable error codes. Clients and the portal match on them.
const (
	CodeInvalidAPIKey       = "invalid_api_key"
	CodeModelNotAllowed     = "model_not_allowed"
	CodeModelNotFound       = "model_not_found"
	CodeModelNotApproved    = "model_not_approved"
	CodeRateLimitExceeded   = "rate_limit_exceeded"
	CodeQuotaExceeded       = "quota_exceeded"
	CodeNoCapacity          = "no_capacity"
	CodeModelActivating     = "model_activating"
	CodeModelUnavailable    = "model_unavailable"
	CodeEndpointSuspended   = "endpoint_suspended"
	CodeInsufficientBalance = "insufficient_balance"
	CodeBudgetExceeded      = "budget_exceeded"
	CodeManagedByGitOps     = "managed_by_gitops"
	CodeInvalidRequest      = "invalid_request_error"
	CodeRequestTooLarge     = "request_too_large"
	CodeForbidden           = "forbidden"
	CodeNotFound            = "not_found"
	CodeBlockedByGuardrails = "content_blocked"
	CodeGuardrailsFailed    = "guardrails_unavailable"
	CodeUpstreamError       = "upstream_error"
	CodeUnavailable         = "service_unavailable"
	CodeInternal            = "internal_error"
)

// Error is a client-facing error.
type Error struct {
	Status     int
	Code       string
	Message    string
	RetryAfter time.Duration
}

func (e *Error) Error() string { return fmt.Sprintf("%d %s: %s", e.Status, e.Code, e.Message) }

// New returns an error.
func New(status int, code, format string, args ...any) *Error {
	return &Error{Status: status, Code: code, Message: fmt.Sprintf(format, args...)}
}

// WithRetryAfter sets the Retry-After hint.
func (e *Error) WithRetryAfter(d time.Duration) *Error {
	c := *e
	c.RetryAfter = d
	return &c
}

// Type is the OpenAI error type for the status.
func (e *Error) Type() string {
	switch {
	case e.Status == http.StatusUnauthorized:
		return "authentication_error"
	case e.Status == http.StatusForbidden:
		return "permission_error"
	case e.Status == http.StatusNotFound:
		return "not_found_error"
	case e.Status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case e.Status == http.StatusPaymentRequired:
		return "insufficient_quota"
	case e.Status >= 500:
		return "server_error"
	}
	return "invalid_request_error"
}

// Body is the JSON error body: {"error":{"code","message","type"}}.
func (e *Error) Body() []byte {
	b, _ := json.Marshal(map[string]any{"error": map[string]any{"code": e.Code, "message": e.Message, "type": e.Type()}})
	return b
}

// Write sends the error.
func Write(w http.ResponseWriter, e *Error) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	if e.RetryAfter > 0 {
		h.Set("Retry-After", strconv.Itoa(int((e.RetryAfter+time.Second-1)/time.Second)))
	}
	w.WriteHeader(e.Status)
	_, _ = w.Write(e.Body())
}

// Common constructors.
var (
	ErrInvalidAPIKey = New(http.StatusUnauthorized, CodeInvalidAPIKey, "invalid or revoked API key")
	ErrInternal      = New(http.StatusInternalServerError, CodeInternal, "internal error")
)
