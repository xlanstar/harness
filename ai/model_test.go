package ai

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"math"
	"testing"
)

func TestAccumulator(t *testing.T) {
	var a Accumulator
	for _, c := range []Chunk{
		{Index: 0, Type: PartThinking, Text: "hm"},
		{Index: 0, Signature: "sig"},
		{Index: 1, Type: PartText, Text: "Hel"},
		{Index: 1, Text: "lo"},
		{Index: 2, Type: PartToolCall, ToolCallID: "c1", ToolName: "f", Args: `{"a":`},
		{Index: 2, Args: `1}`},
		{Index: 3, Type: PartToolCall, ToolCallID: "c2", ToolName: "g", Args: `{"trunc`},
		{StopReason: StopToolUse, Usage: &Usage{Input: 3, Output: 4}, Provider: "p", Model: "m"},
	} {
		a.Add(c)
	}
	m := a.Message()
	if !a.IsComplete() || m.Role != RoleAssistant || m.Text() != "Hello" || m.Provider != "p" || m.Usage.Output != 4 {
		t.Fatalf("message = %+v", m)
	}
	if m.Content[0].Text != "hm" || m.Content[0].Signature != "sig" {
		t.Fatalf("thinking = %+v", m.Content[0])
	}
	calls := m.ToolCalls()
	if len(calls) != 2 || string(calls[0].Args) != `{"a":1}` || string(calls[1].Args) != `"{\"trunc"` {
		t.Fatalf("calls = %+v", calls)
	}
}

// TestChunk_HasContent checks that Accumulator adds a part exactly for the
// chunks with content: wrappers that hold back metadata rely on it.
func TestChunk_HasContent(t *testing.T) {
	for _, tc := range []struct {
		c    Chunk
		want bool
	}{
		{c: Chunk{}},
		{c: Chunk{Provider: "p", Model: "m"}},
		{c: Chunk{Usage: &Usage{Input: 1}}},
		{c: Chunk{MediaType: "image/png"}},
		{c: Chunk{StopReason: StopEnd}},
		{c: Chunk{Type: PartText}, want: true},
		{c: Chunk{Text: "a"}, want: true},
		{c: Chunk{Signature: "s"}, want: true},
		{c: Chunk{Args: "{"}, want: true},
		{c: Chunk{ToolCallID: "c"}, want: true},
		{c: Chunk{ToolName: "f"}, want: true},
		{c: Chunk{Data: []byte{1}}, want: true},
		{c: Chunk{Redacted: true}, want: true},
	} {
		var a Accumulator
		a.Add(tc.c)
		if got, added := tc.c.HasContent(), len(a.Message().Content) > 0; got != tc.want || added != tc.want {
			t.Errorf("%+v: HasContent = %v, Accumulator added a part: %v, want %v", tc.c, got, added, tc.want)
		}
	}
}

type fixed []Chunk

func (fixed) Info() ModelInfo { return ModelInfo{} }
func (f fixed) Stream(context.Context, ChatRequest) iter.Seq2[Chunk, error] {
	return func(yield func(Chunk, error) bool) {
		for _, c := range f {
			if !yield(c, nil) {
				return
			}
		}
	}
}

func TestComplete(t *testing.T) {
	reply := fixed{{Text: "ok"}, {StopReason: StopEnd, Usage: &Usage{Output: 1}}}
	text, u, err := Complete(context.Background(), reply, ChatRequest{})
	if err != nil || text != "ok" || u.Output != 1 {
		t.Fatalf("%q %+v %v", text, u, err)
	}
	if _, _, err := Complete(context.Background(), fixed{{Text: "ok"}}, ChatRequest{}); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("err = %v", err)
	}
}

