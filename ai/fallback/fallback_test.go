package fallback_test

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"reflect"
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/fallback"
)

// fake answers every call with chunks, then err if set, and records the
// requests.
type fake struct {
	info   ai.ModelInfo
	chunks []ai.Chunk
	err    error
	reqs   []ai.ChatRequest
}

func (f *fake) Info() ai.ModelInfo { return f.info }

func (f *fake) Stream(_ context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	f.reqs = append(f.reqs, req)
	return func(yield func(ai.Chunk, error) bool) {
		for _, c := range f.chunks {
			if !yield(c, nil) {
				return
			}
		}
		if f.err != nil {
			yield(ai.Chunk{}, f.err)
		}
	}
}

var (
	errTransient = fmt.Errorf("%w: 503", ai.ErrTransient)
	text         = ai.Chunk{Index: 0, Type: ai.PartText, Text: "hi"}
)

// answering returns a model of provider that answers "hi".
func answering(provider, id string) *fake {
	return &fake{
		info:   ai.ModelInfo{Provider: provider, ID: id},
		chunks: []ai.Chunk{text, {StopReason: ai.StopEnd, Provider: provider, Model: id + "-2026"}},
	}
}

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

func TestSwitchesBeforeContent(t *testing.T) {
	a := &fake{info: ai.ModelInfo{Provider: "pa", ID: "a"}, chunks: []ai.Chunk{{Provider: "pa"}}, err: errTransient}
	b := &fake{info: ai.ModelInfo{Provider: "pb", ID: "b"}} // ends with nothing: ai.ErrIncomplete
	c := answering("pc", "c")
	var from []string
	m := fallback.New(a, b, c)
	m.ShouldSwitch = func(info ai.ModelInfo, err error) bool {
		isRetryable := errors.Is(err, ai.ErrTransient) || errors.Is(err, ai.ErrIncomplete)
		from = append(from, fmt.Sprintf("%s: %v", info.ID, isRetryable))
		return true
	}
	history := []ai.Message{
		ai.UserText("q"),
		{Role: ai.RoleAssistant, Provider: "pc", Content: []ai.Part{
			{Type: ai.PartThinking, Text: "hm", Signature: "sig"}, ai.TextPart("a"),
		}},
		ai.UserText("again"),
	}
	msg, err := ai.Collect(m.Stream(context.Background(), ai.ChatRequest{Model: "auto", Messages: history}))
	if err != nil {
		t.Fatal(err)
	}
	// The final chunk reports the model that answered; a's metadata is gone.
	if msg.Text() != "hi" || msg.Provider != "pc" || msg.Model != "c-2026" {
		t.Fatalf("message = %+v", msg)
	}
	if want := []string{"a: true", "b: true"}; !reflect.DeepEqual(from, want) {
		t.Fatalf("ShouldSwitch = %q", from)
	}
	for _, tc := range []struct {
		m           *fake
		hasThinking bool
	}{{m: a}, {m: b}, {m: c, hasThinking: true}} {
		if len(tc.m.reqs) != 1 {
			t.Fatalf("%s: %d calls", tc.m.info.ID, len(tc.m.reqs))
		}
		req := tc.m.reqs[0]
		if req.Model != tc.m.info.ID {
			t.Errorf("%s: req.Model = %q", tc.m.info.ID, req.Model)
		}
		// Thinking is replayed only to the provider that wrote it.
		if got := req.Messages[1].Content[0].Type == ai.PartThinking; got != tc.hasThinking {
			t.Errorf("%s: thinking kept = %v", tc.m.info.ID, got)
		}
	}
	if len(history[1].Content) != 2 {
		t.Fatal("the caller's history was modified")
	}
}

func TestDoesNotSwitch(t *testing.T) {
	overflow := fmt.Errorf("%w: too long", ai.ErrContextOverflow)
	done, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name         string
		ctx          context.Context
		a            *fake
		shouldSwitch func(ai.ModelInfo, error) bool
		want         []ai.Chunk
	}{
		{
			name: "after content",
			ctx:  context.Background(),
			a:    &fake{chunks: []ai.Chunk{text}, err: errTransient},
			want: []ai.Chunk{text},
		},
		{name: "overflow", ctx: context.Background(), a: &fake{err: overflow}},
		{name: "ctx done", ctx: done, a: &fake{err: errTransient}},
		{
			name:         "switch declined",
			ctx:          context.Background(),
			a:            &fake{chunks: []ai.Chunk{{Provider: "pa"}}, err: errTransient},
			shouldSwitch: func(ai.ModelInfo, error) bool { return false },
			want:         []ai.Chunk{{Provider: "pa"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := answering("pb", "b")
			m := &fallback.Model{Models: []ai.ChatModel{tc.a, b}, ShouldSwitch: tc.shouldSwitch}
			chunks, err := drain(m.Stream(tc.ctx, ai.ChatRequest{}))
			if !errors.Is(err, tc.a.err) || len(b.reqs) != 0 || !reflect.DeepEqual(chunks, tc.want) {
				t.Fatalf("chunks = %+v, err = %v, b called %d times", chunks, err, len(b.reqs))
			}
		})
	}
}

