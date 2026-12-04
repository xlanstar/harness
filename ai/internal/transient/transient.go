// Package transient recognizes failures that may not happen again when the
// same request is sent (pi's retryable errors), by HTTP status and message,
// and marks them with ai.ErrTransient.
package transient

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/xlanstar/harness/ai"
)

// statuses are the HTTP statuses of transient failures; 529 is Anthropic's
// overloaded.
var statuses = map[int]bool{
	http.StatusRequestTimeout:      true,
	http.StatusConflict:            true,
	http.StatusTooManyRequests:     true,
	http.StatusInternalServerError: true,
	http.StatusBadGateway:          true,
	http.StatusServiceUnavailable:  true,
	http.StatusGatewayTimeout:      true,
	529:                            true,
}

// patterns match transient failures reported without a status: stream
// error events, transport errors, gateways relaying an upstream failure.
var patterns = regexp.MustCompile(`(?i)` + `overloaded|server_busy|servers are currently busy` +
	`|currently experiencing high demand|model is at capacity` +
	`|rate.?limit|too many requests|throttl|resource.?exhausted` + // gRPC's code, Gemini's status
	`|\b(?:429|500|502|503|504|520|524|529)\b` +
	`|service.?(?:is.?)?(?:temporarily.?)?unavailable|server.?error|internal.?(?:server|error)` +
	`|model(?:streamerror|timeout|notready)` + // Bedrock exceptions
	`|provider.?returned.?(?:an.?)?error|upstream.?(?:request.?failed|connect)|upstream_stream_read_error` +
	`|unable to forward upstream|stream was interrupted|stream disconnected before completion` +
	`|network.?error|connection.?(?:error|refused|reset|lost|closed)|broken pipe|unexpected eof` +
	`|goaway|no such host|timed? ?out|timeout` +
	`|you can retry your request|try your request again|please retry your request`)

// permanent matches limits that waiting seconds does not lift (quota,
// billing) and authentication failures, which may share words with the
// patterns, such as OpenAI's 429 insufficient_quota.
var permanent = regexp.MustCompile(`(?i)` + `insufficient_quota|quota.?exceeded|usage.?limit` +
	`|out of budget|billing|credit balance|available balance` +
	`|authenticat|unauthorized|permission|invalid.?api.?key`)

// Is reports whether an API error with HTTP status (0 if unknown) and
// message is transient. Other 4xx statuses are not: the request is at fault.
func Is(status int, msg string) bool {
	switch {
	case permanent.MatchString(msg):
		return false
	case statuses[status]:
		return true
	case status >= 400 && status < 500:
		return false
	}
	return patterns.MatchString(msg)
}

// Wrap returns err marked with ai.ErrTransient when status and msg report
// a transient failure (see Is), and err unchanged otherwise. A context
// overflow stays one, and the caller's cancellation is never transient.
func Wrap(err error, status int, msg string) error {
	isOverflow := errors.Is(err, ai.ErrContextOverflow)
	isCallerDone := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	if isOverflow || isCallerDone || !Is(status, msg) {
		return err
	}
	return fmt.Errorf("%w: %w", ai.ErrTransient, err)
}

// RetryAfter returns how long the reply with header h asks to wait before
// the request is sent again: retry-after-ms (OpenAI, Anthropic) before
// Retry-After, in seconds or as an HTTP date. It returns 0 when h asks for
// nothing readable or for a time already past.
func RetryAfter(h http.Header) time.Duration { return retryAfter(h, time.Now()) }

func retryAfter(h http.Header, now time.Time) time.Duration {
	if d, ok := parseUnits(h.Get("Retry-After-Ms"), time.Millisecond); ok {
		return d
	}
	v := h.Get("Retry-After")
	if d, ok := parseUnits(v, time.Second); ok {
		return d
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(t.Sub(now), 0)
	}
	return 0
}

// parseUnits reads v, a non-negative number of units.
func parseUnits(v string, unit time.Duration) (time.Duration, bool) {
	n, err := strconv.ParseFloat(v, 64)
	isNonNegative := !math.IsNaN(n) && n >= 0
	if err != nil || !isNonNegative {
		return 0, false
	}
	if n*float64(unit) >= math.MaxInt64 {
		return math.MaxInt64, true // an excessive delay, not a missing header
	}
	return time.Duration(n * float64(unit)), true
}
