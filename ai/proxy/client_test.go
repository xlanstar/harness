package proxy_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/proxy"
)

const token = "secret"

var (
	textChunk  = ai.Chunk{Index: 0, Type: ai.PartText, Text: "hi"}
	finalChunk = ai.Chunk{
		StopReason: ai.StopEnd, Provider: "anthropic", Model: "claude-x",
		Usage: &ai.Usage{Input: 3, Output: 1, Reasoning: 1, CacheWrite: 2, CacheWriteLong: 2},
	}
	chatInfo = ai.ModelInfo{
		ID: "default", ContextWindow: 200_000, Tools: true,
		Pricing: ai.Pricing{
			Input: 3, CacheWrite: 3.75, CacheWriteLong: 6, LongContext: &ai.Pricing{Input: 6}, LongContextThreshold: 200_000,
		},
	}
)

// receivedCall is what the fake proxy saw of one call.
type receivedCall struct {
	path, authorization, key, contentType string
	chatReq                               ai.ChatRequest
	classifierReq                         ai.ClassifierRequest
	imageReq                              ai.ImageRequest
	embeddingReq                          ai.EmbeddingRequest
}

// fakeProxy serves the catalog and answers every stream call with stream,
// every classifier call with classify, every image call with generate and
// every embedding call with embed.
type fakeProxy struct {
	stream   func(w http.ResponseWriter, req ai.ChatRequest)
	classify func(w http.ResponseWriter, req ai.ClassifierRequest)
	generate func(w http.ResponseWriter, req ai.ImageRequest)
	embed    func(w http.ResponseWriter, req ai.EmbeddingRequest)

	mu    sync.Mutex
	calls []receivedCall
}

func (p *fakeProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	call := receivedCall{
		path:          r.URL.Path,
		authorization: r.Header.Get("Authorization"),
		key:           r.Header.Get(proxy.IdempotencyKeyHeader),
		contentType:   r.Header.Get("Content-Type"),
	}
	var body any
	switch {
	case strings.HasSuffix(r.URL.Path, proxy.StreamPath):
		body = &call.chatReq
	case strings.HasSuffix(r.URL.Path, proxy.ClassifyPath):
		body = &call.classifierReq
	case strings.HasSuffix(r.URL.Path, proxy.ImagesPath):
		body = &call.imageReq
	case strings.HasSuffix(r.URL.Path, proxy.EmbeddingsPath):
		body = &call.embeddingReq
	}
	if body != nil {
		if err := json.NewDecoder(r.Body).Decode(body); err != nil {
			proxy.WriteError(w, http.StatusBadRequest, proxy.CodeBadRequest, err.Error())
			return
		}
	}
	p.mu.Lock()
	p.calls = append(p.calls, call)
	p.mu.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, proxy.ModelsPath):
		_ = json.NewEncoder(w).Encode(proxy.Catalog{Models: []ai.ModelInfo{chatInfo, {ID: "small"}}})
	case strings.HasSuffix(r.URL.Path, proxy.StreamPath):
		p.stream(w, call.chatReq)
	case strings.HasSuffix(r.URL.Path, proxy.ClassifyPath):
		p.classify(w, call.classifierReq)
	case strings.HasSuffix(r.URL.Path, proxy.ImagesPath):
		p.generate(w, call.imageReq)
	case strings.HasSuffix(r.URL.Path, proxy.EmbeddingsPath):
		p.embed(w, call.embeddingReq)
	default:
		http.NotFound(w, r)
	}
}

func (p *fakeProxy) received() []receivedCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]receivedCall(nil), p.calls...)
}

// start serves p under a base path, to check that paths are appended to it.
func start(t *testing.T, p *fakeProxy) *proxy.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/llm/", p)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &proxy.Client{URL: srv.URL + "/llm/", Token: token, HTTPClient: srv.Client()}
}

// streamWith answers with the chunks, one frame each.
func streamWith(chunks ...ai.Chunk) func(http.ResponseWriter, ai.ChatRequest) {
	return func(w http.ResponseWriter, _ ai.ChatRequest) {
		s := proxy.NewStreamWriter(w)
		for _, c := range chunks {
			if s.Send(c) != nil {
				return
			}
		}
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

func TestClient_Models(t *testing.T) {
	t.Parallel()
	p := &fakeProxy{}
	models, err := start(t, p).Models(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := []ai.ModelInfo{chatInfo, {ID: "small"}}; !reflect.DeepEqual(models, want) {
		t.Errorf("Models() = %+v, want %+v", models, want)
	}
	calls := p.received()
	if len(calls) != 1 || calls[0].path != "/llm"+proxy.ModelsPath || calls[0].authorization != "Bearer "+token {
		t.Errorf("request = %+v, want GET /llm%s with the bearer token", calls, proxy.ModelsPath)
	}
}

func TestClient_Models_errors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		handler  http.HandlerFunc
		code     string // of the proxy.Error; "" for another error
		contains string
	}{
		{
			name: "error frame",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				proxy.WriteError(w, http.StatusUnauthorized, proxy.CodeUnauthorized, "unknown token")
			},
			code: proxy.CodeUnauthorized,
		},
		{
			name: "status without a frame",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "bad gateway", http.StatusBadGateway)
			},
			contains: "http 502",
		},
		{
			name: "malformed catalog",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "{")
			},
			contains: "read the models",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(tt.handler)
			t.Cleanup(srv.Close)
			_, err := (&proxy.Client{URL: srv.URL, HTTPClient: srv.Client()}).Models(t.Context())
			assertError(t, err, tt.code, tt.contains)
		})
	}
}