func TestLastError(t *testing.T) {
	last := errors.New("401 unauthorized")
	m := fallback.New(&fake{err: errTransient}, &fake{err: last})
	m.ShouldSwitch = func(ai.ModelInfo, error) bool { return true }
	if _, err := drain(m.Stream(context.Background(), ai.ChatRequest{})); !errors.Is(err, last) {
		t.Fatalf("err = %v", err)
	}
	if _, err := drain(fallback.New().Stream(context.Background(), ai.ChatRequest{})); err == nil {
		t.Fatal("no models: no error")
	}
}

func TestConsumerStops(t *testing.T) {
	a, b := answering("pa", "a"), answering("pb", "b")
	for _, err := range fallback.New(a, b).Stream(context.Background(), ai.ChatRequest{}) {
		if err != nil {
			t.Fatal(err)
		}
		break
	}
	if len(a.reqs) != 1 || len(b.reqs) != 0 {
		t.Fatalf("calls: a %d, b %d", len(a.reqs), len(b.reqs))
	}
}

func TestModel_Info(t *testing.T) {
	a := &fake{info: ai.ModelInfo{
		Provider: "p", ID: "a", ContextWindow: 200_000, MaxOutput: 0,
		Thinking: true, Images: true, Documents: true, Tools: true,
		Pricing: ai.Pricing{Input: 3, Output: 15},
	}}
	b := &fake{info: ai.ModelInfo{
		Provider: "p", ID: "b", ContextWindow: 128_000, MaxOutput: 16_000,
		Thinking: false, Images: true, Tools: true,
		Pricing: ai.Pricing{Input: 5, Output: 10, CacheRead: 0.5},
	}}
	want := ai.ModelInfo{
		Provider: "p", ID: "a", ContextWindow: 128_000, MaxOutput: 16_000,
		Images: true, Tools: true,
		Pricing: ai.Pricing{Input: 5, Output: 15, CacheRead: 0.5},
	}
	if got := fallback.New(a, b).Info(); got != want {
		t.Fatalf("Info = %+v, want %+v", got, want)
	}
	b.info.Provider = "q"
	want.Provider = ""
	if got := fallback.New(a, b).Info(); got != want {
		t.Fatalf("mixed providers: Info = %+v, want %+v", got, want)
	}
	if got := fallback.New(a).Info(); got != a.info {
		t.Fatalf("one model: Info = %+v", got)
	}
	if got := fallback.New().Info(); got != (ai.ModelInfo{}) {
		t.Fatalf("no models: Info = %+v", got)
	}
}

func TestModel_Info_pricing(t *testing.T) {
	tests := []struct {
		name     string
		a, b     ai.Pricing
		expected ai.Pricing
	}{
		{
			name:     "long writes at the higher long price",
			a:        ai.Pricing{CacheWrite: 1.25, CacheWriteLong: 2},
			b:        ai.Pricing{CacheWrite: 3},
			expected: ai.Pricing{CacheWrite: 3, CacheWriteLong: 3},
		},
		{
			name: "long context of one model",
			a:    ai.Pricing{Input: 3, LongContext: &ai.Pricing{Input: 6}, LongContextThreshold: 200_000},
			b:    ai.Pricing{Input: 4},
			expected: ai.Pricing{
				Input: 4, LongContext: &ai.Pricing{Input: 6}, LongContextThreshold: 200_000,
			},
		},
		{
			name: "long context of both from the lower threshold",
			a: ai.Pricing{
				Input: 3, Output: 15, LongContext: &ai.Pricing{Input: 6, Output: 22.5}, LongContextThreshold: 200_000,
			},
			b: ai.Pricing{
				Input: 2, Output: 10, LongContext: &ai.Pricing{Input: 4, Output: 30}, LongContextThreshold: 272_000,
			},
			expected: ai.Pricing{
				Input: 3, Output: 15, LongContext: &ai.Pricing{Input: 6, Output: 30}, LongContextThreshold: 200_000,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &fake{info: ai.ModelInfo{ID: "a", Pricing: tt.a}}
			b := &fake{info: ai.ModelInfo{ID: "b", Pricing: tt.b}}
			got := fallback.New(a, b).Info().Pricing
			if !reflect.DeepEqual(got, tt.expected) {
				t.Errorf(
					"Pricing = %+v (long context %+v), want %+v (long context %+v)",
					got,
					got.LongContext,
					tt.expected,
					tt.expected.LongContext,
				)
			}
		})
	}
}

