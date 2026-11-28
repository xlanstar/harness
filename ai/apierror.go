package ai

import (
	"strconv"
	"strings"
	"time"
)

// APIError is a failure that a model's service reported: an error reply,
// or an error event in a stream. Models return it wrapped, under
// ErrContextOverflow, ErrTransient or ErrRefused when those apply, so read
// it with errors.As. Failures to reach the service are not APIErrors.
type APIError struct {
	// Provider is the provider that failed; empty when the service is not
	// a provider's, such as an LLM proxy.
	Provider string
	// Status is the HTTP status of the reply; 0 for an error event in a
	// stream.
	Status int
	// Code is the service's own name of the error, such as
	// rate_limit_error, insufficient_quota or ThrottlingException; empty
	// when the service sent none.
	Code string
	// Message is the service's description of the error.
	Message string
	// RetryAfter is how long the service asked to wait before the request
	// is sent again (Retry-After, retry-after-ms); 0 when it did not ask.
	RetryAfter time.Duration
	// Err is the failure as the model received it, such as the SDK's
	// error.
	Err error
}

// Error returns Err's message after the provider, or, without Err, the
// status, code and message.
func (e *APIError) Error() string {
	var parts []string
	if e.Provider != "" {
		parts = append(parts, e.Provider)
	}
	if e.Err != nil {
		return strings.Join(append(parts, e.Err.Error()), ": ")
	}
	if e.Status != 0 {
		parts = append(parts, "HTTP "+strconv.Itoa(e.Status))
	}
	if e.Code != "" {
		parts = append(parts, e.Code)
	}
	return strings.Join(append(parts, e.Message), ": ")
}

func (e *APIError) Unwrap() error { return e.Err }