// BenchmarkAccumulatorLongStream guards against copying the accumulated
// text for every delta: cost must grow linearly with the stream.
func BenchmarkAccumulatorLongStream(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		var a Accumulator
		a.Add(Chunk{Index: 0, Type: PartThinking})
		a.Add(Chunk{Index: 1, Type: PartToolCall, ToolCallID: "c1", ToolName: "write"})
		for range 10_000 {
			a.Add(Chunk{Index: 0, Text: "think "})
			a.Add(Chunk{Index: 1, Args: "aaaaaa"})
		}
		a.Add(Chunk{StopReason: StopEnd})
		_ = a.Message()
	}
}

func TestModelInfo_typeJSON(t *testing.T) {
	b, err := json.Marshal(ModelInfo{ID: "chat"})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"id":"chat"}` {
		t.Errorf("chat info = %s, want no type: catalogs from before the field stay as they were", b)
	}
	var info ModelInfo
	if err := json.Unmarshal([]byte(`{"id":"luna","type":"classifier"}`), &info); err != nil {
		t.Fatal(err)
	}
	if info.Type != ModelTypeClassifier {
		t.Errorf("type = %q", info.Type)
	}
}

func TestPricing_Cost(t *testing.T) {
	long := &Pricing{Input: 6, Output: 22.5, CacheRead: 0.6, CacheWrite: 7.5, CacheWriteLong: 12}
	pricing := Pricing{
		Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75, CacheWriteLong: 6,
		LongContext: long, LongContextThreshold: 200_000,
	}
	tests := []struct {
		name     string
		pricing  Pricing
		usage    Usage
		expected float64
	}{
		{
			name:     "base prices",
			pricing:  Pricing{Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75},
			usage:    Usage{Input: 1e6, Output: 1e6, CacheRead: 1e6, CacheWrite: 1e6},
			expected: 3 + 15 + 0.3 + 3.75,
		},
		{
			name:     "long writes at the long price",
			pricing:  pricing,
			usage:    Usage{Input: 100_000, CacheWrite: 100_000, CacheWriteLong: 40_000},
			expected: (100_000*3 + 60_000*3.75 + 40_000*6) / 1e6,
		},
		{
			name:     "long writes without a long price",
			pricing:  Pricing{CacheWrite: 3.75},
			usage:    Usage{CacheWrite: 1e6, CacheWriteLong: 1e6},
			expected: 3.75,
		},
		{
			name:     "input at the threshold keeps the base prices",
			pricing:  pricing,
			usage:    Usage{Input: 100_000, CacheRead: 50_000, CacheWrite: 50_000, Output: 1000},
			expected: (100_000*3 + 50_000*0.3 + 50_000*3.75 + 1000*15) / 1e6,
		},
		{
			name:     "input above the threshold prices the whole request long",
			pricing:  pricing,
			usage:    Usage{Input: 100_001, CacheRead: 50_000, CacheWrite: 50_000, CacheWriteLong: 50_000, Output: 1000},
			expected: (100_001*6 + 50_000*0.6 + 50_000*12 + 1000*22.5) / 1e6,
		},
		{
			name:     "no long context prices",
			pricing:  Pricing{Input: 3, LongContextThreshold: 10},
			usage:    Usage{Input: 1e6},
			expected: 3,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.pricing.Cost(tt.usage); math.Abs(got-tt.expected) > 1e-12 {
				t.Errorf("Cost(%+v) = %v, want %v", tt.usage, got, tt.expected)
			}
		})
	}
}

func TestPricing_JSON(t *testing.T) {
	var old Pricing
	if err := json.Unmarshal([]byte(`{"input":3,"output":15,"cacheRead":0.3,"cacheWrite":3.75}`), &old); err != nil {
		t.Fatal(err)
	}
	if old != (Pricing{Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75}) {
		t.Errorf("pricing from before the long prices = %+v", old)
	}
	b, err := json.Marshal(Pricing{CacheWriteLong: 6, LongContext: &Pricing{Input: 6}, LongContextThreshold: 200_000})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"cacheWriteLong":6,"longContext":{"input":6},"longContextThreshold":200000}` {
		t.Errorf("pricing = %s", b)
	}
}