func assertError(t *testing.T, err error, code, contains string) {
	t.Helper()
	if err == nil {
		t.Fatal("no error")
	}
	var perr *proxy.Error
	if isProxyError := errors.As(err, &perr); isProxyError != (code != "") || (isProxyError && perr.Code != code) {
		t.Errorf("err = %v, want code %q", err, code)
	}
	if !strings.Contains(err.Error(), contains) {
		t.Errorf("err = %v, want it to contain %q", err, contains)
	}
}

func TestModel_Info(t *testing.T) {
	t.Parallel()
	m := (&proxy.Client{}).Model(chatInfo)
	if got := m.Info(); !reflect.DeepEqual(got, chatInfo) {
		t.Errorf("Info() = %+v, want %+v", got, chatInfo)
	}
}

func TestModel_Stream(t *testing.T) {
	t.Parallel()
	p := &fakeProxy{stream: streamWith(textChunk, finalChunk)}
	m := start(t, p).Model(chatInfo)

	req := ai.ChatRequest{
		Model: "main", Messages: []ai.Message{ai.UserText("hello")}, Thinking: ai.ThinkingXHigh,
		Temperature: new(0.5), TopP: new(0.25), Stop: []string{"END"}, CacheKey: "session-1",
		OutputSchema: &ai.OutputSchema{Name: "answer", Schema: json.RawMessage(`{"type":"object"}`), Strict: true},
	}
	msg, err := ai.Collect(m.Stream(t.Context(), req))
	if err != nil {
		t.Fatal(err)
	}
	// The last chunk reports, unchanged, what answered behind the proxy.
	if msg.Text() != "hi" || msg.Provider != "anthropic" || msg.Model != "claude-x" || *msg.Usage != *finalChunk.Usage {
		t.Errorf("message = %+v", msg)
	}
	calls := p.received()
	if len(calls) != 1 {
		t.Fatalf("%d calls, want 1", len(calls))
	}
	call := calls[0]
	if call.path != "/llm"+proxy.StreamPath || call.authorization != "Bearer "+token ||
		call.contentType != "application/json" {
		t.Errorf("request = %+v", call)
	}
	if call.chatReq.Model != chatInfo.ID {
		t.Errorf("model sent = %q, want the logical model %q", call.chatReq.Model, chatInfo.ID)
	}
	if call.chatReq.LastUserText() != "hello" || call.chatReq.Thinking != ai.ThinkingXHigh {
		t.Errorf("messages sent = %+v", call.chatReq.Messages)
	}
	// The settings pass through for the proxy's own model to apply.
	sent, want := call.chatReq, req
	sent.Model, want.Model = "", ""
	if got, wantJSON := mustJSON(t, sent), mustJSON(t, want); got != wantJSON {
		t.Errorf("request sent = %s, want %s", got, wantJSON)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type keyCtx struct{}

func TestModel_Stream_key(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		key      func(context.Context) string
		expected string
	}{
		{
			name:     "from ctx",
			key:      func(ctx context.Context) string { s, _ := ctx.Value(keyCtx{}).(string); return s },
			expected: "conv/step-1",
		},
		{name: "empty key", key: func(context.Context) string { return "" }},
		{name: "no key func"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := &fakeProxy{stream: streamWith(finalChunk)}
			m := start(t, p).Model(chatInfo)
			m.Key = tt.key
			ctx := context.WithValue(t.Context(), keyCtx{}, "conv/step-1")
			if _, err := ai.Collect(m.Stream(ctx, ai.ChatRequest{})); err != nil {
				t.Fatal(err)
			}
			if got := p.received()[0].key; got != tt.expected {
				t.Errorf("%s = %q, want %q", proxy.IdempotencyKeyHeader, got, tt.expected)
			}
		})
	}
}

