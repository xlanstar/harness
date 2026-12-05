package retry_test

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"reflect"
	"testing"
	"time"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/retry"
)

// reply is one scripted call: chunks, then err if set.
type reply struct {
	chunks []ai.Chunk
	err    error
}

// fake answers each call with the next reply, the last one repeated.
type fake struct {
	replies []reply
	calls   int
}

func (*fake) Info() ai.ModelInfo { return ai.ModelInfo{Provider: "p", ID: "m", ContextWindow: 1000} }

func (f *fake) Stream(context.Context, ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	r := f.replies[min(f.calls, len(f.replies)-1)]
	f.calls++
	return func(yield func(ai.Chunk, error) bool) {
		for _, c := range r.chunks {
			if !yield(c, nil) {
				return
			}
		}
		if r.err != nil {
			yield(ai.Chunk{}, r.err)
		}
	}
}

var (
	meta         = ai.Chunk{Provider: "p", Model: "stale"}
	text         = ai.Chunk{Index: 0, Type: ai.PartText, Text: "hi"}
	final        = ai.Chunk{StopReason: ai.StopEnd, Provider: "p", Model: "m-1"}
	errTransient = fmt.Errorf("%w: 529 overloaded", ai.ErrTransient)
)

// fast retries without noticeable waits.
var fast = retry.Policy{BaseDelay: time.Millisecond}

// drain returns the chunks and the error a stream passes on.
func drain(seq iter.Seq2[ai.Chunk, error]) ([]ai.Chunk, error) {
	var out []ai.Chunk
	for c, err := range seq {
		if err != nil {
			return out, err
		}
		out = append(out, c)
	}
	return out, nil
}

