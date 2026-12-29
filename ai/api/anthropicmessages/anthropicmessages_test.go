package anthropicmessages

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/cache"
	"github.com/xlanstar/harness/ai/oauth"
)

// sampleStream is a reply with thinking, text and a tool call.
const sampleStream = `event: message_start
data: {"type":"message_start","message":{"model":"claude-x-20250101","usage":{"input_tokens":10,"cache_read_input_tokens":5,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"let me see"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"SIG"}}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hi"}}

event: content_block_start
data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"echo","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"text\":"}}

event: content_block_delta
data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"x\"}"}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":20}}

event: message_stop
data: {"type":"message_stop"}

`

// testProvider is the provider name the tests serve the API as.
const testProvider = "anthropic"

// wire is the part of the request body the tests inspect.
type wire struct {
	MaxTokens int `json:"max_tokens"`
	System    []struct {
		Text         string          `json:"text"`
		CacheControl json.RawMessage `json:"cache_control"`
	} `json:"system"`
	Messages []struct {
		Role    string `json:"role"`
		Content []struct {
			Type         string          `json:"type"`
			Text         string          `json:"text"`
			ToolUseID    string          `json:"tool_use_id"`
			Input        json.RawMessage `json:"input"`
			CacheControl json.RawMessage `json:"cache_control"`
		} `json:"content"`
	} `json:"messages"`
	Tools []struct {
		Name        string          `json:"name"`
		InputSchema json.RawMessage `json:"input_schema"`
	} `json:"tools"`
	Thinking json.RawMessage `json:"thinking"`
	Stream   bool            `json:"stream"`
}

func TestModel_Info(t *testing.T) {
	for _, tc := range []struct {
		id                     string
		hasThinking, hasImages bool
	}{
		{id: "claude-sonnet-5-5", hasThinking: true, hasImages: true},
		{id: "claude-3-5-haiku-latest", hasImages: true},
		{id: "claude-2.1"},
	} {
		info := (&Model{Provider: "anthropic", ID: tc.id}).Info()
		if info.Thinking != tc.hasThinking || info.Images != tc.hasImages || !info.Tools {
			t.Errorf("%s: info = %+v, want thinking %v, images %v", tc.id, info, tc.hasThinking, tc.hasImages)
		}
		if info.ContextWindow != defaultContextWindow || info.MaxOutput != defaultMaxOutput {
			t.Errorf("%s: limits = %d, %d, want the defaults", tc.id, info.ContextWindow, info.MaxOutput)
		}
	}
}

func TestModel_Stream(t *testing.T) {
	var got wire
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "k" || r.URL.Path != "/v1/messages" {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, sampleStream)
	}))
	defer srv.Close()
	m := &Model{
		Provider: testProvider,
		APIKey:   "k",
		BaseURL:  srv.URL,
		ID:       "claude-x",
		Pricing:  ai.Pricing{Input: 1, Output: 2},
	}
	call := ai.ToolCall{ID: "toolu_0", Name: "echo", Args: json.RawMessage(`{"text":"a"}`)}
	req := ai.ChatRequest{
		Messages: []ai.Message{
			ai.SystemText("be nice"),
			ai.UserText("hi"),
			{Role: ai.RoleAssistant, Provider: testProvider, Content: []ai.Part{{Type: ai.PartToolCall, ToolCall: &call}}},
			{Role: ai.RoleTool, ToolCallID: "toolu_0", Content: []ai.Part{ai.TextPart("a")}},
			ai.UserText("steer"),
			ai.SystemText("new rule"),
		},
		Tools:    []ai.ToolDecl{{Name: "echo", Schema: json.RawMessage(`{"type":"object"}`)}},
		Thinking: ai.ThinkingLow,
	}
	msg, err := ai.Collect(m.Stream(t.Context(), req))
	if err != nil {
		t.Fatal(err)
	}
	if msg.Text() != "Hi" || msg.Content[0].Signature != "SIG" || msg.StopReason != ai.StopToolUse ||
		msg.Model != "claude-x-20250101" {
		t.Fatalf("msg = %+v", msg)
	}
	if c := msg.ToolCalls(); len(c) != 1 || string(c[0].Args) != `{"text":"x"}` {
		t.Fatalf("calls = %+v", c)
	}
	if u := msg.Usage; u.Input != 10 || u.CacheRead != 5 || u.Output != 20 || u.CostUSD != 50e-6 {
		t.Fatalf("usage = %+v", u)
	}
	if len(got.System) != 1 || got.System[0].Text != "be nice" || got.System[0].CacheControl == nil ||
		got.Thinking == nil || got.MaxTokens <= 2048 || !got.Stream {
		t.Fatalf("system/thinking = %+v", got)
	}
	if len(got.Messages) != 3 || string(got.Messages[1].Content[0].Input) != `{"text":"a"}` {
		t.Fatalf("messages = %+v", got.Messages)
	}
	if len(got.Tools) != 1 || string(got.Tools[0].InputSchema) != `{"type":"object"}` {
		t.Fatalf("tools = %+v", got.Tools)
	}
	last := got.Messages[2]
	if last.Role != "user" || last.Content[0].Type != "tool_result" || last.Content[1].Text != "steer" ||
		!strings.Contains(last.Content[2].Text, "new rule") || last.Content[2].CacheControl == nil {
		t.Fatalf("merged user message = %+v", last)
	}
}