func TestModel_Stream_errors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		stream   func(http.ResponseWriter, ai.ChatRequest)
		chunks   int // passed on before the error
		sentinel error
		code     string
		contains string
	}{
		{
			name: "refused before the stream",
			stream: func(w http.ResponseWriter, _ ai.ChatRequest) {
				proxy.WriteError(w, http.StatusNotFound, proxy.CodeUnknownModel, "no model default")
			},
			code:     proxy.CodeUnknownModel,
			contains: "no model default",
		},
		{
			name: "context overflow",
			stream: func(w http.ResponseWriter, _ ai.ChatRequest) {
				_ = proxy.NewStreamWriter(w).SendError(proxy.CodeContextOverflow, "too long")
			},
			sentinel: ai.ErrContextOverflow,
			code:     proxy.CodeContextOverflow,
			contains: "too long",
		},
		{
			name: "transient after content",
			stream: func(w http.ResponseWriter, _ ai.ChatRequest) {
				s := proxy.NewStreamWriter(w)
				_ = s.Send(textChunk)
				_ = s.SendError(proxy.CodeTransient, "overloaded")
			},
			chunks:   1,
			sentinel: ai.ErrTransient,
			code:     proxy.CodeTransient,
			contains: "overloaded",
		},
		{
			// An adapter's refusal: the text and who answered, then the error
			// coded as the proxy codes it.
			name: "refusal after content",
			stream: func(w http.ResponseWriter, _ ai.ChatRequest) {
				refusal := fmt.Errorf("%w: anthropic: refusal: not this", ai.ErrRefused)
				s := proxy.NewStreamWriter(w)
				_ = s.Send(textChunk)
				_ = s.Send(ai.Chunk{Provider: "anthropic", Model: "claude-x"})
				_ = s.SendError(proxy.CodeOf(refusal), refusal.Error())
			},
			chunks:   2,
			sentinel: ai.ErrRefused,
			code:     proxy.CodeRefused,
			contains: "not this",
		},
		{
			name:     "stream ends without the final chunk",
			stream:   streamWith(textChunk),
			chunks:   1,
			sentinel: ai.ErrIncomplete,
			contains: ai.ErrIncomplete.Error(),
		},
		{
			name: "malformed frame",
			stream: func(w http.ResponseWriter, _ ai.ChatRequest) {
				proxy.NewStreamWriter(w)
				_, _ = io.WriteString(w, "not json\n")
			},
			contains: "llm proxy:",
		},
		{
			name: "status without a frame",
			stream: func(w http.ResponseWriter, _ ai.ChatRequest) {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			},
			contains: "http 503",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := start(t, &fakeProxy{stream: tt.stream}).Model(chatInfo)
			chunks, err := drain(m.Stream(t.Context(), ai.ChatRequest{}))
			if len(chunks) != tt.chunks {
				t.Errorf("%d chunks passed on, want %d", len(chunks), tt.chunks)
			}
			assertError(t, err, tt.code, tt.contains)
			if tt.sentinel != nil && !errors.Is(err, tt.sentinel) {
				t.Errorf("err = %v, want %v", err, tt.sentinel)
			}
		})
	}
}

func TestModel_Stream_invalidRequest(t *testing.T) {
	t.Parallel()
	p := &fakeProxy{stream: func(http.ResponseWriter, ai.ChatRequest) { t.Error("an invalid request was sent") }}
	m := start(t, p).Model(chatInfo)
	req := ai.ChatRequest{ToolChoice: ai.ToolChoice{Mode: ai.ToolChoiceRequired}}

	if _, err := drain(m.Stream(t.Context(), req)); err == nil {
		t.Error("no error")
	}
	if n := len(p.received()); n != 0 {
		t.Errorf("%d calls, want none", n)
	}
}

func TestModel_Stream_zeroValue(t *testing.T) {
	t.Parallel()
	if _, err := drain(new(proxy.Model).Stream(t.Context(), ai.ChatRequest{})); err == nil {
		t.Error("a Model without a Client streamed")
	}
}

func TestModel_Stream_stopsWhenConsumerStops(t *testing.T) {
	t.Parallel()
	m := start(t, &fakeProxy{stream: streamWith(textChunk, textChunk, finalChunk)}).Model(chatInfo)
	for _, err := range m.Stream(t.Context(), ai.ChatRequest{}) {
		if err != nil {
			t.Fatal(err)
		}
		break
	}
}

