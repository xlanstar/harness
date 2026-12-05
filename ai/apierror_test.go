package ai_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/xlanstar/harness/ai"
)

func TestAPIError_Error(t *testing.T) {
	sdkErr := errors.New("POST /v1/messages: 429 Too Many Requests")
	tests := []struct {
		name string
		err  *ai.APIError
		want string
	}{
		{
			name: "with err",
			err:  &ai.APIError{Provider: "anthropic", Status: 429, Message: "slow down", Err: sdkErr},
			want: "anthropic: POST /v1/messages: 429 Too Many Requests",
		},
		{
			name: "without err",
			err:  &ai.APIError{Provider: "openai", Status: 429, Code: "rate_limit_exceeded", Message: "slow down"},
			want: "openai: HTTP 429: rate_limit_exceeded: slow down",
		},
		{
			name: "stream event",
			err:  &ai.APIError{Provider: "openai", Code: "server_error", Message: "boom"},
			want: "openai: server_error: boom",
		},
		{name: "no provider", err: &ai.APIError{Err: sdkErr}, want: sdkErr.Error()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.err.Error(); got != tt.want {
				t.Errorf("Error() = %q, want %q", got, tt.want)
			}
		})
	}
}

// A model marks an APIError with the sentinels around it: both read.
func TestAPIError_wrapped(t *testing.T) {
	sdkErr := errors.New("sdk")
	reported := &ai.APIError{Provider: "p", Status: 503, RetryAfter: time.Second, Err: sdkErr}
	err := fmt.Errorf("%w: %w", ai.ErrTransient, reported)

	apiErr, ok := errors.AsType[*ai.APIError](err)
	if !ok || apiErr.RetryAfter != time.Second {
		t.Fatalf("errors.As(%v) = %v, want the APIError", err, apiErr)
	}
	if !errors.Is(err, ai.ErrTransient) || !errors.Is(err, sdkErr) {
		t.Errorf("err = %v, want ErrTransient and the SDK's error", err)
	}
}
