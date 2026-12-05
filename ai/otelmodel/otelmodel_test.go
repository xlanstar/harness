package otelmodel_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/embedded"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/otelmodel"
)

// provider records the spans its tracers start. It stands in for the SDK,
// which this module does not depend on.
type provider struct {
	embedded.TracerProvider

	mu    sync.Mutex
	spans []*span
}

func (p *provider) Tracer(string, ...trace.TracerOption) trace.Tracer { return tracer{p: p} }

type tracer struct {
	embedded.Tracer

	p *provider
}

func (t tracer) Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	cfg := trace.NewSpanStartConfig(opts...)
	parent, _ := trace.SpanFromContext(ctx).(*span)
	s := &span{p: t.p, parent: parent, name: name, kind: cfg.SpanKind(), attrs: map[string]attribute.Value{}}
	s.setAttributes(cfg.Attributes())
	t.p.mu.Lock()
	t.p.spans = append(t.p.spans, s)
	t.p.mu.Unlock()
	return trace.ContextWithSpan(ctx, s), s
}

type span struct {
	noop.Span

	p       *provider
	parent  *span
	name    string
	kind    trace.SpanKind
	attrs   map[string]attribute.Value
	events  []string
	status  codes.Code
	desc    string
	isEnded bool
}

func (s *span) IsRecording() bool { return true }

func (s *span) SetAttributes(kv ...attribute.KeyValue) { s.setAttributes(kv) }

func (s *span) setAttributes(kv []attribute.KeyValue) {
	s.p.mu.Lock()
	defer s.p.mu.Unlock()
	for _, a := range kv {
		s.attrs[string(a.Key)] = a.Value
	}
}

func (s *span) AddEvent(name string, _ ...trace.EventOption) {
	s.p.mu.Lock()
	defer s.p.mu.Unlock()
	s.events = append(s.events, name)
}

func (s *span) SetStatus(c codes.Code, desc string) {
	s.p.mu.Lock()
	defer s.p.mu.Unlock()
	s.status, s.desc = c, desc
}

func (s *span) End(...trace.SpanEndOption) {
	s.p.mu.Lock()
	defer s.p.mu.Unlock()
	s.isEnded = true
}

func (p *provider) only(t *testing.T) *span {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.spans) != 1 || !p.spans[0].isEnded {
		t.Fatalf("spans = %d, want 1 ended", len(p.spans))
	}
	return p.spans[0]
}

func (s *span) str(key string) string { return s.attrs[key].AsString() }
func (s *span) num(key string) int64  { return s.attrs[key].AsInt64() }

// model streams chunks, then fails with err if set.
type model struct {
	info   ai.ModelInfo
	chunks []ai.Chunk
	err    error
}

func (m model) Info() ai.ModelInfo { return m.info }

func (m model) Stream(ctx context.Context, _ ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		for _, c := range m.chunks {
			if err := ctx.Err(); err != nil {
				yield(ai.Chunk{}, err)
				return
			}
			if !yield(c, nil) {
				return
			}
		}
		if m.err != nil {
			yield(ai.Chunk{}, m.err)
		}
	}
}

var info = ai.ModelInfo{Provider: "bedrock", ID: "claude-x"}

func reply(text string, usage *ai.Usage) []ai.Chunk {
	return []ai.Chunk{
		{Type: ai.PartText, Text: text},
		{StopReason: ai.StopEnd, Usage: usage, Provider: "bedrock", Model: "claude-x-2026"},
	}
}

func drain(ctx context.Context, m ai.ChatModel, req ai.ChatRequest) (ai.Message, error) {
	return ai.Collect(m.Stream(ctx, req))
}