func TestModel_Stream_cancelled(t *testing.T) {
	t.Parallel()
	m := start(t, &fakeProxy{stream: streamWith(finalChunk)}).Model(chatInfo)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := drain(m.Stream(ctx, ai.ChatRequest{})); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

var (
	classifierInfo = ai.ModelInfo{ID: "judge", Type: ai.ModelTypeClassifier}
	imageInfo      = ai.ModelInfo{ID: "painter", Type: ai.ModelTypeImage, Images: true}
	embeddingInfo  = ai.ModelInfo{ID: "indexer", Type: ai.ModelTypeEmbedding, Pricing: ai.Pricing{Input: 0.02}}

	classifierReq = ai.ClassifierRequest{
		Model: "ignored",
		State: json.RawMessage(`{"reply":"done"}`),
		Questions: map[string]ai.ClassifierQuestion{
			"tone": ai.ChoiceQuestion{
				Instructions: "the tone",
				Criteria:     map[string]string{"calm": "no alarm", "tense": "alarm"},
			},
			"quality": ai.ScoreQuestion{Instructions: "how good", Levels: []string{"bad", "fair", "good"}},
			"done":    ai.BoolQuestion{Instructions: "is it done", True: "finished", False: "not finished"},
		},
		Temperature: 1.5,
	}
	classifierResult = ai.ClassifierResult{
		Answers: map[string]ai.ClassifierAnswer{
			"tone": ai.ChoiceAnswer{
				Label:         "calm",
				Probabilities: map[string]float64{"calm": 0.75, "tense": 0.25},
				Confidence:    0.5,
			},
			"quality": ai.ScoreAnswer{Score: 1.5, Probabilities: []float64{0, 0.5, 0.5}, Confidence: 0.25},
			"done":    ai.BoolAnswer{Probability: 0.875},
		},
		Usage:    ai.Usage{Input: 40, Output: 3},
		Provider: "openai",
		Model:    "gpt-x",
	}

	imageReq = ai.ImageRequest{
		Model: "ignored",
		Input: []ai.Part{
			ai.TextPart("make it blue"),
			{Type: ai.PartImage, MediaType: "image/png", Data: []byte("\x89PNG in")},
		},
		Count: 2,
		Size:  "1024x1024",
	}
	imageResult = ai.ImageResult{
		Output: []ai.Part{
			{Type: ai.PartImage, MediaType: "image/png", Data: []byte("\x89PNG\x00\xffout")},
			ai.TextPart("here it is"),
		},
		Usage:    ai.Usage{Input: 10, Output: 1000},
		Provider: "openai",
		Model:    "gpt-image-x",
	}

	embeddingReq    = ai.EmbeddingRequest{Model: "ignored", Input: []string{"a cat", "a dog"}, Dimensions: 3}
	embeddingResult = ai.EmbeddingResult{
		Vectors:  [][]float32{{0.25, -0.5, 1}, {1e-7, 0, -1}},
		Usage:    ai.Usage{Input: 4, CostUSD: 0.00000008},
		Provider: "openai",
		Model:    "text-embedding-x",
	}
)

func replyWith[Req any, Res ai.ClassifierResult | ai.ImageResult | ai.EmbeddingResult](
	result Res,
) func(http.ResponseWriter, Req) {
	return func(w http.ResponseWriter, _ Req) { _ = proxy.WriteResult(w, result) }
}

func TestClassifierModel_Info(t *testing.T) {
	t.Parallel()
	m := (&proxy.Client{}).ClassifierModel(classifierInfo)
	if got := m.Info(); !reflect.DeepEqual(got, classifierInfo) {
		t.Errorf("Info() = %+v, want %+v", got, classifierInfo)
	}
}

func TestClassifierModel_Classify(t *testing.T) {
	t.Parallel()
	p := &fakeProxy{classify: replyWith[ai.ClassifierRequest](classifierResult)}
	m := start(t, p).ClassifierModel(classifierInfo)

	result, err := m.Classify(t.Context(), classifierReq)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(result, classifierResult) {
		t.Errorf("Classify() = %+v, want %+v", result, classifierResult)
	}
	calls := p.received()
	if len(calls) != 1 {
		t.Fatalf("%d calls, want 1", len(calls))
	}
	call := calls[0]
	if call.path != "/llm"+proxy.ClassifyPath || call.authorization != "Bearer "+token ||
		call.contentType != "application/json" {
		t.Errorf("request = %+v", call)
	}
	sent := classifierReq
	sent.Model = classifierInfo.ID
	if !reflect.DeepEqual(call.classifierReq, sent) {
		t.Errorf("request sent = %+v, want %+v", call.classifierReq, sent)
	}
}

func TestImageModel_Info(t *testing.T) {
	t.Parallel()
	m := (&proxy.Client{}).ImageModel(imageInfo)
	if got := m.Info(); !reflect.DeepEqual(got, imageInfo) {
		t.Errorf("Info() = %+v, want %+v", got, imageInfo)
	}
}

func TestImageModel_Generate(t *testing.T) {
	t.Parallel()
	p := &fakeProxy{generate: replyWith[ai.ImageRequest](imageResult)}
	m := start(t, p).ImageModel(imageInfo)

	result, err := m.Generate(t.Context(), imageReq)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(result, imageResult) {
		t.Errorf("Generate() = %+v, want %+v", result, imageResult)
	}
	calls := p.received()
	if len(calls) != 1 {
		t.Fatalf("%d calls, want 1", len(calls))
	}
	call := calls[0]
	if call.path != "/llm"+proxy.ImagesPath || call.authorization != "Bearer "+token ||
		call.contentType != "application/json" {
		t.Errorf("request = %+v", call)
	}
	sent := imageReq
	sent.Model = imageInfo.ID
	if !reflect.DeepEqual(call.imageReq, sent) {
		t.Errorf("request sent = %+v, want %+v", call.imageReq, sent)
	}
}

func TestEmbeddingModel_Info(t *testing.T) {
	t.Parallel()
	m := (&proxy.Client{}).EmbeddingModel(embeddingInfo)
	if got := m.Info(); !reflect.DeepEqual(got, embeddingInfo) {
		t.Errorf("Info() = %+v, want %+v", got, embeddingInfo)
	}
}

func TestEmbeddingModel_Embed(t *testing.T) {
	t.Parallel()
	p := &fakeProxy{embed: replyWith[ai.EmbeddingRequest](embeddingResult)}
	m := start(t, p).EmbeddingModel(embeddingInfo)

	result, err := m.Embed(t.Context(), embeddingReq)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(result, embeddingResult) {
		t.Errorf("Embed() = %+v, want %+v", result, embeddingResult)
	}
	calls := p.received()
	if len(calls) != 1 {
		t.Fatalf("%d calls, want 1", len(calls))
	}
	call := calls[0]
	if call.path != "/llm"+proxy.EmbeddingsPath || call.authorization != "Bearer "+token ||
		call.contentType != "application/json" {
		t.Errorf("request = %+v", call)
	}
	sent := embeddingReq
	sent.Model = embeddingInfo.ID
	if !reflect.DeepEqual(call.embeddingReq, sent) {
		t.Errorf("request sent = %+v, want %+v", call.embeddingReq, sent)
	}
}

// unaryCalls make a classifier, an image and an embedding call, whose
// replies are a single result, through a proxy whose handlers all reply
// with handle.
var unaryCalls = []struct {
	name string
	call func(ctx context.Context, c *proxy.Client, key func(context.Context) string) error
}{
	{
		name: "classify",
		call: func(ctx context.Context, c *proxy.Client, key func(context.Context) string) error {
			m := c.ClassifierModel(classifierInfo)
			m.Key = key
			_, err := m.Classify(ctx, classifierReq)
			return err
		},
	},
	{
		name: "generate",
		call: func(ctx context.Context, c *proxy.Client, key func(context.Context) string) error {
			m := c.ImageModel(imageInfo)
			m.Key = key
			_, err := m.Generate(ctx, imageReq)
			return err
		},
	},
	{
		name: "embed",
		call: func(ctx context.Context, c *proxy.Client, key func(context.Context) string) error {
			m := c.EmbeddingModel(embeddingInfo)
			m.Key = key
			_, err := m.Embed(ctx, embeddingReq)
			return err
		},
	},
}

func unaryProxy(handle func(http.ResponseWriter)) *fakeProxy {
	return &fakeProxy{
		classify: func(w http.ResponseWriter, _ ai.ClassifierRequest) { handle(w) },
		generate: func(w http.ResponseWriter, _ ai.ImageRequest) { handle(w) },
		embed:    func(w http.ResponseWriter, _ ai.EmbeddingRequest) { handle(w) },
	}
}

func TestUnaryCalls_key(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		key      func(context.Context) string
		expected string
	}{
		{
			name:     "from ctx",
			key:      func(ctx context.Context) string { s, _ := ctx.Value(keyCtx{}).(string); return s },
			expected: "conv/step-1",
		},
		{name: "empty key", key: func(context.Context) string { return "" }},
		{name: "no key func"},
	}
	for _, uc := range unaryCalls {
		for _, tt := range tests {
			t.Run(uc.name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				p := &fakeProxy{
					classify: replyWith[ai.ClassifierRequest](classifierResult),
					generate: replyWith[ai.ImageRequest](imageResult),
					embed:    replyWith[ai.EmbeddingRequest](embeddingResult),
				}
				ctx := context.WithValue(t.Context(), keyCtx{}, "conv/step-1")
				if err := uc.call(ctx, start(t, p), tt.key); err != nil {
					t.Fatal(err)
				}
				if got := p.received()[0].key; got != tt.expected {
					t.Errorf("%s = %q, want %q", proxy.IdempotencyKeyHeader, got, tt.expected)
				}
			})
		}
	}
}

