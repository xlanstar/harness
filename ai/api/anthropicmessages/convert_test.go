package anthropicmessages

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/cache"
)

// requestParams returns the SDK request for req, served as testProvider
// unless m names another provider.
func requestParams(m *Model, req ai.ChatRequest) sdk.MessageNewParams {
	if m.Provider == "" {
		m.Provider = testProvider
	}
	p, _ := m.convert(req, toolNames{})
	return p
}

func requestWire(t *testing.T, req ai.ChatRequest) wire {
	t.Helper()
	b, err := json.Marshal(requestParams(&Model{ID: "x"}, req))
	if err != nil {
		t.Fatal(err)
	}
	var w wire
	if err := json.Unmarshal(b, &w); err != nil {
		t.Fatal(err)
	}
	return w
}

func TestThinking(t *testing.T) {
	body := func(id string, req ai.ChatRequest) string {
		req.Messages = []ai.Message{ai.UserText("hi")}
		b, err := json.Marshal(requestParams(&Model{ID: id}, req))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for _, tc := range []struct {
		id   string
		req  ai.ChatRequest
		want []string // substrings of the body
		not  []string
	}{
		// Budgets before Claude 4.6; max_tokens stays above the budget.
		{
			id:   "claude-sonnet-4-5",
			req:  ai.ChatRequest{Thinking: ai.ThinkingHigh, MaxTokens: 1000},
			want: []string{`"thinking":{"budget_tokens":24576,"display":"summarized","type":"enabled"}`, `"max_tokens":28672`},
		},
		{
			id:  "claude-sonnet-4-5",
			req: ai.ChatRequest{Thinking: ai.ThinkingHigh, ToolChoice: ai.ToolChoice{Mode: ai.ToolChoiceRequired}},
			not: []string{`"thinking"`},
		},
		// Adaptive thinking with an effort level and summarized display.
		{
			id:   "claude-sonnet-5-5",
			req:  ai.ChatRequest{Thinking: ai.ThinkingLow},
			want: []string{`"thinking":{"display":"summarized","type":"adaptive"}`, `"output_config":{"effort":"low"}`},
			not:  []string{"budget_tokens"},
		},
		// Adaptive thinking accepts forced tool calls.
		{
			id:   "claude-opus-4-7",
			req:  ai.ChatRequest{Thinking: ai.ThinkingHigh, ToolChoice: ai.ToolChoice{Mode: ai.ToolChoiceNamed, Name: "t"}},
			want: []string{`"type":"adaptive"`, `"effort":"high"`},
		},
		// Efforts above high, where the model takes them.
		{
			id:   "claude-opus-4-7",
			req:  ai.ChatRequest{Thinking: ai.ThinkingMax},
			want: []string{`"output_config":{"effort":"max"}`},
		},
		{
			id:   "claude-sonnet-4-6",
			req:  ai.ChatRequest{Thinking: ai.ThinkingXHigh},
			want: []string{`"output_config":{"effort":"high"}`},
		},
		// Off: between_tools on Sonnet 5.5, disabled on Sonnet 5.
		{
			id:   "claude-sonnet-5-5",
			req:  ai.ChatRequest{Thinking: ai.ThinkingOff},
			want: []string{`"thinking":{"type":"between_tools"}`},
			not:  []string{"display"},
		},
		{
			id:   "claude-sonnet-5",
			req:  ai.ChatRequest{Thinking: ai.ThinkingOff},
			want: []string{`"thinking":{"type":"disabled"}`},
		},
		// Default: Claude 5 thinks anyway, so only the display is set.
		{
			id:   "claude-sonnet-5-5",
			want: []string{`"thinking":{"display":"summarized","type":"adaptive"}`},
			not:  []string{"output_config"},
		},
		{id: "claude-opus-4-8", not: []string{`"thinking"`, "output_config"}},
	} {
		got := body(tc.id, tc.req)
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s %+v: missing %s in %s", tc.id, tc.req, w, got)
			}
		}
		for _, n := range tc.not {
			if strings.Contains(got, n) {
				t.Errorf("%s %+v: unexpected %s in %s", tc.id, tc.req, n, got)
			}
		}
	}
}