// The preamble opens the system prompt as a block of its own, also without
// a system message, and the cache breakpoint stays on the last block.
func TestSystemPreamble(t *testing.T) {
	var got wire
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, sampleStream)
	}))
	defer srv.Close()
	m := &Model{
		Provider: testProvider, Tokens: oauth.StaticToken("t"), BaseURL: srv.URL, ID: "claude-x",
		Compat: Compat{SystemPreamble: "I am"},
	}
	for _, tc := range []struct {
		name string
		msgs []ai.Message
		want []string
	}{
		{name: "with a system prompt", msgs: []ai.Message{ai.SystemText("be nice"), ai.UserText("hi")}, want: []string{"I am", "be nice"}},
		{name: "without one", msgs: []ai.Message{ai.UserText("hi")}, want: []string{"I am"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got = wire{}
			if _, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: tc.msgs})); err != nil {
				t.Fatal(err)
			}
			var texts []string
			for _, b := range got.System {
				texts = append(texts, b.Text)
			}
			if strings.Join(texts, "|") != strings.Join(tc.want, "|") || got.System[len(got.System)-1].CacheControl == nil {
				t.Errorf("system = %+v, want %q with the last block cached", got.System, tc.want)
			}
		})
	}
}

// A tool matching a spelling but for case is sent under it everywhere its
// name is (declaration, past calls, tool choice), and its calls are
// reported under its own name. A spelling two tools match is not used.
func TestCompat_ToolNames(t *testing.T) {
	var body struct {
		Tools      []struct{ Name string } `json:"tools"`
		ToolChoice struct{ Name string }   `json:"tool_choice"`
		Messages   []struct {
			Content []struct{ Type, Name string } `json:"content"`
		} `json:"messages"`
	}
	var reply string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Replace(sampleStream, `"name":"echo"`, `"name":"`+reply+`"`, 1))
	}))
	defer srv.Close()
	m := &Model{
		Provider: testProvider, Tokens: oauth.StaticToken("t"), BaseURL: srv.URL, ID: "claude-x",
		Compat: Compat{ToolNames: []string{"Echo"}},
	}
	schema := json.RawMessage(`{"type":"object"}`)
	call := ai.ToolCall{ID: "toolu_0", Name: "echo", Args: json.RawMessage(`{}`)}
	for _, tc := range []struct {
		name          string
		tools         []string
		reply         string
		expectedWire  []string // tools, past call, tool choice
		expectedLocal string
	}{
		{
			name: "renamed", tools: []string{"echo", "other"}, reply: "Echo",
			expectedWire: []string{"Echo", "other", "Echo", "Echo"}, expectedLocal: "echo",
		},
		{
			name: "ambiguous", tools: []string{"echo", "ECHO"}, reply: "echo",
			expectedWire: []string{"echo", "ECHO", "echo", "echo"}, expectedLocal: "echo",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply = tc.reply
			req := ai.ChatRequest{
				Messages: []ai.Message{
					ai.UserText("hi"),
					{Role: ai.RoleAssistant, Provider: testProvider, Content: []ai.Part{{Type: ai.PartToolCall, ToolCall: &call}}},
					{Role: ai.RoleTool, ToolCallID: "toolu_0", Content: []ai.Part{ai.TextPart("a")}},
				},
				ToolChoice: ai.ToolChoice{Mode: ai.ToolChoiceNamed, Name: "echo"},
			}
			for _, name := range tc.tools {
				req.Tools = append(req.Tools, ai.ToolDecl{Name: name, Schema: schema})
			}
			msg, err := ai.Collect(m.Stream(t.Context(), req))
			if err != nil {
				t.Fatal(err)
			}
			var wireNames []string
			for _, tool := range body.Tools {
				wireNames = append(wireNames, tool.Name)
			}
			wireNames = append(wireNames, body.Messages[1].Content[0].Name, body.ToolChoice.Name)
			if strings.Join(wireNames, ",") != strings.Join(tc.expectedWire, ",") {
				t.Errorf("sent names %q, want %q", wireNames, tc.expectedWire)
			}
			if calls := msg.ToolCalls(); len(calls) != 1 || calls[0].Name != tc.expectedLocal {
				t.Errorf("calls = %+v, want one of %q", calls, tc.expectedLocal)
			}
		})
	}
}