func TestUnaryCalls_errors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		handle   func(http.ResponseWriter)
		sentinel error
		code     string
		contains string
	}{
		{
			name: "unknown model",
			handle: func(w http.ResponseWriter) {
				proxy.WriteError(w, http.StatusNotFound, proxy.CodeUnknownModel, "no model judge")
			},
			code:     proxy.CodeUnknownModel,
			contains: "no model judge",
		},
		{
			name: "transient",
			handle: func(w http.ResponseWriter) {
				proxy.WriteError(w, http.StatusServiceUnavailable, proxy.CodeTransient, "overloaded")
			},
			sentinel: ai.ErrTransient,
			code:     proxy.CodeTransient,
			contains: "overloaded",
		},
		{
			name: "refused",
			handle: func(w http.ResponseWriter) {
				proxy.WriteError(w, http.StatusBadGateway, proxy.CodeRefused, "the model refused to answer")
			},
			sentinel: ai.ErrRefused,
			code:     proxy.CodeRefused,
			contains: "the model refused to answer",
		},
		{
			name: "status without a frame",
			handle: func(w http.ResponseWriter) {
				http.Error(w, "bad gateway", http.StatusBadGateway)
			},
			contains: "http 502",
		},
		{
			name: "malformed result",
			handle: func(w http.ResponseWriter) {
				_, _ = io.WriteString(w, "{")
			},
			contains: "read the result",
		},
	}
	for _, uc := range unaryCalls {
		for _, tt := range tests {
			t.Run(uc.name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				err := uc.call(t.Context(), start(t, unaryProxy(tt.handle)), nil)
				assertError(t, err, tt.code, tt.contains)
				if tt.sentinel != nil && !errors.Is(err, tt.sentinel) {
					t.Errorf("err = %v, want %v", err, tt.sentinel)
				}
			})
		}
	}
}