func TestSamplingAndOutputSchema(t *testing.T) {
	sampling := ai.ChatRequest{Temperature: new(0.2), TopP: new(0.9), Stop: []string{"END"}, CacheKey: "k"}
	for _, tc := range []struct {
		name string
		id   string
		req  ai.ChatRequest
		want []string // substrings of the body
		not  []string
	}{
		{
			name: "claude 3 takes both",
			id:   "claude-3-5-haiku-latest",
			req:  sampling,
			want: []string{`"temperature":0.2`, `"top_p":0.9`, `"stop_sequences":["END"]`},
			not:  []string{"prompt_cache_key", `"k"`},
		},
		{
			name: "claude 4 takes temperature",
			id:   "claude-sonnet-4-5",
			req:  sampling,
			want: []string{`"temperature":0.2`},
			not:  []string{"top_p"},
		},
		{
			name: "thinking drops sampling",
			id:   "claude-sonnet-4-5",
			req:  withThinking(sampling, ai.ThinkingHigh),
			want: []string{`"stop_sequences":["END"]`},
			not:  []string{"temperature", "top_p"},
		},
		{
			name: "current models drop sampling",
			id:   "claude-opus-4-8",
			req:  sampling,
			want: []string{`"stop_sequences":["END"]`},
			not:  []string{"temperature", "top_p"},
		},
		{
			name: "output schema beside the effort",
			id:   "claude-sonnet-5-5",
			req: ai.ChatRequest{Thinking: ai.ThinkingLow, OutputSchema: &ai.OutputSchema{
				Name: "answer", Schema: json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"}}}`),
			}},
			want: []string{`"output_config":{"effort":"low",` +
				`"format":{"schema":{"properties":{"a":{"type":"string"}},"type":"object"},"type":"json_schema"}}`},
			not: []string{"answer"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.req.Messages = []ai.Message{ai.UserText("hi")}
			b, err := json.Marshal(requestParams(&Model{ID: tc.id}, tc.req))
			if err != nil {
				t.Fatal(err)
			}
			got := string(b)
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("missing %s in %s", w, got)
				}
			}
			for _, n := range tc.not {
				if strings.Contains(got, n) {
					t.Errorf("unexpected %s in %s", n, got)
				}
			}
		})
	}
}

func withThinking(req ai.ChatRequest, thinking ai.Thinking) ai.ChatRequest {
	req.Thinking = thinking
	return req
}

func TestToolSchema(t *testing.T) {
	w := requestWire(t, ai.ChatRequest{
		Messages: []ai.Message{ai.UserText("hi")},
		Tools: []ai.ToolDecl{
			{Name: "none"},
			{Name: "untyped", Schema: json.RawMessage(`{"properties":{"a":{"type":"string"}}}`)},
			{Name: "typed", Schema: json.RawMessage(`{"type":"object","required":["a"]}`)},
		},
	})
	want := []string{
		`{"type":"object"}`,
		`{"properties":{"a":{"type":"string"}},"type":"object"}`,
		`{"type":"object","required":["a"]}`,
	}
	for i, tool := range w.Tools {
		if string(tool.InputSchema) != want[i] {
			t.Errorf("%s: schema = %s, want %s", tool.Name, tool.InputSchema, want[i])
		}
	}
}