// unary answers every call with err if set, else a result from its model,
// and records the requested models. It is both a classifier and an image
// model.
type unary struct {
	info   ai.ModelInfo
	err    error
	models []string
}

func (u *unary) Info() ai.ModelInfo { return u.info }

func (u *unary) Classify(_ context.Context, req ai.ClassifierRequest) (ai.ClassifierResult, error) {
	u.models = append(u.models, req.Model)
	return ai.ClassifierResult{Usage: ai.Usage{Input: 1}, Provider: u.info.Provider, Model: u.info.ID}, u.err
}

func (u *unary) Generate(_ context.Context, req ai.ImageRequest) (ai.ImageResult, error) {
	u.models = append(u.models, req.Model)
	return ai.ImageResult{Usage: ai.Usage{Input: 1}, Provider: u.info.Provider, Model: u.info.ID}, u.err
}

func (u *unary) Embed(_ context.Context, req ai.EmbeddingRequest) (ai.EmbeddingResult, error) {
	u.models = append(u.models, req.Model)
	return ai.EmbeddingResult{Usage: ai.Usage{Input: 1}, Provider: u.info.Provider, Model: u.info.ID}, u.err
}

// unaryResult is what the tests compare of a classifier or image result.
type unaryResult struct {
	provider, model string
	usage           ai.Usage
}

type shouldSwitchFunc = func(ai.ModelInfo, error) bool

// unaryKinds call models through the fallback of each unary model kind.
var unaryKinds = []struct {
	name string
	info func(models []*unary) ai.ModelInfo
	call func(ctx context.Context, models []*unary, shouldSwitch shouldSwitchFunc, model string) (unaryResult, error)
}{
	{
		name: "classifier",
		info: func(models []*unary) ai.ModelInfo {
			return fallback.NewClassifierModel(asModels[ai.ClassifierModel](models)...).Info()
		},
		call: func(ctx context.Context, models []*unary, shouldSwitch shouldSwitchFunc, model string) (unaryResult, error) {
			m := &fallback.ClassifierModel{Models: asModels[ai.ClassifierModel](models), ShouldSwitch: shouldSwitch}
			res, err := m.Classify(ctx, ai.ClassifierRequest{Model: model})
			return unaryResult{provider: res.Provider, model: res.Model, usage: res.Usage}, err
		},
	},
	{
		name: "image",
		info: func(models []*unary) ai.ModelInfo {
			return fallback.NewImageModel(asModels[ai.ImageModel](models)...).Info()
		},
		call: func(ctx context.Context, models []*unary, shouldSwitch shouldSwitchFunc, model string) (unaryResult, error) {
			m := &fallback.ImageModel{Models: asModels[ai.ImageModel](models), ShouldSwitch: shouldSwitch}
			res, err := m.Generate(ctx, ai.ImageRequest{Model: model})
			return unaryResult{provider: res.Provider, model: res.Model, usage: res.Usage}, err
		},
	},
	{
		name: "embedding",
		info: func(models []*unary) ai.ModelInfo {
			return fallback.NewEmbeddingModel(asModels[ai.EmbeddingModel](models)...).Info()
		},
		call: func(ctx context.Context, models []*unary, shouldSwitch shouldSwitchFunc, model string) (unaryResult, error) {
			m := &fallback.EmbeddingModel{Models: asModels[ai.EmbeddingModel](models), ShouldSwitch: shouldSwitch}
			res, err := m.Embed(ctx, ai.EmbeddingRequest{Model: model})
			return unaryResult{provider: res.Provider, model: res.Model, usage: res.Usage}, err
		},
	},
}

func asModels[M any](models []*unary) []M {
	out := make([]M, len(models))
	for i, u := range models {
		out[i] = any(u).(M)
	}
	return out
}