// billing is what a call's result reports it was billed, and by whom.
type billing struct {
	usage           ai.Usage
	provider, model string
}

// TestUnaryCalls_billedFailure checks that what a failed call was billed
// reaches the client's result together with the error.
func TestUnaryCalls_billedFailure(t *testing.T) {
	t.Parallel()
	usage := ai.Usage{Input: 40, Output: 1, CostUSD: 0.5}
	tests := []struct {
		name     string
		failure  *proxy.Error
		expected billing
	}{
		{
			name: "with usage",
			failure: &proxy.Error{
				Code:     proxy.CodeRefused,
				Message:  "refused",
				Usage:    &usage,
				Provider: "openai",
				Model:    "gpt-x",
			},
			expected: billing{usage: usage, provider: "openai", model: "gpt-x"},
		},
		{
			name:    "without usage",
			failure: &proxy.Error{Code: proxy.CodeUpstream, Message: "boom"},
		},
	}
	calls := []struct {
		name string
		call func(context.Context, *proxy.Client) (billing, error)
	}{
		{
			name: "classify",
			call: func(ctx context.Context, c *proxy.Client) (billing, error) {
				result, err := c.ClassifierModel(classifierInfo).Classify(ctx, classifierReq)
				return billing{usage: result.Usage, provider: result.Provider, model: result.Model}, err
			},
		},
		{
			name: "generate",
			call: func(ctx context.Context, c *proxy.Client) (billing, error) {
				result, err := c.ImageModel(imageInfo).Generate(ctx, imageReq)
				return billing{usage: result.Usage, provider: result.Provider, model: result.Model}, err
			},
		},
		{
			name: "embed",
			call: func(ctx context.Context, c *proxy.Client) (billing, error) {
				result, err := c.EmbeddingModel(embeddingInfo).Embed(ctx, embeddingReq)
				return billing{usage: result.Usage, provider: result.Provider, model: result.Model}, err
			},
		},
	}
	for _, uc := range calls {
		for _, tt := range tests {
			t.Run(uc.name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				p := unaryProxy(func(w http.ResponseWriter) { proxy.WriteFailure(w, http.StatusBadGateway, tt.failure) })

				got, err := uc.call(t.Context(), start(t, p))

				assertError(t, err, tt.failure.Code, tt.failure.Message)
				if got != tt.expected {
					t.Errorf("result reports %+v, want %+v", got, tt.expected)
				}
			})
		}
	}
}

func TestUnaryCalls_invalidRequest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		call func(context.Context, *proxy.Client) error
	}{
		{
			name: "classify without questions",
			call: func(ctx context.Context, c *proxy.Client) error {
				_, err := c.ClassifierModel(classifierInfo).Classify(ctx, ai.ClassifierRequest{})
				return err
			},
		},
		{
			name: "generate without a prompt",
			call: func(ctx context.Context, c *proxy.Client) error {
				_, err := c.ImageModel(imageInfo).Generate(ctx, ai.ImageRequest{})
				return err
			},
		},
		{
			name: "embed without input",
			call: func(ctx context.Context, c *proxy.Client) error {
				_, err := c.EmbeddingModel(embeddingInfo).Embed(ctx, ai.EmbeddingRequest{})
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := unaryProxy(func(http.ResponseWriter) { t.Error("an invalid request was sent") })
			if err := tt.call(t.Context(), start(t, p)); err == nil {
				t.Error("no error")
			}
			if n := len(p.received()); n != 0 {
				t.Errorf("%d calls, want none", n)
			}
		})
	}
}

func TestUnaryCalls_zeroValue(t *testing.T) {
	t.Parallel()
	if _, err := new(proxy.ClassifierModel).Classify(t.Context(), classifierReq); err == nil {
		t.Error("a ClassifierModel without a Client classified")
	}
	if _, err := new(proxy.ImageModel).Generate(t.Context(), imageReq); err == nil {
		t.Error("an ImageModel without a Client generated")
	}
	if _, err := new(proxy.EmbeddingModel).Embed(t.Context(), embeddingReq); err == nil {
		t.Error("an EmbeddingModel without a Client embedded")
	}
}

// kinds calls a model of each kind, chat, classifier, image and embedding,
// once.
var kinds = append([]struct {
	name string
	call func(ctx context.Context, c *proxy.Client, key func(context.Context) string) error
}{{
	name: "stream",
	call: func(ctx context.Context, c *proxy.Client, _ func(context.Context) string) error {
		_, err := drain(c.Model(chatInfo).Stream(ctx, ai.ChatRequest{}))
		return err
	},
}}, unaryCalls...)

// everyCallProxy answers every call, of any kind, with handle.
func everyCallProxy(handle func(http.ResponseWriter)) *fakeProxy {
	p := unaryProxy(handle)
	p.stream = func(w http.ResponseWriter, _ ai.ChatRequest) { handle(w) }
	return p
}