func TestSpan(t *testing.T) {
	p := &provider{}
	usage := &ai.Usage{Input: 10, CacheRead: 100, CacheWrite: 5, Output: 7, Reasoning: 4, CostUSD: 0.01}
	m := otelmodel.Wrap(model{info: info, chunks: reply("hi", usage)}, otelmodel.Config{TracerProvider: p})
	req := ai.ChatRequest{MaxTokens: 1000, Messages: []ai.Message{ai.UserText("secret")}}
	if _, err := drain(t.Context(), m, req); err != nil {
		t.Fatal(err)
	}
	s := p.only(t)
	if s.name != "chat claude-x" || s.kind != trace.SpanKindClient {
		t.Fatalf("span = %q %v", s.name, s.kind)
	}
	want := map[string]string{
		"gen_ai.operation.name": "chat",
		"gen_ai.provider.name":  "aws.bedrock",
		"gen_ai.request.model":  "claude-x",
		"gen_ai.response.model": "claude-x-2026",
	}
	for k, v := range want {
		if got := s.str(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	nums := map[string]int64{
		"gen_ai.request.max_tokens":                1000,
		"gen_ai.usage.input_tokens":                115,
		"gen_ai.usage.output_tokens":               7,
		"gen_ai.usage.cache_read.input_tokens":     100,
		"gen_ai.usage.cache_creation.input_tokens": 5,
		"gen_ai.usage.reasoning.output_tokens":     4,
	}
	for k, v := range nums {
		if got := s.num(k); got != v {
			t.Errorf("%s = %d, want %d", k, got, v)
		}
	}
	if got := s.attrs["gen_ai.response.finish_reasons"].AsStringSlice(); len(got) != 1 || got[0] != "stop" {
		t.Errorf("finish reasons = %v", got)
	}
	if _, ok := s.attrs["gen_ai.response.time_to_first_chunk"]; !ok {
		t.Error("no time to first chunk")
	}
	if s.status != codes.Unset || len(s.events) != 0 {
		t.Errorf("status = %v, events = %v", s.status, s.events)
	}
	for k := range s.attrs {
		if strings.Contains(k, "messages") {
			t.Errorf("content recorded by default: %s", k)
		}
	}
}

func TestErrors(t *testing.T) {
	apiErr := &ai.APIError{Provider: "anthropic", Status: 429, Code: "rate_limit_error"}
	rateLimited := fmt.Errorf("%w: %w", ai.ErrTransient, apiErr)
	tests := []struct {
		name       string
		err        error
		chunks     []ai.Chunk
		wantType   string
		wantStatus int64 // http.response.status_code; 0 for none
	}{
		{name: "overflow", err: fmt.Errorf("api: %w", ai.ErrContextOverflow), wantType: "context_overflow"},
		{
			name:     "transient after content",
			err:      fmt.Errorf("api: %w", ai.ErrTransient),
			chunks:   reply("partial", nil)[:1],
			wantType: "transient",
		},
		{name: "api error", err: rateLimited, wantType: "transient", wantStatus: 429},
		{name: "other", err: errors.New("bad request"), wantType: "_OTHER"},
		{name: "no final chunk", chunks: reply("partial", nil)[:1], wantType: "incomplete"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &provider{}
			m := otelmodel.Wrap(model{info: info, chunks: tt.chunks, err: tt.err}, otelmodel.Config{TracerProvider: p})
			_, _ = drain(t.Context(), m, ai.ChatRequest{})
			s := p.only(t)
			if s.status != codes.Error || s.str("error.type") != tt.wantType {
				t.Fatalf("status = %v %q, error.type = %q", s.status, s.desc, s.str("error.type"))
			}
			if got := s.num("http.response.status_code"); got != tt.wantStatus {
				t.Errorf("http.response.status_code = %d, want %d", got, tt.wantStatus)
			}
		})
	}
}

func TestAborted(t *testing.T) {
	t.Run("cancelled", func(t *testing.T) {
		p := &provider{}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		m := otelmodel.Wrap(model{info: info, chunks: reply("hello", nil)}, otelmodel.Config{TracerProvider: p})
		for _, err := range m.Stream(ctx, ai.ChatRequest{}) {
			if err != nil {
				break
			}
			cancel()
		}
		wantAborted(t, p.only(t))
	})
	t.Run("caller stops", func(t *testing.T) {
		p := &provider{}
		m := otelmodel.Wrap(model{info: info, chunks: reply("hello", nil)}, otelmodel.Config{TracerProvider: p})
		for _, err := range m.Stream(t.Context(), ai.ChatRequest{}) {
			if err == nil {
				break
			}
		}
		wantAborted(t, p.only(t))
	})
}

func wantAborted(t *testing.T, s *span) {
	t.Helper()
	if s.status != codes.Unset || len(s.events) != 1 || s.events[0] != "aborted" {
		t.Fatalf("status = %v, events = %v", s.status, s.events)
	}
}

func TestSpan_requestSettings(t *testing.T) {
	p := &provider{}
	m := otelmodel.Wrap(model{info: info, chunks: reply("{}", nil)}, otelmodel.Config{TracerProvider: p})
	req := ai.ChatRequest{
		Messages: []ai.Message{ai.UserText("q")}, Temperature: new(0.5), TopP: new(0.25), Stop: []string{"END"},
		OutputSchema: &ai.OutputSchema{Name: "answer", Schema: json.RawMessage(`{"type":"object"}`)},
	}

	if _, err := drain(t.Context(), m, req); err != nil {
		t.Fatal(err)
	}

	s := p.only(t)
	if got := s.attrs["gen_ai.request.temperature"].AsFloat64(); got != 0.5 {
		t.Errorf("temperature = %v, want 0.5", got)
	}
	if got := s.attrs["gen_ai.request.top_p"].AsFloat64(); got != 0.25 {
		t.Errorf("top p = %v, want 0.25", got)
	}
	if got := s.attrs["gen_ai.request.stop_sequences"].AsStringSlice(); len(got) != 1 || got[0] != "END" {
		t.Errorf("stop sequences = %v, want [END]", got)
	}
	if got := s.str("gen_ai.output.type"); got != "json" {
		t.Errorf("output type = %q, want json", got)
	}
}

func TestSpan_providerName(t *testing.T) {
	for _, tc := range []struct {
		provider string
		expected string
	}{
		{provider: "bedrock", expected: "aws.bedrock"},
		{provider: "azure", expected: "azure.ai.openai"},
		{provider: "google", expected: "gcp.gemini"},
		{provider: "anthropic", expected: "anthropic"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			p := &provider{}
			chunks := []ai.Chunk{{Type: ai.PartText, Text: "hi"}, {StopReason: ai.StopEnd, Provider: tc.provider, Model: "m"}}
			inner := model{info: ai.ModelInfo{Provider: tc.provider, ID: "m"}, chunks: chunks}
			m := otelmodel.Wrap(inner, otelmodel.Config{TracerProvider: p})
			if _, err := drain(t.Context(), m, ai.ChatRequest{Messages: []ai.Message{ai.UserText("q")}}); err != nil {
				t.Fatal(err)
			}
			if got := p.only(t).str("gen_ai.provider.name"); got != tc.expected {
				t.Errorf("provider name = %q, want %q", got, tc.expected)
			}
		})
	}
}