func TestRetriesBeforeContent(t *testing.T) {
	f := &fake{replies: []reply{
		{chunks: []ai.Chunk{meta}, err: errTransient},
		{}, // ends with nothing: ai.ErrIncomplete
		{chunks: []ai.Chunk{meta, text, final}},
	}}
	type retried struct {
		n   int
		err error
	}
	var got []retried
	p := fast
	p.OnRetry = func(_ context.Context, n int, d time.Duration, err error) {
		if d <= 0 || d > 2*time.Millisecond {
			t.Errorf("retry %d: delay %v", n, d)
		}
		got = append(got, retried{n: n, err: err})
	}
	chunks, err := drain(retry.Wrap(f, p).Stream(context.Background(), ai.ChatRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	// The metadata of the failed attempt is dropped; the last one's is kept.
	if want := []ai.Chunk{meta, text, final}; !reflect.DeepEqual(chunks, want) {
		t.Fatalf("chunks = %+v, want %+v", chunks, want)
	}
	if f.calls != 3 || len(got) != 2 || got[0].n != 1 || !errors.Is(got[0].err, ai.ErrTransient) ||
		got[1].n != 2 || !errors.Is(got[1].err, ai.ErrIncomplete) {
		t.Fatalf("calls = %d, retries = %+v", f.calls, got)
	}
}

func TestDoesNotRetry(t *testing.T) {
	overflow := fmt.Errorf("%w: prompt is too long", ai.ErrContextOverflow)
	always := func(error) bool { return true }
	for _, tc := range []struct {
		name      string
		reply     reply
		retryable func(error) bool
		want      []ai.Chunk
	}{
		{
			name:  "after content",
			reply: reply{chunks: []ai.Chunk{meta, text}, err: errTransient},
			want:  []ai.Chunk{meta, text},
		},
		{
			name:      "overflow",
			reply:     reply{chunks: []ai.Chunk{meta}, err: overflow},
			retryable: always,
			want:      []ai.Chunk{meta},
		},
		{name: "permanent", reply: reply{err: errors.New("401 unauthorized")}},
		{name: "not retryable", reply: reply{err: errTransient}, retryable: func(error) bool { return false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fake{replies: []reply{tc.reply, {chunks: []ai.Chunk{text, final}}}}
			p := fast
			p.Retryable = tc.retryable
			p.OnRetry = func(context.Context, int, time.Duration, error) { t.Error("OnRetry called") }
			chunks, err := drain(retry.Wrap(f, p).Stream(context.Background(), ai.ChatRequest{}))
			if !errors.Is(err, tc.reply.err) || f.calls != 1 || !reflect.DeepEqual(chunks, tc.want) {
				t.Fatalf("chunks = %+v, err = %v, calls = %d", chunks, err, f.calls)
			}
		})
	}
}

func TestGivesUpAfterMaxRetries(t *testing.T) {
	f := &fake{replies: []reply{{err: errTransient}}}
	p := fast
	p.MaxRetries = 2
	_, err := drain(retry.Wrap(f, p).Stream(context.Background(), ai.ChatRequest{}))
	if !errors.Is(err, ai.ErrTransient) || f.calls != 3 {
		t.Fatalf("err = %v, calls = %d", err, f.calls)
	}
}

// rateLimited is a transient failure whose service asks to wait d.
func rateLimited(d time.Duration) error {
	return fmt.Errorf("%w: %w", ai.ErrTransient, &ai.APIError{Provider: "p", Status: 429, RetryAfter: d})
}

func TestWaitsRetryAfter(t *testing.T) {
	f := &fake{replies: []reply{{err: rateLimited(20 * time.Millisecond)}, {chunks: []ai.Chunk{text, final}}}}
	var delays []time.Duration
	p := fast
	p.OnRetry = func(_ context.Context, _ int, d time.Duration, _ error) { delays = append(delays, d) }
	start := time.Now()
	_, err := drain(retry.Wrap(f, p).Stream(context.Background(), ai.ChatRequest{}))
	if err != nil || f.calls != 2 || !reflect.DeepEqual(delays, []time.Duration{20 * time.Millisecond}) {
		t.Fatalf("err = %v, calls = %d, delays = %v", err, f.calls, delays)
	}
	if waited := time.Since(start); waited < 20*time.Millisecond {
		t.Errorf("waited %v, want at least the Retry-After", waited)
	}
}

// A shorter Retry-After than the backoff does not cut it.
func TestRetryAfterShorterThanBackoff(t *testing.T) {
	f := &fake{replies: []reply{{err: rateLimited(time.Nanosecond)}, {chunks: []ai.Chunk{text, final}}}}
	var delay time.Duration
	p := retry.Policy{BaseDelay: 10 * time.Millisecond}
	p.OnRetry = func(_ context.Context, _ int, d time.Duration, _ error) { delay = d }
	if _, err := drain(retry.Wrap(f, p).Stream(context.Background(), ai.ChatRequest{})); err != nil {
		t.Fatal(err)
	}
	if delay < 5*time.Millisecond {
		t.Errorf("delay = %v, want the backoff", delay)
	}
}

// A Retry-After past MaxDelay gives up at once, for a fallback to switch.
func TestGivesUpWhenRetryAfterExceedsMaxDelay(t *testing.T) {
	errLong := rateLimited(time.Hour)
	f := &fake{replies: []reply{{err: errLong}, {chunks: []ai.Chunk{text, final}}}}
	p := fast
	p.OnRetry = func(context.Context, int, time.Duration, error) { t.Error("OnRetry called") }
	_, err := drain(retry.Wrap(f, p).Stream(context.Background(), ai.ChatRequest{}))
	if !errors.Is(err, errLong) || f.calls != 1 {
		t.Fatalf("err = %v, calls = %d", err, f.calls)
	}
}

func TestNoJitter_fixedSchedule(t *testing.T) {
	want := []time.Duration{time.Millisecond, 2 * time.Millisecond, 4 * time.Millisecond, 4 * time.Millisecond}
	policy := func(delays *[]time.Duration) retry.Policy {
		return retry.Policy{
			MaxRetries: 4,
			BaseDelay:  time.Millisecond,
			MaxDelay:   4 * time.Millisecond,
			Jitter:     retry.NoJitter,
			OnRetry: func(_ context.Context, _ int, d time.Duration, _ error) {
				*delays = append(*delays, d)
			},
		}
	}
	t.Run("chat", func(t *testing.T) {
		var delays []time.Duration
		f := &fake{replies: []reply{{err: errTransient}}}
		_, err := drain(retry.Wrap(f, policy(&delays)).Stream(context.Background(), ai.ChatRequest{}))
		if !errors.Is(err, ai.ErrTransient) || f.calls != 5 || !reflect.DeepEqual(delays, want) {
			t.Fatalf("err = %v, calls = %d, delays = %v, want %v", err, f.calls, delays, want)
		}
	})
	for _, kind := range unaryKinds {
		t.Run(kind.name, func(t *testing.T) {
			var delays []time.Duration
			u := &unary{errs: []error{errTransient}}
			_, err := kind.call(context.Background(), u, policy(&delays))
			if !errors.Is(err, ai.ErrTransient) || u.calls != 5 || !reflect.DeepEqual(delays, want) {
				t.Fatalf("err = %v, calls = %d, delays = %v, want %v", err, u.calls, delays, want)
			}
		})
	}
}

// Jitter gets the backoff capped at MaxDelay; its result is clamped to
// [0, MaxDelay].
func TestPolicy_jitter(t *testing.T) {
	const maxDelay = 4 * time.Millisecond
	for _, tc := range []struct {
		name   string
		jitter func(time.Duration) time.Duration
		want   []time.Duration
	}{
		{
			name:   "applied",
			jitter: func(d time.Duration) time.Duration { return d / 2 },
			want:   []time.Duration{time.Millisecond, 2 * time.Millisecond, 2 * time.Millisecond},
		},
		{
			name:   "negative waits nothing",
			jitter: func(time.Duration) time.Duration { return -time.Hour },
			want:   []time.Duration{0, 0, 0},
		},
		{
			name:   "past max delay waits max delay",
			jitter: func(d time.Duration) time.Duration { return d + 50*time.Millisecond },
			want:   []time.Duration{maxDelay, maxDelay, maxDelay},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var backoffs, delays []time.Duration
			p := retry.Policy{
				BaseDelay: 2 * time.Millisecond,
				MaxDelay:  maxDelay,
				Jitter: func(d time.Duration) time.Duration {
					backoffs = append(backoffs, d)
					return tc.jitter(d)
				},
				OnRetry: func(_ context.Context, _ int, d time.Duration, _ error) { delays = append(delays, d) },
			}
			f := &fake{replies: []reply{{err: errTransient}}}
			if _, err := drain(retry.Wrap(f, p).Stream(context.Background(), ai.ChatRequest{})); !errors.Is(err, ai.ErrTransient) {
				t.Fatal(err)
			}
			if want := []time.Duration{2 * time.Millisecond, maxDelay, maxDelay}; !reflect.DeepEqual(backoffs, want) {
				t.Errorf("backoffs = %v, want %v", backoffs, want)
			}
			if !reflect.DeepEqual(delays, tc.want) {
				t.Errorf("delays = %v, want %v", delays, tc.want)
			}
		})
	}
}

// RetryAfter is compared with the jittered backoff and waited as it is.
func TestPolicy_jitterAndRetryAfter(t *testing.T) {
	half := func(d time.Duration) time.Duration { return d / 2 }
	for _, tc := range []struct {
		name       string
		retryAfter time.Duration
		want       []time.Duration // nil: gives up without a retry
	}{
		{name: "longer than the jittered backoff", retryAfter: 7 * time.Millisecond, want: []time.Duration{7 * time.Millisecond}},
		{name: "shorter than the jittered backoff", retryAfter: 3 * time.Millisecond, want: []time.Duration{5 * time.Millisecond}},
		{name: "past max delay", retryAfter: time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errLimited := rateLimited(tc.retryAfter)
			f := &fake{replies: []reply{{err: errLimited}, {chunks: []ai.Chunk{text, final}}}}
			var delays []time.Duration
			p := retry.Policy{
				BaseDelay: 10 * time.Millisecond,
				MaxDelay:  20 * time.Millisecond,
				Jitter:    half,
				OnRetry:   func(_ context.Context, _ int, d time.Duration, _ error) { delays = append(delays, d) },
			}
			_, err := drain(retry.Wrap(f, p).Stream(context.Background(), ai.ChatRequest{}))
			if tc.want == nil {
				if !errors.Is(err, errLimited) || f.calls != 1 || delays != nil {
					t.Fatalf("err = %v, calls = %d, delays = %v", err, f.calls, delays)
				}
				return
			}
			if err != nil || f.calls != 2 || !reflect.DeepEqual(delays, tc.want) {
				t.Fatalf("err = %v, calls = %d, delays = %v, want %v", err, f.calls, delays, tc.want)
			}
		})
	}
}