// closeConnection drops the connection, as a proxy that crashed would.
func closeConnection(w http.ResponseWriter) {
	if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
		_ = conn.Close()
	}
}

// TestTransient checks which failures are ai.ErrTransient: the proxy's own
// Error decides by its code, whatever the status; a reply without one, from
// a gateway in front of the proxy, and a dropped connection are classified
// as a provider's failures would be.
func TestTransient(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		handle      func(http.ResponseWriter)
		isTransient bool
		code        string
		contains    string
	}{
		{
			name:        "gateway unavailable",
			handle:      func(w http.ResponseWriter) { http.Error(w, "upstream connect error", http.StatusServiceUnavailable) },
			isTransient: true,
			contains:    "http 503",
		},
		{
			name:        "gateway timeout",
			handle:      func(w http.ResponseWriter) { http.Error(w, "", http.StatusGatewayTimeout) },
			isTransient: true,
			contains:    "http 504",
		},
		{
			name:        "gateway rate limit",
			handle:      func(w http.ResponseWriter) { http.Error(w, "too many requests", http.StatusTooManyRequests) },
			isTransient: true,
			contains:    "http 429",
		},
		{
			name:     "gateway quota",
			handle:   func(w http.ResponseWriter) { http.Error(w, "monthly quota exceeded", http.StatusTooManyRequests) },
			contains: "http 429",
		},
		{
			name:     "not found without a frame",
			handle:   func(w http.ResponseWriter) { http.Error(w, "404 page not found", http.StatusNotFound) },
			contains: "http 404",
		},
		{
			name: "proxy quota",
			handle: func(w http.ResponseWriter) {
				proxy.WriteError(w, http.StatusTooManyRequests, proxy.CodeQuotaExceeded, "used up")
			},
			code:     proxy.CodeQuotaExceeded,
			contains: "used up",
		},
		{
			name: "proxy upstream error with a transient status",
			handle: func(w http.ResponseWriter) {
				proxy.WriteError(w, http.StatusServiceUnavailable, proxy.CodeUpstream, "invalid api key")
			},
			code:     proxy.CodeUpstream,
			contains: "invalid api key",
		},
		{
			name:        "connection closed",
			handle:      closeConnection,
			isTransient: true,
			contains:    "llm proxy:",
		},
	}
	for _, kind := range kinds {
		for _, tt := range tests {
			t.Run(kind.name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				err := kind.call(t.Context(), start(t, everyCallProxy(tt.handle)), nil)
				assertError(t, err, tt.code, tt.contains)
				if errors.Is(err, ai.ErrTransient) != tt.isTransient {
					t.Errorf("errors.Is(%v, ai.ErrTransient) = %v, want %v", err, !tt.isTransient, tt.isTransient)
				}
			})
		}
	}
}

func TestTransient_unreachable(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	client := &proxy.Client{URL: srv.URL}
	for _, kind := range kinds {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			if err := kind.call(t.Context(), client, nil); !errors.Is(err, ai.ErrTransient) {
				t.Errorf("err = %v, want ai.ErrTransient", err)
			}
		})
	}
	if _, err := client.Models(t.Context()); !errors.Is(err, ai.ErrTransient) {
		t.Errorf("Models() err = %v, want ai.ErrTransient", err)
	}
}

func TestModel_Stream_dropped(t *testing.T) {
	t.Parallel()
	m := start(t, &fakeProxy{stream: func(w http.ResponseWriter, _ ai.ChatRequest) {
		_ = proxy.NewStreamWriter(w).Send(textChunk)
		closeConnection(w)
	}}).Model(chatInfo)
	chunks, err := drain(m.Stream(t.Context(), ai.ChatRequest{}))
	if len(chunks) != 1 {
		t.Errorf("%d chunks passed on, want the one sent before the drop", len(chunks))
	}
	if !errors.Is(err, ai.ErrTransient) {
		t.Errorf("err = %v, want ai.ErrTransient", err)
	}
}

// TestModel_Stream_cancelledMidStream checks that the caller's cancellation
// is never transient: nothing should retry what the caller stopped.
func TestModel_Stream_cancelledMidStream(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	m := start(t, &fakeProxy{stream: func(w http.ResponseWriter, _ ai.ChatRequest) {
		_ = proxy.NewStreamWriter(w).Send(textChunk)
		<-release // the reply is still running when the caller cancels
	}}).Model(chatInfo)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var err error
	for _, e := range m.Stream(ctx, ai.ChatRequest{}) {
		if e != nil {
			err = e
			break
		}
		cancel()
	}
	close(release)
	if !errors.Is(err, context.Canceled) || errors.Is(err, ai.ErrTransient) {
		t.Errorf("err = %v, want context.Canceled, not transient", err)
	}
}