func TestObjectSchema(t *testing.T) {
	tests := []struct {
		name, schema, want string
	}{
		{name: "object", schema: `{"type":"object","required":["a"]}`, want: `{"type":"object","required":["a"]}`},
		{name: "spaced object", schema: ` {"type":"object"} `, want: ` {"type":"object"} `},
		{name: "escaped type", schema: `{"type":"\u006fbject"}`, want: `{"type":"\u006fbject"}`},
		{name: "exponent", schema: `{"type":"object","maximum":1e300}`, want: `{"type":"object","maximum":1e300}`},
		{name: "number beyond float64", schema: `{"type":"object","maximum":1e400}`, want: `{"type":"object"}`},
		{
			name:   "integer beyond float64",
			schema: `{"type":"object","maximum":` + strings.Repeat("9", 400) + `}`,
			want:   `{"type":"object"}`,
		},
		{name: "later type", schema: `{"type":"object","type":"string"}`, want: `{"type":"object"}`},
		{name: "other case", schema: `{"TYPE":"object"}`, want: `{"TYPE":"object","type":"object"}`},
		{
			name:   "untyped",
			schema: `{"properties":{"a":{"type":"string"}}}`,
			want:   `{"properties":{"a":{"type":"string"}},"type":"object"}`,
		},
		{name: "null", schema: `null`, want: `{"type":"object"}`},
		{name: "array", schema: `[{"type":"object"}]`, want: `{"type":"object"}`},
		{name: "truncated", schema: `{"type":"object"`, want: `{"type":"object"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := objectSchema(json.RawMessage(tt.schema)); string(got) != tt.want {
				t.Errorf("objectSchema(%s) = %s, want %s", tt.schema, got, tt.want)
			}
		})
	}
}

func TestCacheBreakpoints(t *testing.T) {
	call := ai.ToolCall{ID: "c1", Name: "t", Args: json.RawMessage(`{}`)}
	w := requestWire(t, ai.ChatRequest{Messages: []ai.Message{
		ai.SystemText("sys"),
		ai.UserText("one"),
		ai.AssistantText("ok"),
		ai.UserText("two"),
		{Role: ai.RoleAssistant, Content: []ai.Part{{Type: ai.PartToolCall, ToolCall: &call}}},
		{Role: ai.RoleTool, ToolCallID: "c1", Content: []ai.Part{ai.TextPart("r")}},
	}})
	if w.MaxTokens != 32000 {
		t.Fatalf("max_tokens = %d", w.MaxTokens)
	}
	var marked []string
	for _, m := range w.Messages {
		for _, c := range m.Content {
			if c.CacheControl != nil {
				marked = append(marked, c.Type+":"+c.Text+c.ToolUseID)
			}
		}
	}
	if len(marked) != 2 || marked[0] != "text:two" || marked[1] != "tool_result:c1" || w.System[0].CacheControl == nil {
		t.Fatalf("breakpoints = %v", marked)
	}
}

func TestBedrockOverflowAndProvider(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"message":"Input is too long for requested model."}`)
	}))
	defer srv.Close()
	m := &Model{APIKey: "k", BaseURL: srv.URL, ID: "x", Provider: "bedrock"}
	_, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}))
	if !errors.Is(err, ai.ErrContextOverflow) {
		t.Fatalf("err = %v", err)
	}
	if p := m.Info().Provider; p != "bedrock" {
		t.Fatalf("provider = %q", p)
	}
	// Thinking from another provider name is not replayed.
	think := ai.Message{Role: ai.RoleAssistant, Provider: testProvider, Content: []ai.Part{
		{Type: ai.PartThinking, Text: "t", Signature: "S"}, ai.TextPart("a"),
	}}
	b, _ := json.Marshal(requestParams(m, ai.ChatRequest{Messages: []ai.Message{ai.UserText("q"), think}}))
	if strings.Contains(string(b), `"signature"`) {
		t.Fatalf("thinking replayed across providers: %s", b)
	}
}

func TestToolIDsAndBlankText(t *testing.T) {
	call := ai.ToolCall{ID: "functions.bash:0", Name: "bash", Args: json.RawMessage(`{}`)}
	b, _ := json.Marshal(requestParams(&Model{ID: "claude-sonnet-4-5"}, ai.ChatRequest{Messages: []ai.Message{
		ai.UserText("go"),
		{Role: ai.RoleAssistant, Content: []ai.Part{ai.TextPart("  \n"), {Type: ai.PartToolCall, ToolCall: &call}}},
		{Role: ai.RoleTool, ToolCallID: "functions.bash:0", Content: []ai.Part{ai.TextPart(" ")}},
	}}))
	got := string(b)
	if strings.Count(got, `"functions_bash_0"`) != 2 || strings.Contains(got, "functions.bash") {
		t.Errorf("tool ids not normalized: %s", got)
	}
	if strings.Contains(got, `"text":"  \n"`) || !strings.Contains(got, `"text":"(no output)"`) {
		t.Errorf("blank text sent: %s", got)
	}
}