func TestHalfJitter(t *testing.T) {
	for range 100 {
		if d := retry.HalfJitter(10 * time.Second); d < 5*time.Second || d > 10*time.Second {
			t.Fatalf("HalfJitter(10s) = %v, want in [5s, 10s]", d)
		}
	}
	for _, d := range []time.Duration{0, -time.Second} {
		if got := retry.HalfJitter(d); got != d {
			t.Errorf("HalfJitter(%v) = %v", d, got)
		}
	}
}

func TestCancelStopsTheWait(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &fake{replies: []reply{{err: errTransient}}}
	p := retry.Policy{BaseDelay: time.Hour, OnRetry: func(context.Context, int, time.Duration, error) { cancel() }}
	start := time.Now()
	_, err := drain(retry.Wrap(f, p).Stream(ctx, ai.ChatRequest{}))
	if !errors.Is(err, context.Canceled) || f.calls != 1 || time.Since(start) > time.Minute {
		t.Fatalf("err = %v, calls = %d", err, f.calls)
	}
}

func TestDoesNotRetryWhenDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := &fake{replies: []reply{{err: errTransient}}}
	_, err := drain(retry.Wrap(f, fast).Stream(ctx, ai.ChatRequest{}))
	if !errors.Is(err, ai.ErrTransient) || f.calls != 1 {
		t.Fatalf("err = %v, calls = %d", err, f.calls)
	}
}