func TestModel_Stream_frameTooLong(t *testing.T) {
	t.Parallel()
	long := ai.Chunk{Index: 0, Text: strings.Repeat("x", 200)}
	client := start(t, &fakeProxy{stream: streamWith(textChunk, long, finalChunk)})
	client.MaxFrameBytes = 100
	chunks, err := drain(client.Model(chatInfo).Stream(t.Context(), ai.ChatRequest{}))
	if len(chunks) != 1 {
		t.Errorf("%d chunks passed on, want the one before the long frame", len(chunks))
	}
	if err == nil || !strings.Contains(err.Error(), "longer than 100 bytes") || errors.Is(err, ai.ErrTransient) {
		t.Errorf("err = %v, want a frame too long error, not transient", err)
	}
}

func TestModel_Stream_defaultFrameLimitFitsAnImage(t *testing.T) {
	t.Parallel()
	img := ai.Chunk{Index: 0, Type: ai.PartImage, MediaType: "image/png", Data: make([]byte, 8<<20)}
	m := start(t, &fakeProxy{stream: streamWith(img, finalChunk)}).Model(chatInfo)
	chunks, err := drain(m.Stream(t.Context(), ai.ChatRequest{}))
	if err != nil || len(chunks) != 2 || len(chunks[0].Data) != len(img.Data) {
		t.Errorf("got %d chunks, err %v; want the image and the final chunk", len(chunks), err)
	}
}

func TestUnaryCalls_malformedResult(t *testing.T) {
	t.Parallel()
	for _, uc := range unaryCalls {
		t.Run(uc.name, func(t *testing.T) {
			t.Parallel()
			p := unaryProxy(func(w http.ResponseWriter) { _, _ = io.WriteString(w, "not json") })
			err := uc.call(t.Context(), start(t, p), nil)
			if err == nil || !strings.Contains(err.Error(), "read the result") || errors.Is(err, ai.ErrTransient) {
				t.Errorf("err = %v, want a malformed result error, not transient", err)
			}
		})
	}
}

// The wait a provider asked for reaches the client as the ai.APIError of
// the reply, whatever carries it: the error frame before or in the stream,
// or the Retry-After header of a gateway's reply without a frame.
func TestModel_Stream_retryAfter(t *testing.T) {
	t.Parallel()
	rateLimited := &ai.APIError{Provider: "openai", Status: 429, RetryAfter: 1500 * time.Millisecond}
	upstream := fmt.Errorf("%w: %w", ai.ErrTransient, rateLimited)
	tests := []struct {
		name     string
		stream   func(http.ResponseWriter, ai.ChatRequest)
		status   int
		expected time.Duration
	}{
		{
			name: "before the stream",
			stream: func(w http.ResponseWriter, _ ai.ChatRequest) {
				proxy.WriteFailure(w, http.StatusServiceUnavailable, proxy.ErrorOf(upstream))
			},
			status:   http.StatusServiceUnavailable,
			expected: 1500 * time.Millisecond,
		},
		{
			name: "in the stream",
			stream: func(w http.ResponseWriter, _ ai.ChatRequest) {
				_ = proxy.NewStreamWriter(w).SendFailure(proxy.ErrorOf(upstream))
			},
			expected: 1500 * time.Millisecond,
		},
		{
			name: "gateway",
			stream: func(w http.ResponseWriter, _ ai.ChatRequest) {
				w.Header().Set("Retry-After", "3")
				http.Error(w, "slow down", http.StatusTooManyRequests)
			},
			status:   http.StatusTooManyRequests,
			expected: 3 * time.Second,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := start(t, &fakeProxy{stream: tt.stream})

			_, err := drain(c.Model(chatInfo).Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("hi")}}))

			apiErr, ok := errors.AsType[*ai.APIError](err)
			if !ok || !errors.Is(err, ai.ErrTransient) {
				t.Fatalf("err = %v, want a transient ai.APIError", err)
			}
			if apiErr.RetryAfter != tt.expected || apiErr.Status != tt.status {
				t.Errorf("RetryAfter = %v, Status = %d, want %v, %d", apiErr.RetryAfter, apiErr.Status, tt.expected, tt.status)
			}
		})
	}
}

func TestUnaryCalls_retryAfter(t *testing.T) {
	t.Parallel()
	p := unaryProxy(func(w http.ResponseWriter) {
		failure := &proxy.Error{Code: proxy.CodeTransient, Message: "busy", RetryAfter: 2 * time.Second}
		proxy.WriteFailure(w, http.StatusServiceUnavailable, failure)
	})
	c := start(t, p)

	_, err := c.ClassifierModel(classifierInfo).Classify(t.Context(), classifierReq)

	apiErr, ok := errors.AsType[*ai.APIError](err)
	if !ok || apiErr.RetryAfter != 2*time.Second || apiErr.Code != proxy.CodeTransient ||
		apiErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("err = %v, want an ai.APIError asking to wait 2s", err)
	}
	if perr, ok := errors.AsType[*proxy.Error](err); !ok || perr.Message != "busy" {
		t.Errorf("err = %v, want the proxy.Error too", err)
	}
	if err.Error() != "llm proxy: transient_error: busy" {
		t.Errorf("err = %q, want the proxy.Error's message", err)
	}
}