func TestUnarySwitches(t *testing.T) {
	for _, kind := range unaryKinds {
		t.Run(kind.name, func(t *testing.T) {
			a := &unary{info: ai.ModelInfo{Provider: "pa", ID: "a"}, err: errTransient}
			b := &unary{info: ai.ModelInfo{Provider: "pb"}, err: errors.New("500 internal")}
			c := &unary{info: ai.ModelInfo{Provider: "pc", ID: "c"}}
			var from []string
			shouldSwitch := func(info ai.ModelInfo, _ error) bool {
				from = append(from, info.Provider)
				return true
			}
			res, err := kind.call(context.Background(), []*unary{a, b, c}, shouldSwitch, "auto")
			if err != nil || res != (unaryResult{provider: "pc", model: "c", usage: ai.Usage{Input: 1}}) {
				t.Fatalf("result = %+v, err = %v", res, err)
			}
			if want := []string{"pa", "pb"}; !reflect.DeepEqual(from, want) {
				t.Fatalf("ShouldSwitch from = %q, want %q", from, want)
			}
			// A model without an ID gets the caller's.
			for _, tc := range []struct {
				u    *unary
				want string
			}{{u: a, want: "a"}, {u: b, want: "auto"}, {u: c, want: "c"}} {
				if !reflect.DeepEqual(tc.u.models, []string{tc.want}) {
					t.Errorf("%s: req.Model = %q, want %q", tc.u.info.Provider, tc.u.models, tc.want)
				}
			}
		})
	}
}

func TestUnaryDoesNotSwitch(t *testing.T) {
	overflow := fmt.Errorf("%w: too long", ai.ErrContextOverflow)
	done, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name         string
		ctx          context.Context
		err          error
		shouldSwitch shouldSwitchFunc
	}{
		{name: "overflow", ctx: context.Background(), err: overflow},
		{name: "ctx done", ctx: done, err: errTransient},
		{
			name:         "switch declined",
			ctx:          context.Background(),
			err:          errTransient,
			shouldSwitch: func(ai.ModelInfo, error) bool { return false },
		},
	} {
		for _, kind := range unaryKinds {
			t.Run(tc.name+"/"+kind.name, func(t *testing.T) {
				a := &unary{info: ai.ModelInfo{Provider: "pa", ID: "a"}, err: tc.err}
				b := &unary{info: ai.ModelInfo{Provider: "pb", ID: "b"}}
				res, err := kind.call(tc.ctx, []*unary{a, b}, tc.shouldSwitch, "")
				if !errors.Is(err, tc.err) || res.model != "a" || len(b.models) != 0 {
					t.Fatalf("result = %+v, err = %v, b called %d times", res, err, len(b.models))
				}
			})
		}
	}
}

func TestUnaryLastError(t *testing.T) {
	last := errors.New("401 unauthorized")
	for _, kind := range unaryKinds {
		t.Run(kind.name, func(t *testing.T) {
			a := &unary{info: ai.ModelInfo{ID: "a"}, err: errTransient}
			b := &unary{info: ai.ModelInfo{ID: "b"}, err: last}
			// The result is the last model's too: a billed failure reports its Usage.
			res, err := kind.call(context.Background(), []*unary{a, b}, nil, "")
			if !errors.Is(err, last) || res.model != "b" || res.usage.Input != 1 {
				t.Fatalf("result = %+v, err = %v", res, err)
			}
			if res, err := kind.call(context.Background(), nil, nil, ""); err == nil || res != (unaryResult{}) {
				t.Fatalf("no models: result = %+v, err = %v", res, err)
			}
		})
	}
}

func TestUnaryInfo(t *testing.T) {
	for _, kind := range unaryKinds {
		t.Run(kind.name, func(t *testing.T) {
			a := &unary{info: ai.ModelInfo{
				Provider: "p", ID: "a", Type: ai.ModelTypeImage, Images: true,
				Pricing: ai.Pricing{Input: 3, Output: 15},
			}}
			b := &unary{info: ai.ModelInfo{
				Provider: "q", ID: "b", Type: ai.ModelTypeClassifier, Images: false,
				Pricing: ai.Pricing{Input: 5, Output: 10},
			}}
			// Type is the first model's.
			want := ai.ModelInfo{ID: "a", Type: ai.ModelTypeImage, Pricing: ai.Pricing{Input: 5, Output: 15}}
			if got := kind.info([]*unary{a, b}); got != want {
				t.Fatalf("Info = %+v, want %+v", got, want)
			}
			if got := kind.info(nil); got != (ai.ModelInfo{}) {
				t.Fatalf("no models: Info = %+v", got)
			}
		})
	}
}
