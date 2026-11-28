package transient

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/futurenestit/harness/ai"
)

func TestIs(t *testing.T) {
	for _, tc := range []struct {
		status int
		msg    string
		want   bool
	}{
		{429, "rate_limit_error: Number of request tokens has exceeded your per-minute rate limit", true},
		{529, "overloaded_error: Overloaded", true},
		{503, "", true},
		{409, "conflict", true},
		{429, "insufficient_quota: You exceeded your current quota, please check your plan and billing details.", false},
		{400, "invalid_request_error: Your credit balance is too low", false},
		{401, "authentication_error: invalid x-api-key", false},
		{400, "max 500 images per request", false}, // the request is at fault, whatever the message
		{404, "model not found", false},
		{200, `received error while streaming: {"type":"error","error":{"type":"overloaded_error"}}`, true},
		{0, "ThrottlingException: Too many tokens, please wait before trying again.", true},
		{0, "ModelStreamErrorException: The model stream failed", true},
		{0, "ServiceQuotaExceededException: daily token quota exceeded", false},
		{0, "server_error: The server had an error while processing your request.", true},
		{0, "read tcp 10.0.0.1:443: connection reset by peer", true},
		{0, "unexpected EOF", true},
		{0, "net/http: timeout awaiting response headers", true},
		{0, "Provider returned error", true},
		{0, "RESOURCE_EXHAUSTED: Resource has been exhausted (e.g. check quota).", true},
		{0, "invalid tool schema", false},
	} {
		if got := Is(tc.status, tc.msg); got != tc.want {
			t.Errorf("Is(%d, %q) = %v, want %v", tc.status, tc.msg, got, tc.want)
		}
	}
}

func TestWrap(t *testing.T) {
	cause := errors.New("p: 503 Service Unavailable")
	err := Wrap(cause, 503, cause.Error())
	if !errors.Is(err, ai.ErrTransient) || !errors.Is(err, cause) ||
		err.Error() != "ai: transient error: p: 503 Service Unavailable" {
		t.Errorf("Wrap(transient) = %v", err)
	}
	for name, err := range map[string]error{
		"permanent": errors.New("p: invalid request"),
		"overflow":  fmt.Errorf("%w: p: prompt is too long (server error)", ai.ErrContextOverflow),
		"canceled":  fmt.Errorf("p: %w", context.Canceled),
		"deadline":  fmt.Errorf("p: timeout: %w", context.DeadlineExceeded),
	} {
		if got := Wrap(err, 0, err.Error()); got != err { //nolint:errorlint // Wrap must return err itself
			t.Errorf("Wrap(%s) = %v, want the error unchanged", name, got)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		header http.Header
		want   time.Duration
	}{
		{"seconds", http.Header{"Retry-After": {"7"}}, 7 * time.Second},
		{"fraction", http.Header{"Retry-After": {"1.5"}}, 1500 * time.Millisecond},
		{"date", http.Header{"Retry-After": {now.Add(30 * time.Second).Format(http.TimeFormat)}}, 30 * time.Second},
		{"past date", http.Header{"Retry-After": {now.Add(-time.Minute).Format(http.TimeFormat)}}, 0},
		{"ms first", http.Header{"Retry-After-Ms": {"250"}, "Retry-After": {"7"}}, 250 * time.Millisecond},
		{"bad ms", http.Header{"Retry-After-Ms": {"soon"}, "Retry-After": {"7"}}, 7 * time.Second},
		{"negative", http.Header{"Retry-After": {"-1"}}, 0},
		{"garbage", http.Header{"Retry-After": {"later"}}, 0},
		{"huge", http.Header{"Retry-After": {"1e300"}}, math.MaxInt64},
		{"none", http.Header{}, 0},
	} {
		if got := retryAfter(tc.header, now); got != tc.want {
			t.Errorf("%s: retryAfter = %v, want %v", tc.name, got, tc.want)
		}
	}
}