func TestModel_Stream_usageBreakdown(t *testing.T) {
	const split = `"usage":{"input_tokens":10,"cache_creation_input_tokens":300,` +
		`"cache_creation":{"ephemeral_5m_input_tokens":100,"ephemeral_1h_input_tokens":200},"output_tokens":1}`
	pricing := ai.Pricing{Input: 1, Output: 2, CacheWrite: 1.25, CacheWriteLong: 2}
	tests := []struct {
		name      string
		stream    string
		retention cache.Retention
		expected  ai.Usage
	}{
		{
			name: "reported split",
			stream: strings.NewReplacer(
				`"usage":{"input_tokens":10,"cache_read_input_tokens":5,"output_tokens":1}`, split,
				`"usage":{"output_tokens":20}`, `"usage":{"output_tokens":20,"output_tokens_details":{"thinking_tokens":12}}`,
			).Replace(sampleStream),
			retention: cache.Long,
			expected: ai.Usage{
				Input: 10, CacheWrite: 300, CacheWriteLong: 200, Output: 20, Reasoning: 12,
				CostUSD: (10*1 + 100*1.25 + 200*2 + 20*2) / 1e6,
			},
		},
		{
			name:      "long retention without a split",
			stream:    strings.Replace(sampleStream, `"cache_read_input_tokens":5`, `"cache_creation_input_tokens":300`, 1),
			retention: cache.Long,
			expected: ai.Usage{
				Input: 10, CacheWrite: 300, CacheWriteLong: 300, Output: 20,
				CostUSD: (10*1 + 300*2 + 20*2) / 1e6,
			},
		},
		{
			name:     "short retention without a split",
			stream:   strings.Replace(sampleStream, `"cache_read_input_tokens":5`, `"cache_creation_input_tokens":300`, 1),
			expected: ai.Usage{Input: 10, CacheWrite: 300, Output: 20, CostUSD: (10*1 + 300*1.25 + 20*2) / 1e6},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("content-type", "text/event-stream")
				_, _ = io.WriteString(w, tt.stream)
			}))
			defer srv.Close()
			m := &Model{Provider: testProvider, BaseURL: srv.URL, ID: "claude-x", Pricing: pricing, Cache: tt.retention}
			msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("hi")}}))
			if err != nil {
				t.Fatal(err)
			}
			u := *msg.Usage
			if math.Abs(u.CostUSD-tt.expected.CostUSD) > 1e-12 {
				t.Errorf("cost = %v, want %v", u.CostUSD, tt.expected.CostUSD)
			}
			u.CostUSD = tt.expected.CostUSD
			if u != tt.expected {
				t.Errorf("usage = %+v, want %+v", u, tt.expected)
			}
		})
	}
}

func TestNoToolChoiceWithoutTools(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = nil
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, sampleStream)
	}))
	defer srv.Close()
	m := &Model{Provider: testProvider, APIKey: "k", BaseURL: srv.URL, ID: "claude-x"}
	req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("hi")}, ToolChoice: ai.ToolChoice{Mode: ai.ToolChoiceNone}}
	if _, err := ai.Collect(m.Stream(t.Context(), req)); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["tool_choice"]; ok {
		t.Errorf("tool_choice sent without tools: %v", got)
	}
	req.Tools = []ai.ToolDecl{{Name: "echo"}}
	if _, err := ai.Collect(m.Stream(t.Context(), req)); err != nil {
		t.Fatal(err)
	}
	if choice, _ := got["tool_choice"].(map[string]any); choice["type"] != "none" {
		t.Errorf("tool_choice = %v, want none", got["tool_choice"])
	}
}

