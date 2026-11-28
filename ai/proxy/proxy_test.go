package proxy_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/futurenestit/harness/ai"
	"github.com/futurenestit/harness/ai/proxy"
)

func TestError_Unwrap(t *testing.T) {
	t.Parallel()
	tests := []struct {
		code     string
		expected error
	}{
		{proxy.CodeContextOverflow, ai.ErrContextOverflow},
		{proxy.CodeTransient, ai.ErrTransient},
		{proxy.CodeRefused, ai.ErrRefused},
		{proxy.CodeUpstream, nil},
		{proxy.CodeQuotaExceeded, nil},
		{"custom_code", nil},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			t.Parallel()
			if got := (&proxy.Error{Code: tt.code}).Unwrap(); !errors.Is(got, tt.expected) || (tt.expected == nil) != (got == nil) {
				t.Errorf("Unwrap() = %v, want %v", got, tt.expected)
			}
		})
	}
}

func TestError_Error(t *testing.T) {
	t.Parallel()
	err := &proxy.Error{Code: proxy.CodeUnknownModel, Message: "no model x"}
	if got, want := err.Error(), "llm proxy: unknown_model: no model x"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

// TestCodeOf checks the round trip: the code the proxy sends for an error
// unwraps on the client to the sentinel the error carried.
func TestCodeOf(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		err      error
		code     string
		sentinel error
	}{
		{"context overflow", fmt.Errorf("prompt too long: %w", ai.ErrContextOverflow), proxy.CodeContextOverflow, ai.ErrContextOverflow},
		{"transient", fmt.Errorf("%w: 529", ai.ErrTransient), proxy.CodeTransient, ai.ErrTransient},
		{"refused", fmt.Errorf("%w: the model refused to answer", ai.ErrRefused), proxy.CodeRefused, ai.ErrRefused},
		{"refused and transient", errors.Join(ai.ErrTransient, ai.ErrRefused), proxy.CodeRefused, ai.ErrRefused},
		{"other", errors.New("invalid api key"), proxy.CodeUpstream, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			code := proxy.CodeOf(tt.err)
			if code != tt.code {
				t.Fatalf("CodeOf() = %q, want %q", code, tt.code)
			}
			if tt.sentinel != nil && !errors.Is(&proxy.Error{Code: code}, tt.sentinel) {
				t.Errorf("the client's error for %q is not %v", code, tt.sentinel)
			}
		})
	}
}

func TestError_JSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		err      proxy.Error
		json     string
		expected time.Duration // after the round trip
	}{
		{"no wait", proxy.Error{Code: proxy.CodeTransient, Message: "busy"}, `{"code":"transient_error","message":"busy"}`, 0},
		{"rounded up", proxy.Error{Code: proxy.CodeTransient, RetryAfter: 1500 * time.Microsecond}, `{"code":"transient_error","message":"","retry_after_ms":2}`, 2 * time.Millisecond},
		{"excessive", proxy.Error{Code: proxy.CodeTransient, RetryAfter: math.MaxInt64}, `{"code":"transient_error","message":"","retry_after_ms":9223372036855}`, math.MaxInt64},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			data, err := json.Marshal(proxy.Frame{Error: &tt.err})
			if err != nil {
				t.Fatal(err)
			}
			if got, want := string(data), `{"error":`+tt.json+`}`; got != want {
				t.Errorf("frame = %s, want %s", got, want)
			}
			var f proxy.Frame
			if err := json.Unmarshal(data, &f); err != nil {
				t.Fatal(err)
			}
			want := tt.err
			want.RetryAfter = tt.expected
			if *f.Error != want {
				t.Errorf("decoded %+v, want %+v", *f.Error, want)
			}
		})
	}
}

func TestErrorOf(t *testing.T) {
	t.Parallel()
	upstream := fmt.Errorf("%w: %w", ai.ErrTransient, &ai.APIError{Provider: "openai", Status: 429, Message: "slow down", RetryAfter: time.Second})
	got := proxy.ErrorOf(upstream)
	if want := (proxy.Error{Code: proxy.CodeTransient, Message: upstream.Error(), RetryAfter: time.Second}); *got != want {
		t.Errorf("ErrorOf() = %+v, want %+v", *got, want)
	}
	if got := proxy.ErrorOf(errors.New("boom")); got.RetryAfter != 0 || got.Code != proxy.CodeUpstream {
		t.Errorf("ErrorOf() = %+v, want no wait", *got)
	}
}