func TestErrorResultImages(t *testing.T) {
	img := ai.Part{Type: ai.PartImage, MediaType: "image/png", Data: []byte("x")}
	c1 := ai.ToolCall{ID: "c1", Name: "shot", Args: json.RawMessage(`{}`)}
	c2 := ai.ToolCall{ID: "c2", Name: "shot", Args: json.RawMessage(`{}`)}
	w := requestWire(t, ai.ChatRequest{Messages: []ai.Message{
		ai.UserText("look"),
		{Role: ai.RoleAssistant, Content: []ai.Part{
			{Type: ai.PartToolCall, ToolCall: &c1},
			{Type: ai.PartToolCall, ToolCall: &c2},
		}},
		{
			Role: ai.RoleTool, ToolCallID: "c1", ToolName: "shot", IsError: true,
			Content: []ai.Part{ai.TextPart("failed"), img},
		},
		{Role: ai.RoleTool, ToolCallID: "c2", ToolName: "shot", Content: []ai.Part{img}},
	}})
	var types []string
	for _, c := range w.Messages[2].Content {
		types = append(types, c.Type)
	}
	// Both results first; the error result's image after them.
	if got := strings.Join(types, " "); got != "tool_result tool_result text image" {
		t.Fatalf("content = %s", got)
	}
}

func TestDocuments(t *testing.T) {
	pdf := ai.Part{Type: ai.PartDocument, MediaType: "application/pdf", Data: []byte("%PDF"), Name: "q3.pdf"}
	call := ai.ToolCall{ID: "c1", Name: "fetch", Args: json.RawMessage(`{}`)}
	req := ai.ChatRequest{Messages: []ai.Message{
		{Role: ai.RoleUser, Content: []ai.Part{
			pdf,
			{Type: ai.PartDocument, MediaType: "application/pdf", URL: "https://x/a.pdf"},
			{Type: ai.PartDocument, MediaType: "text/plain", Data: []byte("notes")},
			{Type: ai.PartDocument, MediaType: "application/msword", Name: "a.doc", Data: []byte("doc")},
			ai.TextPart("compare"),
		}},
		{Role: ai.RoleAssistant, Content: []ai.Part{{Type: ai.PartToolCall, ToolCall: &call}}},
		{Role: ai.RoleTool, ToolCallID: "c1", ToolName: "fetch", Content: []ai.Part{pdf}},
	}}
	b, _ := json.Marshal(requestParams(&Model{ID: "claude-sonnet-4-5"}, req))
	got := string(b)
	for _, want := range []string{
		`{"source":{"data":"JVBERg==","media_type":"application/pdf","type":"base64"},"title":"q3.pdf","type":"document"}`,
		`{"source":{"url":"https://x/a.pdf","type":"url"},"type":"document"}`,
		`{"source":{"data":"notes","media_type":"text/plain","type":"text"},"type":"document"}`,
		`(document \"a.doc\" omitted: the API takes PDF and plain text documents only)`,
		`"content":[{"source":{"data":"JVBERg==","media_type":"application/pdf","type":"base64"},` +
			`"title":"q3.pdf","type":"document"}]`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
	// Claude 3 reads no documents.
	if (&Model{ID: "claude-3-haiku-20240307"}).Info().Documents || !(&Model{ID: "claude-sonnet-4-5"}).Info().Documents {
		t.Error("info reports documents wrongly")
	}
	b, _ = json.Marshal(requestParams(&Model{ID: "claude-3-haiku-20240307"}, req))
	got = string(b)
	if strings.Contains(got, `"type":"document"`) || !strings.Contains(got, "model does not support documents") {
		t.Errorf("claude 3 got documents: %s", got)
	}
}

func TestErrorResultDocuments(t *testing.T) {
	pdf := ai.Part{Type: ai.PartDocument, MediaType: "application/pdf", Data: []byte("%PDF"), Name: "q3.pdf"}
	call := ai.ToolCall{ID: "c1", Name: "fetch", Args: json.RawMessage(`{}`)}
	b, _ := json.Marshal(requestParams(&Model{ID: "claude-sonnet-4-5"}, ai.ChatRequest{Messages: []ai.Message{
		ai.UserText("go"),
		{Role: ai.RoleAssistant, Content: []ai.Part{{Type: ai.PartToolCall, ToolCall: &call}}},
		{Role: ai.RoleTool, ToolCallID: "c1", ToolName: "fetch", IsError: true, Content: []ai.Part{pdf}},
	}}))
	got := string(b)
	if strings.Contains(got, `"type":"document"`) || !strings.Contains(got, "error results take text only") {
		t.Errorf("error result document = %s", got)
	}
}

func TestReplayedSignatures(t *testing.T) {
	think := func(sig string) ai.Message {
		return ai.Message{Role: ai.RoleAssistant, Provider: testProvider, Content: []ai.Part{
			{Type: ai.PartThinking, Text: "plan", Signature: sig}, ai.TextPart("a"),
		}}
	}
	for sig, want := range map[string]string{
		"SIG": `{"signature":"SIG","thinking":"plan","type":"thinking"}`,
		"":    `{"text":"plan","type":"text"}`,
		// Another API's data under the same provider name is dropped.
		`[{"type":"reasoning.text","text":"plan"}]`: `{"text":"a","type":"text"}`,
		`{"type":"reasoning","id":"rs_1"}`:          `{"text":"a","type":"text"}`,
	} {
		req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("q"), think(sig)}}
		b, _ := json.Marshal(requestParams(&Model{ID: "x"}, req))
		var w struct {
			Messages []struct{ Content []json.RawMessage }
		}
		_ = json.Unmarshal(b, &w)
		if got := string(w.Messages[1].Content[0]); got != want {
			t.Errorf("signature %q: first block = %s, want %s", sig, got, want)
		}
	}
}