func TestConsumerStops(t *testing.T) {
	f := &fake{replies: []reply{{chunks: []ai.Chunk{text, final}}}}
	for _, err := range retry.Wrap(f, fast).Stream(context.Background(), ai.ChatRequest{}) {
		if err != nil {
			t.Fatal(err)
		}
		break
	}
	if f.calls != 1 {
		t.Fatalf("calls = %d", f.calls)
	}
}

func TestWrap_info(t *testing.T) {
	f := &fake{}
	if got := retry.Wrap(f, retry.Policy{}).Info(); got != f.Info() {
		t.Fatalf("Info = %+v", got)
	}
}

// unary fails each call with the next error, the last one repeated. Its
// result reports the attempt in Usage.Input, to tell results apart.
type unary struct {
	errs  []error
	calls int
}

func (*unary) Info() ai.ModelInfo { return ai.ModelInfo{Provider: "p", ID: "u"} }

func (u *unary) answer() (ai.Usage, error) {
	err := u.errs[min(u.calls, len(u.errs)-1)]
	u.calls++
	return ai.Usage{Input: u.calls}, err
}

func (u *unary) Classify(context.Context, ai.ClassifierRequest) (ai.ClassifierResult, error) {
	usage, err := u.answer()
	return ai.ClassifierResult{Usage: usage}, err
}

func (u *unary) Generate(context.Context, ai.ImageRequest) (ai.ImageResult, error) {
	usage, err := u.answer()
	return ai.ImageResult{Usage: usage}, err
}

func (u *unary) Embed(context.Context, ai.EmbeddingRequest) (ai.EmbeddingResult, error) {
	usage, err := u.answer()
	return ai.EmbeddingResult{Usage: usage}, err
}

// unaryKinds call u through the wrapper of each unary model kind.
var unaryKinds = []struct {
	name string
	call func(ctx context.Context, u *unary, p retry.Policy) (ai.Usage, error)
}{
	{name: "classifier", call: func(ctx context.Context, u *unary, p retry.Policy) (ai.Usage, error) {
		res, err := retry.WrapClassifier(u, p).Classify(ctx, ai.ClassifierRequest{})
		return res.Usage, err
	}},
	{name: "image", call: func(ctx context.Context, u *unary, p retry.Policy) (ai.Usage, error) {
		res, err := retry.WrapImage(u, p).Generate(ctx, ai.ImageRequest{})
		return res.Usage, err
	}},
	{name: "embedding", call: func(ctx context.Context, u *unary, p retry.Policy) (ai.Usage, error) {
		res, err := retry.WrapEmbedding(u, p).Embed(ctx, ai.EmbeddingRequest{})
		return res.Usage, err
	}},
}

func TestUnaryRetries(t *testing.T) {
	for _, kind := range unaryKinds {
		t.Run(kind.name, func(t *testing.T) {
			// Any failure may be repeated, as the policy says.
			u := &unary{errs: []error{errTransient, errors.New("500 internal"), nil}}
			var retries []int
			p := fast
			p.Retryable = func(error) bool { return true }
			p.OnRetry = func(_ context.Context, n int, d time.Duration, _ error) {
				if d <= 0 || d > 2*time.Millisecond {
					t.Errorf("retry %d: delay %v", n, d)
				}
				retries = append(retries, n)
			}
			usage, err := kind.call(context.Background(), u, p)
			if err != nil || u.calls != 3 || usage.Input != 3 || !reflect.DeepEqual(retries, []int{1, 2}) {
				t.Fatalf("err = %v, calls = %d, usage = %+v, retries = %v", err, u.calls, usage, retries)
			}
		})
	}
}

