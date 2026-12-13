package deepseek

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/catalog"
	"github.com/xlanstar/harness/ai/internal/httpclient"
)

// thinkingStream is a reply with reasoning, a tool call and the usage, as
// DeepSeek streams it.
const thinkingStream = `data: {"model":"deepseek-flash","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"check"}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_00_a","type":"function","function":{"name":"echo","arguments":"{}"}}]}}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":7,"prompt_cache_hit_tokens":60,"prompt_cache_miss_tokens":40}}

data: [DONE]

`

func TestNew(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "env-key")
	m := New("", "deepseek-flash")
	info, ok := catalog.Lookup(Provider, ai.ModelTypeChat, "deepseek-flash")
	if !ok {
		t.Fatal("the catalog lacks deepseek-flash")
	}
	if m.Provider != Provider || m.BaseURL != BaseURL || m.APIKey != "env-key" || m.ID != "deepseek-flash" {
		t.Errorf("model = %+v", m)
	}
	if m.ContextWindow != info.ContextWindow || m.MaxOutput != info.MaxOutput || m.Pricing != info.Pricing ||
		!m.Reasoning || m.TextOnly {
		t.Errorf("model = %+v, want the catalog's %+v", m, info)
	}
	if tr, ok := m.HTTPClient.Transport.(*http.Transport); !ok ||
		tr.ResponseHeaderTimeout != httpclient.ResponseHeaderTimeout {
		t.Errorf("http client = %+v", m.HTTPClient)
	}
	if m := New("k", "deepseek-v4-pro"); m.APIKey != "k" || !m.TextOnly {
		t.Errorf("deepseek-v4-pro = %+v, want the key given and no images", m)
	}
	if m := New("k", "deepseek-next"); !m.Reasoning || m.Pricing != (ai.Pricing{}) {
		t.Errorf("unknown model = %+v, want reasoning and no prices", m)
	}
	New("k", "x").Efforts[ai.ThinkingHigh] = "changed"
	if got := New("k", "x").Efforts[ai.ThinkingHigh]; got != "high" {
		t.Errorf("efforts shared between models: high = %q", got)
	}
}

func TestEfforts(t *testing.T) {
	for level, want := range map[ai.Thinking]string{
		ai.ThinkingOff:     "none",
		ai.ThinkingMinimal: "low",
		ai.ThinkingLow:     "low",
		ai.ThinkingMedium:  "low",
		ai.ThinkingHigh:    "high",
		ai.ThinkingXHigh:   "high",
		ai.ThinkingMax:     "max",
	} {
		if got := efforts()[level]; got != want {
			t.Errorf("effort for %q = %q, want %q", level, got, want)
		}
	}
	if _, ok := efforts()[ai.ThinkingDefault]; ok {
		t.Error("the default sends an effort, want DeepSeek's own")
	}
}

func TestStream(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("request %s %v", r.URL, r.Header)
		}
		b, _ := io.ReadAll(r.Body)
		body = nil
		_ = json.Unmarshal(b, &body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, thinkingStream)
	}))
	defer srv.Close()
	m := New("k", "deepseek-flash")
	m.BaseURL = srv.URL
	tools := []ai.ToolDecl{{Name: "echo", Schema: json.RawMessage(`{"type":"object"}`)}}
	req := ai.ChatRequest{
		Messages: []ai.Message{ai.UserText("q")}, Tools: tools, MaxTokens: 1000, Thinking: ai.ThinkingMedium,
	}

	msg, err := ai.Collect(m.Stream(t.Context(), req))
	if err != nil {
		t.Fatal(err)
	}
	if body["max_tokens"] != 1000.0 || body["max_completion_tokens"] != nil || body["reasoning_effort"] != "low" {
		t.Errorf("body = %v", body)
	}
	if msg.Provider != Provider || msg.StopReason != ai.StopToolUse || msg.Usage.CacheRead != 60 ||
		msg.Usage.Input != 40 || msg.Usage.CostUSD == 0 {
		t.Errorf("reply = %+v", msg)
	}

	// The reasoning goes back on its message, and an empty one on others:
	// DeepSeek rejects requests with tools without it.
	result := ai.Message{Role: ai.RoleTool, ToolCallID: "call_00_a", ToolName: "echo", Content: []ai.Part{ai.TextPart("r")}}
	req.Messages = []ai.Message{ai.UserText("q"), ai.AssistantText("earlier"), ai.UserText("q2"), msg, result}
	if _, err := ai.Collect(m.Stream(t.Context(), req)); err != nil {
		t.Fatal(err)
	}
	messages, _ := json.Marshal(body["messages"])
	for _, want := range []string{
		`{"content":"earlier","reasoning_content":"","role":"assistant"}`,
		`"reasoning_content":"check"`,
	} {
		if !strings.Contains(string(messages), want) {
			t.Errorf("messages lack %s: %s", want, messages)
		}
	}

	// Thinking mode rejects forced tool calls.
	req.ToolChoice = ai.ToolChoice{Mode: ai.ToolChoiceRequired}
	if _, err := ai.Collect(m.Stream(t.Context(), req)); err != nil {
		t.Fatal(err)
	}
	if body["reasoning_effort"] != "none" {
		t.Errorf("reasoning_effort = %v with a forced call, want none", body["reasoning_effort"])
	}
}

// DeepSeek has no json_schema response format: a request with an output
// schema fails before it is sent.
func TestStream_outputSchema(t *testing.T) {
	var sent atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sent.Add(1) }))
	defer srv.Close()
	m := New("k", "deepseek-flash")
	m.BaseURL = srv.URL
	req := ai.ChatRequest{
		Messages:     []ai.Message{ai.UserText("q")},
		OutputSchema: &ai.OutputSchema{Name: "answer", Schema: json.RawMessage(`{"type":"object"}`)},
	}

	_, err := ai.Collect(m.Stream(t.Context(), req))

	if err == nil || !strings.Contains(err.Error(), "output schema") {
		t.Errorf("err = %v, want the missing output schema", err)
	}
	if sent.Load() != 0 {
		t.Errorf("sent %d requests, want none", sent.Load())
	}
}