func TestRecordContent(t *testing.T) {
	p := &provider{}
	inner := model{info: info, chunks: reply("answer", nil)}
	m := otelmodel.Wrap(inner, otelmodel.Config{TracerProvider: p, RecordContent: true})
	req := ai.ChatRequest{Messages: []ai.Message{
		ai.SystemText("be brief"),
		ai.UserText("question"),
		{Role: ai.RoleUser, Content: []ai.Part{
			{Type: ai.PartDocument, MediaType: "application/pdf", Data: []byte("%PDF"), Name: "q3.pdf"},
			{Type: ai.PartDocument, MediaType: "application/pdf", URL: "https://x/a.pdf"},
		}},
		{Role: ai.RoleAssistant, Content: []ai.Part{
			{Type: ai.PartThinking, Text: "hmm", Signature: "sig"},
			{Type: ai.PartToolCall, ToolCall: &ai.ToolCall{ID: "c1", Name: "search", Args: json.RawMessage(`{"q":"go"}`)}},
		}},
		{Role: ai.RoleTool, ToolCallID: "c1", ToolName: "search", Content: []ai.Part{ai.TextPart("found")}},
	}}
	if _, err := drain(t.Context(), m, req); err != nil {
		t.Fatal(err)
	}
	s := p.only(t)
	wantJSON(t, s.str("gen_ai.input.messages"), `[
		{"role":"system","parts":[{"type":"text","content":"be brief"}]},
		{"role":"user","parts":[{"type":"text","content":"question"}]},
		{"role":"user","parts":[
			{"type":"document","name":"q3.pdf","mime_type":"application/pdf"},
			{"type":"uri","modality":"document","mime_type":"application/pdf","uri":"https://x/a.pdf"}
		]},
		{"role":"assistant","parts":[
			{"type":"reasoning","content":"hmm"},
			{"type":"tool_call","id":"c1","name":"search","arguments":{"q":"go"}}
		]},
		{"role":"tool","parts":[{"type":"tool_call_response","id":"c1","response":"found"}]}
	]`)
	wantJSON(t, s.str("gen_ai.output.messages"),
		`[{"role":"assistant","parts":[{"type":"text","content":"answer"}],"finish_reason":"stop"}]`)
}

func TestRecordContentLimit(t *testing.T) {
	p := &provider{}
	m := otelmodel.Wrap(model{info: info, chunks: reply("ok", nil)},
		otelmodel.Config{TracerProvider: p, RecordContent: true, MaxContentBytes: 64})
	req := ai.ChatRequest{Messages: []ai.Message{
		ai.UserText("old message"),
		ai.AssistantText("old answer"),
		ai.UserText(strings.Repeat("é", 100)),
	}}
	if _, err := drain(t.Context(), m, req); err != nil {
		t.Fatal(err)
	}
	var got []struct {
		Role  string
		Parts []struct{ Content string }
	}
	if err := json.Unmarshal([]byte(p.only(t).str("gen_ai.input.messages")), &got); err != nil {
		t.Fatal(err)
	}
	// Only the last message fits; its text is cut at a rune boundary.
	if len(got) != 1 || got[0].Role != "user" {
		t.Fatalf("messages = %+v", got)
	}
	if c := got[0].Parts[0].Content; c != strings.Repeat("é", 32)+"…" {
		t.Fatalf("content = %q", c)
	}
}