func TestCacheRetention(t *testing.T) {
	req := ai.ChatRequest{Messages: []ai.Message{ai.SystemText("sys"), ai.UserText("hi")}}
	b, _ := json.Marshal(requestParams(&Model{ID: "x", Cache: cache.Long}, req))
	if strings.Count(string(b), `"cache_control":{"ttl":"1h","type":"ephemeral"}`) != 2 {
		t.Errorf("long: %s", b)
	}
	b, _ = json.Marshal(requestParams(&Model{ID: "x", Cache: cache.None}, req))
	if strings.Contains(string(b), "cache_control") {
		t.Errorf("none: %s", b)
	}
}

func TestToolsAndMaxTokens(t *testing.T) {
	req := ai.ChatRequest{
		Messages: []ai.Message{ai.UserText(strings.Repeat("x", 40_000))}, // ~10k tokens
		Tools:    []ai.ToolDecl{{Name: "t"}},
		Thinking: ai.ThinkingLow,
	}
	p, betas := (&Model{ID: "claude-sonnet-4-5", ContextWindow: 20_000}).convert(req, toolNames{})
	b, _ := json.Marshal(p)
	if !strings.Contains(string(b), `"eager_input_streaming":true`) {
		t.Errorf("tools: %s", b)
	}
	// Kept within the window, and above the thinking budget.
	if p.MaxTokens != 20_000-int64(ai.EstimateTokens(req))-4096 || p.MaxTokens <= 2048 {
		t.Errorf("max_tokens = %d", p.MaxTokens)
	}
	if len(betas) != 1 || betas[0] != "interleaved-thinking-2025-05-14" {
		t.Errorf("betas = %v", betas)
	}
	if _, betas := (&Model{ID: "claude-sonnet-5-5"}).convert(req, toolNames{}); len(betas) != 0 {
		t.Errorf("adaptive betas = %v", betas)
	}
}
