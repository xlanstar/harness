package transient

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/xlanstar/harness/ai"
)

func TestIs(t *testing.T) {
	for _, tc := range []struct {
		status int
		msg    string
		want   bool
	}{
		{status: 429, msg: "rate_limit_error: Number of request tokens has exceeded your per-minute rate limit", want: true},
		{status: 529, msg: "overloaded_error: Overloaded", want: true},
		{status: 503, msg: "", want: true},
		{status: 409, msg: "conflict", want: true},
		{
			status: 429,
			msg:    "insufficient_quota: You exceeded your current quota, please check your plan and billing details.",
		},
		{status: 400, msg: "invalid_request_error: Your credit balance is too low"},
		{status: 401, msg: "authentication_error: invalid x-api-key"},
		{status: 400, msg: "max 500 images per request"}, // the request is at fault, whatever the message
		{status: 404, msg: "model not found"},
		{
			status: 200,
			msg:    `received error while streaming: {"type":"error","error":{"type":"overloaded_error"}}`,
			want:   true,
		},
		{status: 0, msg: "ThrottlingException: Too many tokens, please wait before trying again.", want: true},
		{status: 0, msg: "ModelStreamErrorException: The model stream failed", want: true},
		{status: 0, msg: "ServiceQuotaExceededException: daily token quota exceeded"},
		{status: 0, msg: "server_error: The server had an error while processing your request.", want: true},
		{status: 0, msg: "read tcp 10.0.0.1:443: connection reset by peer", want: true},
		{status: 0, msg: "unexpected EOF", want: true},
		{status: 0, msg: "net/http: timeout awaiting response headers", want: true},
		{status: 0, msg: "Provider returned error", want: true},
		{status: 0, msg: "RESOURCE_EXHAUSTED: Resource has been exhausted (e.g. check quota).", want: true},
		{status: 0, msg: "invalid tool schema"},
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
		{name: "seconds", header: http.Header{"Retry-After": {"7"}}, want: 7 * time.Second},
		{name: "fraction", header: http.Header{"Retry-After": {"1.5"}}, want: 1500 * time.Millisecond},
		{
			name:   "date",
			header: http.Header{"Retry-After": {now.Add(30 * time.Second).Format(http.TimeFormat)}},
			want:   30 * time.Second,
		},
		{
			name:   "past date",
			header: http.Header{"Retry-After": {now.Add(-time.Minute).Format(http.TimeFormat)}},
			want:   0,
		},
		{
			name:   "ms first",
			header: http.Header{"Retry-After-Ms": {"250"}, "Retry-After": {"7"}},
			want:   250 * time.Millisecond,
		},
		{name: "bad ms", header: http.Header{"Retry-After-Ms": {"soon"}, "Retry-After": {"7"}}, want: 7 * time.Second},
		{name: "negative", header: http.Header{"Retry-After": {"-1"}}, want: 0},
		{name: "garbage", header: http.Header{"Retry-After": {"later"}}, want: 0},
		{name: "huge", header: http.Header{"Retry-After": {"1e300"}}, want: math.MaxInt64},
		{name: "none", header: http.Header{}, want: 0},
	} {
		if got := retryAfter(tc.header, now); got != tc.want {
			t.Errorf("%s: retryAfter = %v, want %v", tc.name, got, tc.want)
		}
	}
}