func wantJSON(t *testing.T, got, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("%v: %s", err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	gb, _ := json.Marshal(g)
	wb, _ := json.Marshal(w)
	if string(gb) != string(wb) {
		t.Fatalf("got  %s\nwant %s", gb, wb)
	}
}

func TestParentSpan(t *testing.T) {
	p := &provider{}
	ctx, parent := p.Tracer("app").Start(t.Context(), "invoke_agent")
	var seen trace.Span
	inner := probeModel{ChatModel: model{info: info, chunks: reply("hi", nil)}, seen: &seen}
	if _, err := drain(ctx, otelmodel.Wrap(inner, otelmodel.Config{TracerProvider: p}), ai.ChatRequest{}); err != nil {
		t.Fatal(err)
	}
	chat := p.spans[1]
	if chat.parent != parent || seen != chat {
		t.Fatal("the chat span is not the caller's child, or not in the model's context")
	}
}

// probeModel records the span in the context it is called with.
type probeModel struct {
	ai.ChatModel

	seen *trace.Span
}

func (p probeModel) Stream(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	*p.seen = trace.SpanFromContext(ctx)
	return p.ChatModel.Stream(ctx, req)
}

func TestErrorType(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "deadline", err: context.DeadlineExceeded, want: "timeout"},
		{name: "refused", err: fmt.Errorf("%w: p: refusal", ai.ErrRefused), want: "refused"},
		{name: "refused and transient", err: errors.Join(ai.ErrTransient, ai.ErrRefused), want: "refused"},
		{name: "transient", err: fmt.Errorf("%w: p: overloaded", ai.ErrTransient), want: "transient"},
		{name: "other", err: errors.New("p: bad request"), want: "_OTHER"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := otelmodel.ErrorType(tt.err); got != tt.want {
				t.Errorf("ErrorType(%v) = %q, want %q", tt.err, got, tt.want)
			}
		})
	}
}

// wholeModel is a classifier, an image and an embedding model that answers
// at once, as by, or fails with err.
type wholeModel struct {
	info ai.ModelInfo
	by   ai.ImageResult // only Usage, Provider and Model
	err  error
}

func (m wholeModel) Info() ai.ModelInfo { return m.info }

func (m wholeModel) Classify(ctx context.Context, _ ai.ClassifierRequest) (ai.ClassifierResult, error) {
	if err := ctx.Err(); err != nil {
		return ai.ClassifierResult{}, err
	}
	return ai.ClassifierResult{Usage: m.by.Usage, Provider: m.by.Provider, Model: m.by.Model}, m.err
}

func (m wholeModel) Generate(ctx context.Context, _ ai.ImageRequest) (ai.ImageResult, error) {
	if err := ctx.Err(); err != nil {
		return ai.ImageResult{}, err
	}
	return m.by, m.err
}

func (m wholeModel) Embed(ctx context.Context, _ ai.EmbeddingRequest) (ai.EmbeddingResult, error) {
	if err := ctx.Err(); err != nil {
		return ai.EmbeddingResult{}, err
	}
	return ai.EmbeddingResult{Usage: m.by.Usage, Provider: m.by.Provider, Model: m.by.Model}, m.err
}

// wholeKinds call the wrapper of each model kind whose result comes whole,
// and return the model that answered.
var wholeKinds = []struct {
	name      string
	operation string
	call      func(ctx context.Context, p *provider, m wholeModel, model string) (string, error)
}{
	{
		name:      "classifier",
		operation: "classify",
		call: func(ctx context.Context, p *provider, m wholeModel, model string) (string, error) {
			wrapped := otelmodel.WrapClassifier(m, otelmodel.Config{TracerProvider: p})
			res, err := wrapped.Classify(ctx, ai.ClassifierRequest{Model: model})
			return res.Model, err
		},
	},
	{
		name:      "image",
		operation: "generate_content",
		call: func(ctx context.Context, p *provider, m wholeModel, model string) (string, error) {
			wrapped := otelmodel.WrapImage(m, otelmodel.Config{TracerProvider: p})
			res, err := wrapped.Generate(ctx, ai.ImageRequest{Model: model})
			return res.Model, err
		},
	},
	{
		name:      "embedding",
		operation: "embeddings",
		call: func(ctx context.Context, p *provider, m wholeModel, model string) (string, error) {
			wrapped := otelmodel.WrapEmbedding(m, otelmodel.Config{TracerProvider: p})
			res, err := wrapped.Embed(ctx, ai.EmbeddingRequest{Model: model})
			return res.Model, err
		},
	},
}