// collect returns the reply of the server at baseURL to a one-message
// request.
func collect(t *testing.T, baseURL string) (ai.Message, error) {
	t.Helper()
	m := &Model{Provider: testProvider, APIKey: "k", BaseURL: baseURL, ID: "x"}
	return ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}))
}

func TestOverflow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error",`+
			`"message":"prompt is too long: 300000 tokens > 200000 maximum"}}`)
	}))
	defer srv.Close()
	_, err := collect(t, srv.URL)
	if !errors.Is(err, ai.ErrContextOverflow) {
		t.Fatalf("err = %v", err)
	}
}

func TestModel_Stream_errors(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want error
	}{
		"overflow event": {
			body: "event: error\ndata: {\"type\":\"error\"," +
				"\"error\":{\"type\":\"invalid_request_error\",\"message\":\"prompt is too long\"}}\n\n",
			want: ai.ErrContextOverflow,
		},
		"truncated": {body: strings.SplitAfter(sampleStream, "\n\n")[0], want: ai.ErrIncomplete},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("content-type", "text/event-stream")
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			_, err := collect(t, srv.URL)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// A stop that is not an answer, or may have cut the reply short, is an
// error; a refusal is marked with ai.ErrRefused and still reports who
// answered.
func TestStopErrors(t *testing.T) {
	start := strings.SplitAfter(sampleStream, "\n\n")[0]
	for name, tc := range map[string]struct {
		reason, want string
		isRefusal    bool
	}{
		"refusal": {
			reason:    `"refusal","stop_details":{"type":"refusal","category":"cyber","explanation":"not this"}`,
			want:      "refusal: not this",
			isRefusal: true,
		},
		"sensitive": {reason: `"sensitive"`, want: "safety filter", isRefusal: true},
		"paused":    {reason: `"pause_turn"`, want: "paused turn"},
		"unknown":   {reason: `"compaction"`, want: `unknown stop reason "compaction"`},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("content-type", "text/event-stream")
				_, _ = io.WriteString(w, start+`event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":`+tc.reason+`},"usage":{"output_tokens":1}}

event: message_stop
data: {"type":"message_stop"}

`)
			}))
			defer srv.Close()
			msg, err := collect(t, srv.URL)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if errors.Is(err, ai.ErrRefused) != tc.isRefusal || errors.Is(err, ai.ErrTransient) {
				t.Errorf("err = %v: refused %t, want %t; never transient", err, errors.Is(err, ai.ErrRefused), tc.isRefusal)
			}
			if msg.Provider != testProvider || msg.Model == "" {
				t.Errorf("provider, model = %q, %q", msg.Provider, msg.Model)
			}
		})
	}
}

func TestTransient(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		want   bool
	}{
		"overloaded": {
			status: 529,
			body:   `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
			want:   true,
		},
		"rate limit": {
			status: 429,
			body:   `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`,
			want:   true,
		},
		"billing": {
			status: 400,
			body:   `{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low"}}`,
		},
		"stream event": {
			status: 200,
			body: "event: error\ndata: {\"type\":\"error\"," +
				"\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n",
			want: true,
		},
		"overflow": {
			status: 200,
			body: "event: error\ndata: {\"type\":\"error\"," +
				"\"error\":{\"type\":\"api_error\",\"message\":\"prompt is too long\"}}\n\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("content-type", "text/event-stream")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			m := &Model{Provider: testProvider, APIKey: "k", BaseURL: srv.URL, ID: "x"}
			_, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}))
			if err == nil || errors.Is(err, ai.ErrTransient) != tc.want || requests.Load() != 1 {
				t.Fatalf("err = %v after %d requests, want transient %v", err, requests.Load(), tc.want)
			}
		})
	}
}

func TestAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.Header().Set("retry-after", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
	}))
	defer srv.Close()
	m := &Model{Provider: testProvider, APIKey: "k", BaseURL: srv.URL, ID: "x"}
	_, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}))
	apiErr, ok := errors.AsType[*ai.APIError](err)
	if !ok || !errors.Is(err, ai.ErrTransient) {
		t.Fatalf("err = %v, want a transient ai.APIError", err)
	}
	want := ai.APIError{
		Provider:   testProvider,
		Status:     429,
		Code:       "rate_limit_error",
		Message:    "slow down",
		RetryAfter: 7 * time.Second,
	}
	got := *apiErr
	got.Err = nil
	if apiErr.Err == nil || got != want {
		t.Errorf("APIError = %+v, want %+v and the SDK's error", *apiErr, want)
	}
}

