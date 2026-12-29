// Package retry repeats model calls that fail.
//
// A chat call (Wrap) is repeated only while the consumer has seen nothing
// of it: once a chunk with content is passed on, the kernel's Accumulator
// and the UI already show it, so a later error is returned as it is. Chunks
// without content that came before the error are dropped with the failed
// attempt.
//
// A classifier, image or embedding call (WrapClassifier, WrapImage,
// WrapEmbedding) fails as a whole, before any reply, so it is repeated as a
// whole. That is not free: an image call that timed out may already have
// been generated and billed, so a retry can pay twice, and a Classify call
// repeats all its questions.
//
// Nothing below repeats a call: the adapters of ai/api turn the retries of
// their SDKs off, so one call is one attempt, and its RetryAfter and usage
// are that attempt's. Whether and when to repeat it is decided here only,
// alike for every provider, not by each SDK's own defaults.
//
// A failure that is an ai.APIError with a RetryAfter waits at least that
// long, the service's own word on when it will take the request again.
// When it asks for more than MaxDelay, the call gives up at once and
// returns the error: a caller that cannot wait that long had better switch
// models (ai/fallback) or report the failure than hold the request.
//
// A retry reuses the caller's ctx, so agent.StepFrom(ctx).StepID, the
// call's idempotency key, is the same for every attempt.
package retry

import (
	"context"
	"errors"
	"iter"
	"math/rand/v2"
	"time"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/internal/attempt"
)

// Defaults, from pi.
const (
	DefaultMaxRetries = 3
	DefaultBaseDelay  = 2 * time.Second
	DefaultMaxDelay   = 60 * time.Second
)

// Policy says which failures are repeated, how often and how long to wait.
// The zero value is ready to use.
type Policy struct {
	// MaxRetries is how many times a call is repeated (default 3).
	MaxRetries int
	// BaseDelay is the wait before the first retry, doubled for each next
	// one (default 2s); MaxDelay caps it (default 60s). Jitter then turns
	// this backoff into the wait. A failure whose ai.APIError asks for a
	// longer wait than that (RetryAfter) waits RetryAfter as it is, or,
	// past MaxDelay, is not repeated.
	BaseDelay, MaxDelay time.Duration
	// Jitter maps the backoff, already capped at MaxDelay, to the wait.
	// Nil means HalfJitter; NoJitter keeps a fixed schedule. A result
	// outside [0, MaxDelay] is clamped to it, so no wait exceeds
	// MaxDelay. Jitter never sees RetryAfter. One wrapped model may run
	// calls at once, so Jitter must be safe for concurrent use.
	Jitter func(backoff time.Duration) time.Duration
	// Retryable reports whether a call that failed with err (for a chat
	// call, before the reply started) may succeed if repeated. Nil means
	// IsTransient. A context overflow is never repeated, whatever Retryable
	// says: the kernel compacts instead.
	Retryable func(err error) bool
	// OnRetry, if set, is called before the wait for retry n (from 1), for
	// logs and UIs.
	OnRetry func(ctx context.Context, n int, delay time.Duration, err error)
}

// HalfJitter returns backoff less a random part of up to half, so that
// clients that failed together do not retry together. It is the default
// Jitter.
func HalfJitter(backoff time.Duration) time.Duration {
	if backoff <= 0 {
		return backoff
	}
	return backoff - rand.N(backoff/2+1) //nolint:gosec // G404: jitter, not a secret
}

// NoJitter returns backoff unchanged, for a fixed, reproducible schedule.
func NoJitter(backoff time.Duration) time.Duration { return backoff }

// IsTransient reports whether err is ai.ErrTransient or ai.ErrIncomplete.
// A stream that ends before anything was sent is a dropped connection.
func IsTransient(err error) bool {
	return errors.Is(err, ai.ErrTransient) || errors.Is(err, ai.ErrIncomplete)
}

// Wrap returns m with its calls repeated under p. Info is m's.
func Wrap(m ai.ChatModel, p Policy) ai.ChatModel { return &model{next: m, policy: p} }

type model struct {
	next   ai.ChatModel
	policy Policy
}

func (m *model) Info() ai.ModelInfo { return m.next.Info() }

func (m *model) Stream(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		for n := 1; ; n++ {
			res := attempt.Run(m.next.Stream(ctx, req), yield)
			if res.Stopped || res.Err == nil {
				return
			}
			canRetry := !res.Sent && n <= m.policy.maxRetries() && ctx.Err() == nil
			if !canRetry || !m.policy.retryable(res.Err) {
				res.Fail(yield)
				return
			}
			delay, ok := m.policy.wait(n, res.Err)
			if !ok {
				res.Fail(yield)
				return
			}
			if m.policy.OnRetry != nil {
				m.policy.OnRetry(ctx, n, delay, res.Err)
			}
			if err := sleep(ctx, delay); err != nil {
				yield(ai.Chunk{}, err)
				return
			}
		}
	}
}