func TestWrapWhole(t *testing.T) {
	answered := ai.ImageResult{
		Usage:    ai.Usage{Input: 10, CacheRead: 100, Output: 7, CostUSD: 0.01},
		Provider: "bedrock",
		Model:    "claude-x-2026",
	}
	m := wholeModel{info: ai.ModelInfo{Provider: "proxy", ID: "claude-x"}, by: answered}
	tests := []struct {
		name          string
		model         string
		wantRequested string
	}{
		{name: "requested model", model: "claude-y", wantRequested: "claude-y"},
		{name: "info id without a requested model", wantRequested: "claude-x"},
	}
	for _, kind := range wholeKinds {
		for _, tt := range tests {
			t.Run(kind.name+" "+tt.name, func(t *testing.T) {
				p := &provider{}
				gotModel, err := kind.call(t.Context(), p, m, tt.model)
				if err != nil || gotModel != "claude-x-2026" {
					t.Fatalf("result model = %q, err = %v", gotModel, err)
				}
				s := p.only(t)
				if want := kind.operation + " " + tt.wantRequested; s.name != want || s.kind != trace.SpanKindClient {
					t.Fatalf("span = %q %v, want %q client", s.name, s.kind, want)
				}
				want := map[string]string{
					"gen_ai.operation.name": kind.operation,
					"gen_ai.provider.name":  "aws.bedrock",
					"gen_ai.request.model":  tt.wantRequested,
					"gen_ai.response.model": "claude-x-2026",
				}
				for k, v := range want {
					if got := s.str(k); got != v {
						t.Errorf("%s = %q, want %q", k, got, v)
					}
				}
				nums := map[string]int64{
					"gen_ai.usage.input_tokens":            110,
					"gen_ai.usage.output_tokens":           7,
					"gen_ai.usage.cache_read.input_tokens": 100,
				}
				for k, v := range nums {
					if got := s.num(k); got != v {
						t.Errorf("%s = %d, want %d", k, got, v)
					}
				}
				if got := s.attrs["llm.usage.cost_usd"].AsFloat64(); got != 0.01 {
					t.Errorf("cost = %v", got)
				}
				for _, k := range []string{
					"gen_ai.response.time_to_first_chunk", "gen_ai.response.finish_reasons", "gen_ai.usage.reasoning.output_tokens",
				} {
					if _, ok := s.attrs[k]; ok {
						t.Errorf("%s recorded", k)
					}
				}
				if s.status != codes.Unset || len(s.events) != 0 {
					t.Errorf("status = %v, events = %v", s.status, s.events)
				}
			})
		}
	}
}

func TestWrapWholeErrors(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		by        ai.ImageResult
		wantType  string
		wantInput int64
	}{
		{name: "transient", err: fmt.Errorf("api: %w", ai.ErrTransient), wantType: "transient"},
		{name: "timeout", err: context.DeadlineExceeded, wantType: "timeout"},
		{
			name:      "billed failure",
			err:       errors.New("bad answer"),
			by:        ai.ImageResult{Usage: ai.Usage{Input: 3}},
			wantType:  "_OTHER",
			wantInput: 3,
		},
	}
	for _, kind := range wholeKinds {
		for _, tt := range tests {
			t.Run(kind.name+" "+tt.name, func(t *testing.T) {
				p := &provider{}
				m := wholeModel{info: info, by: tt.by, err: tt.err}
				if _, err := kind.call(t.Context(), p, m, ""); !errors.Is(err, tt.err) {
					t.Fatalf("err = %v, want %v", err, tt.err)
				}
				s := p.only(t)
				if s.status != codes.Error || s.str("error.type") != tt.wantType {
					t.Fatalf("status = %v %q, error.type = %q", s.status, s.desc, s.str("error.type"))
				}
				if got := s.num("gen_ai.usage.input_tokens"); got != tt.wantInput {
					t.Errorf("input tokens = %d, want %d", got, tt.wantInput)
				}
			})
		}
	}
}

func TestWrapWholeAborted(t *testing.T) {
	for _, kind := range wholeKinds {
		t.Run(kind.name, func(t *testing.T) {
			p := &provider{}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := kind.call(ctx, p, wholeModel{info: info}, ""); !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v", err)
			}
			wantAborted(t, p.only(t))
		})
	}
}