func TestUnaryDoesNotRetry(t *testing.T) {
	overflow := fmt.Errorf("%w: prompt is too long", ai.ErrContextOverflow)
	always := func(error) bool { return true }
	done, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name      string
		ctx       context.Context
		err       error
		retryable func(error) bool
	}{
		{name: "overflow", ctx: context.Background(), err: overflow, retryable: always},
		{name: "permanent", ctx: context.Background(), err: errors.New("401 unauthorized")},
		{
			name:      "not retryable",
			ctx:       context.Background(),
			err:       errTransient,
			retryable: func(error) bool { return false },
		},
		{name: "ctx done", ctx: done, err: errTransient, retryable: always},
	} {
		for _, kind := range unaryKinds {
			t.Run(tc.name+"/"+kind.name, func(t *testing.T) {
				u := &unary{errs: []error{tc.err, nil}}
				p := fast
				p.Retryable = tc.retryable
				p.OnRetry = func(context.Context, int, time.Duration, error) { t.Error("OnRetry called") }
				usage, err := kind.call(tc.ctx, u, p)
				if !errors.Is(err, tc.err) || u.calls != 1 || usage.Input != 1 {
					t.Fatalf("err = %v, calls = %d, usage = %+v", err, u.calls, usage)
				}
			})
		}
	}
}

func TestUnaryGivesUpAfterMaxRetries(t *testing.T) {
	for _, kind := range unaryKinds {
		t.Run(kind.name, func(t *testing.T) {
			u := &unary{errs: []error{errTransient}}
			p := fast
			p.MaxRetries = 2
			usage, err := kind.call(context.Background(), u, p)
			// The result is the last attempt's: a billed failure reports its Usage.
			if !errors.Is(err, ai.ErrTransient) || u.calls != 3 || usage.Input != 3 {
				t.Fatalf("err = %v, calls = %d, usage = %+v", err, u.calls, usage)
			}
		})
	}
}

func TestUnaryRetryAfter(t *testing.T) {
	for _, kind := range unaryKinds {
		t.Run(kind.name, func(t *testing.T) {
			u := &unary{errs: []error{rateLimited(20 * time.Millisecond), nil}}
			var delays []time.Duration
			p := fast
			p.OnRetry = func(_ context.Context, _ int, d time.Duration, _ error) { delays = append(delays, d) }
			if _, err := kind.call(context.Background(), u, p); err != nil || u.calls != 2 {
				t.Fatalf("err = %v, calls = %d", err, u.calls)
			}
			if !reflect.DeepEqual(delays, []time.Duration{20 * time.Millisecond}) {
				t.Errorf("delays = %v, want the Retry-After", delays)
			}

			errLong := rateLimited(time.Hour)
			u = &unary{errs: []error{errLong, nil}}
			usage, err := kind.call(context.Background(), u, fast)
			if !errors.Is(err, errLong) || u.calls != 1 || usage.Input != 1 {
				t.Fatalf("past MaxDelay: err = %v, calls = %d, usage = %+v", err, u.calls, usage)
			}
		})
	}
}

func TestUnaryCancelStopsTheWait(t *testing.T) {
	for _, kind := range unaryKinds {
		t.Run(kind.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			u := &unary{errs: []error{errTransient}}
			p := retry.Policy{BaseDelay: time.Hour, OnRetry: func(context.Context, int, time.Duration, error) { cancel() }}
			start := time.Now()
			usage, err := kind.call(ctx, u, p)
			if !errors.Is(err, context.Canceled) || u.calls != 1 || usage.Input != 1 || time.Since(start) > time.Minute {
				t.Fatalf("err = %v, calls = %d, usage = %+v", err, u.calls, usage)
			}
		})
	}
}

func TestUnaryInfo(t *testing.T) {
	u := &unary{}
	if got := retry.WrapClassifier(u, retry.Policy{}).Info(); got != u.Info() {
		t.Fatalf("classifier: Info = %+v", got)
	}
	if got := retry.WrapImage(u, retry.Policy{}).Info(); got != u.Info() {
		t.Fatalf("image: Info = %+v", got)
	}
}