// WrapClassifier returns m with its calls repeated under p. Info is m's.
// When it gives up, the result and error are the last attempt's.
func WrapClassifier(m ai.ClassifierModel, p Policy) ai.ClassifierModel {
	return &classifierModel{next: m, policy: p}
}

type classifierModel struct {
	next   ai.ClassifierModel
	policy Policy
}

func (m *classifierModel) Info() ai.ModelInfo { return m.next.Info() }

func (m *classifierModel) Classify(ctx context.Context, req ai.ClassifierRequest) (ai.ClassifierResult, error) {
	return call(ctx, m.policy, func() (ai.ClassifierResult, error) { return m.next.Classify(ctx, req) })
}

// WrapImage returns m with its calls repeated under p. Info is m's. When it
// gives up, the result and error are the last attempt's.
func WrapImage(m ai.ImageModel, p Policy) ai.ImageModel { return &imageModel{next: m, policy: p} }

type imageModel struct {
	next   ai.ImageModel
	policy Policy
}

func (m *imageModel) Info() ai.ModelInfo { return m.next.Info() }

func (m *imageModel) Generate(ctx context.Context, req ai.ImageRequest) (ai.ImageResult, error) {
	return call(ctx, m.policy, func() (ai.ImageResult, error) { return m.next.Generate(ctx, req) })
}

// WrapEmbedding returns m with its calls repeated under p. Info is m's.
// When it gives up, the result and error are the last attempt's.
func WrapEmbedding(m ai.EmbeddingModel, p Policy) ai.EmbeddingModel {
	return &embeddingModel{next: m, policy: p}
}

type embeddingModel struct {
	next   ai.EmbeddingModel
	policy Policy
}

func (m *embeddingModel) Info() ai.ModelInfo { return m.next.Info() }

func (m *embeddingModel) Embed(ctx context.Context, req ai.EmbeddingRequest) (ai.EmbeddingResult, error) {
	return call(ctx, m.policy, func() (ai.EmbeddingResult, error) { return m.next.Embed(ctx, req) })
}

// call makes a unary call under p. The last attempt's result is returned
// with its error, even when ctx cuts the wait, because a billed failure
// reports its Usage there.
func call[T any](ctx context.Context, p Policy, f func() (T, error)) (T, error) {
	for n := 1; ; n++ {
		res, err := f()
		if err == nil {
			return res, nil
		}
		canRetry := n <= p.maxRetries() && ctx.Err() == nil
		if !canRetry || !p.retryable(err) {
			return res, err
		}
		delay, ok := p.wait(n, err)
		if !ok {
			return res, err
		}
		if p.OnRetry != nil {
			p.OnRetry(ctx, n, delay, err)
		}
		if err := sleep(ctx, delay); err != nil {
			return res, err
		}
	}
}

func (p Policy) maxRetries() int {
	if p.MaxRetries > 0 {
		return p.MaxRetries
	}
	return DefaultMaxRetries
}

func (p Policy) retryable(err error) bool {
	if errors.Is(err, ai.ErrContextOverflow) {
		return false
	}
	if p.Retryable != nil {
		return p.Retryable(err)
	}
	return IsTransient(err)
}

// wait returns the wait before retry n after err: the jittered backoff
// (delay), or the RetryAfter of err's ai.APIError when longer. It reports
// false when the service asked for more than MaxDelay.
func (p Policy) wait(n int, err error) (time.Duration, bool) {
	d := p.delay(n)
	apiErr, ok := errors.AsType[*ai.APIError](err)
	if !ok || apiErr.RetryAfter <= d {
		return d, true
	}
	if apiErr.RetryAfter > p.maxDelay() {
		return 0, false
	}
	return apiErr.RetryAfter, true
}

func (p Policy) maxDelay() time.Duration {
	if p.MaxDelay > 0 {
		return p.MaxDelay
	}
	return DefaultMaxDelay
}

// delay returns the wait before retry n: BaseDelay·2ⁿ⁻¹ up to MaxDelay,
// through Jitter.
func (p Policy) delay(n int) time.Duration {
	jitter := p.Jitter
	if jitter == nil {
		jitter = HalfJitter
	}
	return min(max(jitter(p.backoff(n)), 0), p.maxDelay())
}

func (p Policy) backoff(n int) time.Duration {
	limit := p.maxDelay()
	d := p.BaseDelay
	if d <= 0 {
		d = DefaultBaseDelay
	}
	for range n - 1 {
		if d >= limit/2 {
			d = limit
			break
		}
		d *= 2
	}
	return min(d, limit)
}

// sleep waits d, or returns the reason ctx ended first.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}