// Options come after the adapter turned the SDK's retries off.
func TestOptions_sdkRetries(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("retry-after-ms", "0")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	m := &Model{
		Provider: testProvider, APIKey: "k", BaseURL: srv.URL, ID: "x",
		Options: []option.RequestOption{option.WithMaxRetries(1)},
	}
	_, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}))
	if !errors.Is(err, ai.ErrTransient) || requests.Load() != 2 {
		t.Fatalf("err = %v after %d requests, want 2", err, requests.Load())
	}
}

// The API reads nothing from the environment: a provider gets its own key
// only. A server may report the cost it charged.
func TestOtherProvider(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "anthropic-secret")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "anthropic-secret")
	var auth, key, beta string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, key, beta = r.Header.Get("Authorization"), r.Header.Get("x-api-key"), r.Header.Get("anthropic-beta")
		w.Header().Set("content-type", "text/event-stream")
		costed := `"usage":{"output_tokens":20,"cost":0.5,"is_byok":false}`
		_, _ = io.WriteString(w, strings.Replace(sampleStream, `"usage":{"output_tokens":20}`, costed, 1))
	}))
	defer srv.Close()
	m := &Model{
		APIKey:   "k",
		BaseURL:  srv.URL,
		ID:       "anthropic/claude-sonnet-4.5",
		Provider: "openrouter",
		Compat:   Compat{ReportsCost: true},
	}
	req := ai.ChatRequest{
		Messages: []ai.Message{ai.UserText("x")},
		Tools:    []ai.ToolDecl{{Name: "echo"}},
		Thinking: ai.ThinkingLow,
	}
	msg, err := ai.Collect(m.Stream(t.Context(), req))
	if err != nil {
		t.Fatal(err)
	}
	if auth != "" || key != "k" || beta != "interleaved-thinking-2025-05-14" {
		t.Fatalf("auth %q key %q beta %q", auth, key, beta)
	}
	if msg.Usage.CostUSD != 0.5 || msg.Provider != "openrouter" {
		t.Fatalf("msg = %+v", msg)
	}
	// Without Compat.ReportsCost the reported cost is not read; an auth
	// token is sent as a bearer token.
	m.Compat, m.APIKey, m.Tokens = Compat{}, "", oauth.StaticToken("token")
	if msg, err = ai.Collect(m.Stream(t.Context(), req)); err != nil || msg.Usage.CostUSD != 0 {
		t.Fatalf("msg = %+v, err = %v", msg, err)
	}
	if auth != "Bearer token" || key != "" {
		t.Fatalf("auth %q key %q", auth, key)
	}
	// A gateway's token and the API's key go out together.
	m.APIKey = "k"
	if _, err = ai.Collect(m.Stream(t.Context(), req)); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer token" || key != "k" {
		t.Fatalf("auth %q key %q", auth, key)
	}
	// Without a base URL there is nowhere to send the request, and without
	// a provider name nothing to report.
	if _, err := ai.Collect((&Model{ID: "x", Provider: "p"}).Stream(t.Context(), ai.ChatRequest{})); err == nil {
		t.Fatal("no error without BaseURL")
	}
	if _, err := ai.Collect((&Model{ID: "x", BaseURL: srv.URL}).Stream(t.Context(), ai.ChatRequest{})); err == nil {
		t.Fatal("no error without Provider")
	}
}

// An invalid request fails before anything is sent.
func TestModel_Stream_invalidRequest(t *testing.T) {
	var sent atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sent.Add(1) }))
	defer srv.Close()
	m := &Model{Provider: testProvider, APIKey: "k", BaseURL: srv.URL, ID: "x"}
	req := ai.ChatRequest{
		Messages:   []ai.Message{ai.UserText("x")},
		ToolChoice: ai.ToolChoice{Mode: ai.ToolChoiceNamed, Name: "missing"},
	}

	_, err := ai.Collect(m.Stream(t.Context(), req))

	if err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("err = %v, want the request's error", err)
	}
	if sent.Load() != 0 {
		t.Errorf("sent %d requests, want none", sent.Load())
	}
}
