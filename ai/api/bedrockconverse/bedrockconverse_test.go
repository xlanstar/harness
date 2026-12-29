package bedrockconverse

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/cache"
)

// testProvider is the provider name the tests serve the API as.
const testProvider = "bedrock"

// streamEvent is one event of a Converse stream: an event type and its
// JSON payload, or an exception when eventType starts with "!".
type streamEvent struct {
	eventType string
	payload   string
}

// request is what the fake server received.
type request struct {
	url        string // of the server
	path, auth string
	raw        string
	body       map[string]any
}

// serve answers every request with the events, as Bedrock does over HTTP/1.1.
func serve(t *testing.T, events ...streamEvent) (*Model, *request) {
	t.Helper()
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "")
	got := &request{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path, got.auth = r.URL.EscapedPath(), r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		got.raw = string(b)
		_ = json.Unmarshal(b, &got.body)
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		enc := eventstream.NewEncoder()
		for _, e := range events {
			var h eventstream.Headers
			if name, ok := strings.CutPrefix(e.eventType, "!"); ok {
				h.Set(":message-type", eventstream.StringValue("exception"))
				h.Set(":exception-type", eventstream.StringValue(name))
			} else {
				h.Set(":message-type", eventstream.StringValue("event"))
				h.Set(":event-type", eventstream.StringValue(e.eventType))
			}
			h.Set(":content-type", eventstream.StringValue("application/json"))
			if err := enc.Encode(w, eventstream.Message{Headers: h, Payload: []byte(e.payload)}); err != nil {
				t.Error(err)
			}
		}
	}))
	t.Cleanup(srv.Close)
	got.url = srv.URL
	m := &Model{
		Provider: testProvider, APIKey: "k", BaseURL: srv.URL, HTTPClient: srv.Client(),
		Config: &aws.Config{Region: "us-east-1"}, Pricing: ai.Pricing{Input: 1, Output: 2},
	}
	return m, got
}

// valueAt returns the value at a path of map keys and slice indexes.
func valueAt(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[k]
		case int:
			s, _ := v.([]any)
			if k >= len(s) {
				return nil
			}
			v = s[k]
		}
	}
	return v
}

func jsonString(v any) string { b, _ := json.Marshal(v); return string(b) }

var claudeStream = []streamEvent{
	{eventType: "messageStart", payload: `{"role":"assistant"}`},
	{
		eventType: "contentBlockDelta",
		payload:   `{"contentBlockIndex":0,"delta":{"reasoningContent":{"text":"let me see"}}}`,
	},
	{eventType: "contentBlockDelta", payload: `{"contentBlockIndex":0,"delta":{"reasoningContent":{"signature":"SIG"}}}`},
	{eventType: "contentBlockStop", payload: `{"contentBlockIndex":0}`},
	{eventType: "contentBlockDelta", payload: `{"contentBlockIndex":1,"delta":{"text":"Hi"}}`},
	{eventType: "contentBlockStop", payload: `{"contentBlockIndex":1}`},
	{
		eventType: "contentBlockStart",
		payload:   `{"contentBlockIndex":2,"start":{"toolUse":{"toolUseId":"t1","name":"echo"}}}`,
	},
	{eventType: "contentBlockDelta", payload: `{"contentBlockIndex":2,"delta":{"toolUse":{"input":"{\"text\":"}}}`},
	{eventType: "contentBlockDelta", payload: `{"contentBlockIndex":2,"delta":{"toolUse":{"input":"\"x\"}"}}}`},
	{eventType: "contentBlockStop", payload: `{"contentBlockIndex":2}`},
	{eventType: "messageStop", payload: `{"stopReason":"tool_use"}`},
	{
		eventType: "metadata",
		payload: `{"usage":{"inputTokens":10,"outputTokens":20,"totalTokens":45,` +
			`"cacheReadInputTokens":5,"cacheWriteInputTokens":10},"metrics":{"latencyMs":1}}`,
	},
}

func TestModel_Stream_claude(t *testing.T) {
	m, got := serve(t, claudeStream...)
	m.ID = "us.anthropic.claude-sonnet-4-5-20250929-v1:0"
	call := ai.ToolCall{ID: "t0", Name: "echo", Args: json.RawMessage(`{"n":12345678901234567890}`)}
	req := ai.ChatRequest{
		Messages: []ai.Message{
			ai.SystemText("be nice"),
			ai.UserText("hi"),
			{Role: ai.RoleAssistant, Provider: testProvider, Content: []ai.Part{
				{Type: ai.PartThinking, Text: "plan", Signature: "S0"},
				{Type: ai.PartToolCall, ToolCall: &call},
			}},
			{Role: ai.RoleTool, ToolCallID: "t0", ToolName: "echo", IsError: true, Content: []ai.Part{ai.TextPart("boom")}},
			ai.UserText("steer"),
		},
		Tools: []ai.ToolDecl{{
			Name: "echo", Description: "Echo.", Schema: json.RawMessage(`{"properties":{"text":{"type":"string"}}}`),
		}},
		Thinking:  ai.ThinkingLow,
		MaxTokens: 1000,
	}
	msg, err := ai.Collect(m.Stream(t.Context(), req))
	if err != nil {
		t.Fatal(err)
	}

	if len(msg.Content) != 3 || msg.Content[0].Type != ai.PartThinking || msg.Content[0].Text != "let me see" ||
		msg.Content[0].Signature != "SIG" || msg.Text() != "Hi" || msg.StopReason != ai.StopToolUse ||
		msg.Provider != testProvider || msg.Model != m.ID {
		t.Fatalf("msg = %+v", msg)
	}
	if c := msg.ToolCalls(); len(c) != 1 || c[0].ID != "t1" || c[0].Name != "echo" || string(c[0].Args) != `{"text":"x"}` {
		t.Fatalf("calls = %+v", c)
	}
	if u := msg.Usage; u.Input != 10 || u.Output != 20 || u.CacheRead != 5 || u.CacheWrite != 10 || u.CostUSD != 50e-6 {
		t.Fatalf("usage = %+v", u)
	}

	if got.path != "/model/us.anthropic.claude-sonnet-4-5-20250929-v1%3A0/converse-stream" || got.auth != "Bearer k" {
		t.Fatalf("path %s auth %q", got.path, got.auth)
	}
	b := got.body
	if jsonString(valueAt(b, "system")) != `[{"text":"be nice"},{"cachePoint":{"type":"default"}}]` {
		t.Errorf("system = %s", jsonString(valueAt(b, "system")))
	}
	if n := len(valueAt(b, "messages").([]any)); n != 3 {
		t.Fatalf("messages = %s", jsonString(valueAt(b, "messages")))
	}
	wantReasoning := `{"reasoningContent":{"reasoningText":{"signature":"S0","text":"plan"}}}`
	if jsonString(valueAt(b, "messages", 1, "content", 0)) != wantReasoning {
		t.Errorf("reasoning = %s", jsonString(valueAt(b, "messages", 1, "content", 0)))
	}
	if !strings.Contains(got.raw, `"input":{"n":12345678901234567890}`) {
		t.Errorf("tool input not exact: %s", got.raw)
	}
	// Tool result first, then the steer text, then a cache point.
	last := jsonString(valueAt(b, "messages", 2, "content"))
	want := `[{"toolResult":{"content":[{"text":"boom"}],"status":"error","toolUseId":"t0"}},` +
		`{"text":"steer"},{"cachePoint":{"type":"default"}}]`
	if last != want {
		t.Errorf("last message = %s\nwant %s", last, want)
	}
	if jsonString(valueAt(b, "messages", 0, "content", 1)) != `{"cachePoint":{"type":"default"}}` {
		t.Errorf("first user message = %s", jsonString(valueAt(b, "messages", 0)))
	}
	schema := jsonString(valueAt(b, "toolConfig", "tools", 0, "toolSpec", "inputSchema", "json"))
	if schema != `{"properties":{"text":{"type":"string"}},"type":"object"}` {
		t.Errorf("tools = %s", jsonString(valueAt(b, "toolConfig")))
	}
	// Claude 4.5 takes a budget; maxTokens stays above it.
	// Claude 4 with tools thinks between tool calls with the beta.
	fields, inference := jsonString(valueAt(b, "additionalModelRequestFields")), jsonString(valueAt(b, "inferenceConfig"))
	wantFields := `{"anthropic_beta":["interleaved-thinking-2025-05-14"],` +
		`"thinking":{"budget_tokens":2048,"display":"summarized","type":"enabled"}}`
	if fields != wantFields || inference != `{"maxTokens":6144}` {
		t.Errorf("fields = %s, inference = %s", fields, inference)
	}
}

func TestModel_Stream_cacheWriteRetention(t *testing.T) {
	metadata := func(details string) streamEvent {
		return streamEvent{
			eventType: "metadata",
			payload: `{"usage":{"inputTokens":10,"outputTokens":20,"totalTokens":40,` +
				`"cacheWriteInputTokens":10` + details + `}}`,
		}
	}
	tests := []struct {
		name      string
		retention cache.Retention
		metadata  streamEvent
		expected  int
	}{
		{
			name:      "reported ttl breakdown",
			retention: cache.Long,
			metadata:  metadata(`,"cacheDetails":[{"inputTokens":6,"ttl":"1h"},{"inputTokens":4,"ttl":"5m"}]`),
			expected:  6,
		},
		{name: "long retention without a breakdown", retention: cache.Long, metadata: metadata(""), expected: 10},
		{name: "short retention without a breakdown", metadata: metadata(""), expected: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, _ := serve(t, streamEvent{eventType: "messageStop", payload: `{"stopReason":"end_turn"}`}, tt.metadata)
			m.ID, m.Cache = claudeID, tt.retention
			m.Pricing = ai.Pricing{CacheWrite: 1, CacheWriteLong: 2}
			msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("hi")}}))
			if err != nil {
				t.Fatal(err)
			}
			u := msg.Usage
			if u.CacheWrite != 10 || u.CacheWriteLong != tt.expected || u.CostUSD != float64(10+tt.expected)/1e6 {
				t.Errorf("usage = %+v, want %d long writes", u, tt.expected)
			}
		})
	}
}

func TestNova(t *testing.T) {
	m, got := serve(t,
		streamEvent{eventType: "contentBlockDelta", payload: `{"contentBlockIndex":0,"delta":{"text":"ok"}}`},
		streamEvent{eventType: "messageStop", payload: `{"stopReason":"max_tokens"}`},
	)
	m.ID = "us.amazon.nova-2-lite-v1:0"
	m.AdditionalFields = map[string]any{"inferenceConfig": map[string]any{"topK": 20}}
	call := ai.ToolCall{ID: "t0", Name: "echo", Args: json.RawMessage(`{}`)}
	msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{
		Messages: []ai.Message{
			ai.UserText("hi"),
			// Thinking from another provider is dropped.
			{Role: ai.RoleAssistant, Provider: "anthropic", Content: []ai.Part{
				{Type: ai.PartThinking, Text: "t", Signature: "S"}, {Type: ai.PartToolCall, ToolCall: &call},
			}},
			{Role: ai.RoleTool, ToolCallID: "t0", ToolName: "echo", Content: []ai.Part{ai.TextPart("r")}},
		},
		Thinking: ai.ThinkingHigh,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if msg.Text() != "ok" || msg.StopReason != ai.StopLength {
		t.Fatalf("msg = %+v", msg)
	}
	b := got.body
	// No tools: no toolConfig, so earlier calls and results become text.
	if valueAt(b, "toolConfig") != nil ||
		!strings.Contains(jsonString(valueAt(b, "messages", 1)), "[called tool echo with {}]") ||
		!strings.Contains(jsonString(valueAt(b, "messages", 2)), "[result of tool echo]\\nr") {
		t.Errorf("messages = %s", jsonString(valueAt(b, "messages")))
	}
	if strings.Contains(jsonString(b), "reasoningContent") || strings.Contains(jsonString(b), "status") {
		t.Errorf("body = %s", jsonString(b))
	}
	wantFields := `{"inferenceConfig":{"topK":20},"reasoningConfig":{"maxReasoningEffort":"high","type":"enabled"}}`
	if jsonString(valueAt(b, "additionalModelRequestFields")) != wantFields {
		t.Errorf("fields = %s", jsonString(valueAt(b, "additionalModelRequestFields")))
	}
	if valueAt(b, "inferenceConfig") != nil {
		t.Errorf("inferenceConfig = %s", jsonString(valueAt(b, "inferenceConfig")))
	}
}

func TestToolChoiceNone(t *testing.T) {
	call := ai.ToolCall{ID: "t0", Name: "echo", Args: json.RawMessage(`{}`)}
	history := []ai.Message{
		ai.UserText("hi"),
		{Role: ai.RoleAssistant, Content: []ai.Part{{Type: ai.PartToolCall, ToolCall: &call}}},
		{Role: ai.RoleTool, ToolCallID: "t0", ToolName: "echo", Content: []ai.Part{ai.TextPart("r")}},
		ai.UserText("answer now"),
	}
	for name, tc := range map[string]struct {
		msgs       []ai.Message
		toolConfig string
	}{
		// Converse has no "none" choice: without tool blocks to replay, no
		// tools are sent at all.
		"no tool blocks": {msgs: []ai.Message{ai.UserText("hi")}, toolConfig: "null"},
		// The API requires the tools to replay tool blocks: they are kept,
		// with the automatic choice, and the blocks stay blocks (the prompt
		// cache is unchanged).
		"tool blocks": {
			msgs:       history,
			toolConfig: `{"tools":[{"toolSpec":{"inputSchema":{"json":{"type":"object"}},"name":"echo"}}]}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			m, got := serve(t, streamEvent{eventType: "messageStop", payload: `{"stopReason":"end_turn"}`})
			m.ID = "global.anthropic.claude-sonnet-4-6"
			if _, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{
				Messages:   tc.msgs,
				Tools:      []ai.ToolDecl{{Name: "echo"}},
				ToolChoice: ai.ToolChoice{Mode: ai.ToolChoiceNone},
			})); err != nil {
				t.Fatal(err)
			}
			if s := jsonString(valueAt(got.body, "toolConfig")); s != tc.toolConfig {
				t.Errorf("toolConfig = %s, want %s", s, tc.toolConfig)
			}
			if len(tc.msgs) > 1 && valueAt(got.body, "messages", 1, "content", 0, "toolUse") == nil {
				t.Errorf("messages = %s", jsonString(valueAt(got.body, "messages")))
			}
		})
	}
}

func TestNoCacheForOtherModels(t *testing.T) {
	m, got := serve(t, streamEvent{eventType: "messageStop", payload: `{"stopReason":"end_turn"}`})
	m.ID = "meta.llama3-3-70b-instruct-v1:0"
	if _, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{
		Messages: []ai.Message{ai.SystemText("s"), ai.UserText("hi")},
	})); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(jsonString(got.body), "cachePoint") || valueAt(got.body, "additionalModelRequestFields") != nil {
		t.Fatalf("body = %s", jsonString(got.body))
	}
}

func TestErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		events []streamEvent
		want   error
	}{
		"overflow exception": {
			events: []streamEvent{{
				eventType: "!validationException",
				payload:   `{"message":"Input is too long for requested model."}`,
			}},
			want: ai.ErrContextOverflow,
		},
		"truncated": {
			events: []streamEvent{{
				eventType: "contentBlockDelta",
				payload:   `{"contentBlockIndex":0,"delta":{"text":"Hel"}}`,
			}},
			want: ai.ErrIncomplete,
		},
		"throttled": {
			events: []streamEvent{{
				eventType: "!throttlingException",
				payload:   `{"message":"Too many tokens, please wait before trying again."}`,
			}},
			want: ai.ErrTransient,
		},
	} {
		t.Run(name, func(t *testing.T) {
			m, _ := serve(t, tc.events...)
			m.ID = "x"
			_, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}))
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestRequestError(t *testing.T) {
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Amzn-Errortype", "ValidationException")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"message":"prompt is too long: 250000 tokens > 200000 maximum"}`)
	}))
	defer srv.Close()
	m := &Model{
		Provider: testProvider, ID: "x", APIKey: "k", BaseURL: srv.URL, HTTPClient: srv.Client(),
		Config: &aws.Config{Region: "us-east-1"},
	}
	_, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}))
	wantPrefix := "ai: context overflow: " + testProvider + ": "
	if !errors.Is(err, ai.ErrContextOverflow) || !strings.HasPrefix(err.Error(), wantPrefix) {
		t.Fatalf("err = %v", err)
	}
	m = &Model{ID: "x", APIKey: "k", BaseURL: srv.URL, HTTPClient: srv.Client(), Config: &aws.Config{Region: "us-east-1"}}
	if _, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{})); err == nil {
		t.Fatal("no error without Provider")
	}
}

// An error the service reported is an ai.APIError: a reply with the wait
// it asked for, and an exception in the stream without a status.
func TestAPIError(t *testing.T) {
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Amzn-Errortype", "ThrottlingException")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "3")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"message":"Too many requests, please wait before trying again."}`)
	}))
	defer srv.Close()
	m := &Model{
		Provider: testProvider, ID: "x", APIKey: "k", BaseURL: srv.URL, HTTPClient: srv.Client(),
		Config: &aws.Config{Region: "us-east-1"},
	}
	_, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}))
	apiErr, ok := errors.AsType[*ai.APIError](err)
	if !ok || !errors.Is(err, ai.ErrTransient) {
		t.Fatalf("err = %v, want a transient ai.APIError", err)
	}
	want := ai.APIError{
		Provider: testProvider, Status: http.StatusTooManyRequests, Code: "ThrottlingException",
		Message: "Too many requests, please wait before trying again.", RetryAfter: 3 * time.Second,
	}
	got := *apiErr
	got.Err = nil
	if apiErr.Err == nil || got != want {
		t.Errorf("APIError = %+v, want %+v and the SDK's error", *apiErr, want)
	}

	m, _ = serve(t, streamEvent{eventType: "!throttlingException", payload: `{"message":"slow down"}`})
	m.ID = "x"
	_, err = ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}))
	apiErr, ok = errors.AsType[*ai.APIError](err)
	if !ok || apiErr.Status != 0 || apiErr.Code != "ThrottlingException" || apiErr.Message != "slow down" {
		t.Errorf("err = %v, want an ai.APIError for the exception", err)
	}
}

// A call is one attempt, whatever the AWS configuration says; only Options
// turn the SDK's retries on.
func TestRetries(t *testing.T) {
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "")
	standard := func() aws.Retryer {
		return retry.NewStandard(func(so *retry.StandardOptions) { so.Backoff = retry.BackoffDelayerFunc(noDelay) })
	}
	for _, tc := range []struct {
		name    string
		config  aws.Config
		options func(*bedrockruntime.Options)
		want    int
	}{
		{name: "sdk default", want: 1},
		{name: "config max attempts", config: aws.Config{RetryMaxAttempts: 3}, want: 1},
		{name: "config retryer", config: aws.Config{Retryer: standard}, want: 1},
		{
			name:    "options retryer",
			options: func(o *bedrockruntime.Options) { o.Retryer = standard() },
			want:    retry.DefaultMaxAttempts,
		},
		{
			name:    "options max attempts",
			config:  aws.Config{Retryer: standard},
			options: func(o *bedrockruntime.Options) { o.RetryMaxAttempts = 2 },
			want:    2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("X-Amzn-Errortype", "ServiceUnavailableException")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"message":"busy"}`)
			}))
			defer srv.Close()
			tc.config.Region = "us-east-1"
			m := &Model{
				Provider: testProvider, ID: "x", APIKey: "k", BaseURL: srv.URL, HTTPClient: srv.Client(), Config: &tc.config,
			}
			if tc.options != nil {
				m.Options = append(m.Options, tc.options)
			}
			_, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}))
			if !errors.Is(err, ai.ErrTransient) || int(requests.Load()) != tc.want {
				t.Fatalf("err = %v after %d requests, want %d", err, requests.Load(), tc.want)
			}
		})
	}
}

func noDelay(int, error) (time.Duration, error) { return 0, nil }

func TestBreak(t *testing.T) {
	m, _ := serve(t, claudeStream...)
	m.ID = "x"
	var n int
	for _, err := range m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}) {
		if err != nil {
			t.Fatal(err)
		}
		if n++; n == 2 {
			break
		}
	}
}

func TestToolIDsAndBlankText(t *testing.T) {
	m, got := serve(t, streamEvent{eventType: "messageStop", payload: `{"stopReason":"end_turn"}`})
	m.ID = "us.amazon.nova-pro-v1:0"
	call := ai.ToolCall{ID: "functions.bash:0", Name: "bash", Args: json.RawMessage(`{}`)}
	if _, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{
		Messages: []ai.Message{
			ai.UserText("go"),
			{Role: ai.RoleAssistant, Content: []ai.Part{ai.TextPart(" "), {Type: ai.PartToolCall, ToolCall: &call}}},
			{Role: ai.RoleTool, ToolCallID: "functions.bash:0", Content: []ai.Part{ai.TextPart("\t")}},
		},
		Tools: []ai.ToolDecl{{Name: "bash"}},
	})); err != nil {
		t.Fatal(err)
	}
	if strings.Count(got.raw, `"functions_bash_0"`) != 2 || strings.Contains(got.raw, "functions.bash") {
		t.Errorf("tool ids not normalized: %s", got.raw)
	}
	if strings.Contains(got.raw, `{"text":" "}`) || !strings.Contains(got.raw, `"(no output)"`) {
		t.Errorf("blank text sent: %s", got.raw)
	}
}

func TestClaudeReplayAndCache(t *testing.T) {
	m, got := serve(t, streamEvent{eventType: "messageStop", payload: `{"stopReason":"end_turn"}`})
	m.ID, m.Cache = "us.anthropic.claude-sonnet-4-5-20250929-v1:0", cache.Long
	img := ai.Part{Type: ai.PartImage, MediaType: "image/png", Data: []byte("x")}
	call := ai.ToolCall{ID: "t0", Name: "shot", Args: json.RawMessage(`{}`)}
	if _, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{
		Messages: []ai.Message{
			ai.SystemText("s"),
			ai.UserText("hi"),
			{Role: ai.RoleAssistant, Provider: testProvider, Content: []ai.Part{
				{Type: ai.PartThinking, Text: "cut short"}, // no signature
				{Type: ai.PartThinking, Text: "other api", Signature: `{"type":"reasoning","id":"rs"}`},
				{Type: ai.PartToolCall, ToolCall: &call},
			}},
			{
				Role: ai.RoleTool, ToolCallID: "t0", ToolName: "shot", IsError: true,
				Content: []ai.Part{ai.TextPart("failed"), img},
			},
		},
		Tools: []ai.ToolDecl{{Name: "shot"}},
	})); err != nil {
		t.Fatal(err)
	}
	b := got.body
	first := jsonString(valueAt(b, "messages", 1, "content", 0))
	if first != `{"text":"cut short"}` || strings.Contains(got.raw, "other api") {
		t.Errorf("assistant = %s", jsonString(valueAt(b, "messages", 1)))
	}
	last := jsonString(valueAt(b, "messages", 2, "content"))
	wantStart := `[{"toolResult":{"content":[{"text":"failed"},{"text":"(image attached after the tool results)"}]`
	wantEnd := `{"image":{"format":"png","source":{"bytes":"eA=="}}},{"cachePoint":{"ttl":"1h","type":"default"}}]`
	if !strings.HasPrefix(last, wantStart) || !strings.Contains(last, wantEnd) {
		t.Errorf("tool results = %s", last)
	}
	if jsonString(valueAt(b, "system", 1)) != `{"cachePoint":{"ttl":"1h","type":"default"}}` {
		t.Errorf("system = %s", jsonString(valueAt(b, "system")))
	}
}

func TestGPTAndOtherModels(t *testing.T) {
	for id, want := range map[string]string{
		"openai.gpt-oss-120b-1:0": `{"reasoning_effort":"low"}`,
		"openai.gpt-5.5":          `{"reasoning":{"effort":"low"}}`,
	} {
		m, got := serve(t, streamEvent{eventType: "messageStop", payload: `{"stopReason":"end_turn"}`})
		m.ID, m.TextOnly = id, true
		img := ai.Part{Type: ai.PartImage, MediaType: "image/png", Data: []byte("x")}
		if _, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{
			Messages: []ai.Message{
				{Role: ai.RoleUser, Content: []ai.Part{img, ai.TextPart("hi")}},
				// Reasoning of other models is replayed without a signature.
				{Role: ai.RoleAssistant, Provider: testProvider, Content: []ai.Part{
					{Type: ai.PartThinking, Text: "plan"}, ai.TextPart("a"),
				}},
				ai.UserText("more"),
			},
			Thinking: ai.ThinkingOff,
		})); err != nil {
			t.Fatal(err)
		}
		if f := jsonString(valueAt(got.body, "additionalModelRequestFields")); f != want {
			t.Errorf("%s: fields = %s, want %s", id, f, want)
		}
		reasoning := jsonString(valueAt(got.body, "messages", 1, "content", 0))
		if reasoning != `{"reasoningContent":{"reasoningText":{"text":"plan"}}}` || strings.Contains(got.raw, `"image"`) {
			t.Errorf("%s: messages = %s", id, jsonString(valueAt(got.body, "messages")))
		}
	}
}

func TestMaxImages(t *testing.T) {
	m, got := serve(t, streamEvent{eventType: "messageStop", payload: `{"stopReason":"end_turn"}`})
	m.ID, m.Compat.MaxImages = "us.amazon.nova-pro-v1:0", 1
	img := ai.Part{Type: ai.PartImage, MediaType: "image/png", Data: []byte("x")}
	if _, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{
		{Role: ai.RoleUser, Content: []ai.Part{img, ai.TextPart("old")}},
		{Role: ai.RoleAssistant, Content: []ai.Part{ai.TextPart("ok")}},
		{Role: ai.RoleUser, Content: []ai.Part{img, ai.TextPart("new")}},
	}})); err != nil {
		t.Fatal(err)
	}
	if strings.Count(got.raw, `"image"`) != 1 || !strings.Contains(got.raw, "too many images") {
		t.Fatalf("messages = %s", got.raw)
	}
}

func TestStopErrorsAndRegion(t *testing.T) {
	// Guardrails and content filters refuse; other unknown stops are plain
	// errors.
	for reason, isRefusal := range map[string]bool{
		"guardrail_intervened": true,
		"content_filtered":     true,
		"some_new_reason":      false,
	} {
		m, _ := serve(t,
			streamEvent{eventType: "contentBlockDelta", payload: `{"contentBlockIndex":0,"delta":{"text":"x"}}`},
			streamEvent{eventType: "messageStop", payload: `{"stopReason":"` + reason + `"}`},
		)
		m.ID = "x"
		msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}))
		if err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("%s: err = %v", reason, err)
		}
		if errors.Is(err, ai.ErrRefused) != isRefusal || errors.Is(err, ai.ErrTransient) {
			t.Errorf("%s: err = %v, want refused %t and not transient", reason, err, isRefusal)
		}
		if msg.Text() != "x" || msg.Provider != testProvider || msg.Model != "x" {
			t.Errorf("%s: msg = %+v", reason, msg)
		}
	}

	// An inference profile ARN sets the region.
	m, got := serve(t, streamEvent{eventType: "messageStop", payload: `{"stopReason":"end_turn"}`})
	m.ID = "arn:aws:bedrock:eu-west-3:123456789012:application-inference-profile/abc"
	m.BaseURL = ""
	m.Options = []func(*bedrockruntime.Options){func(o *bedrockruntime.Options) {
		if o.Region != "eu-west-3" {
			t.Errorf("region = %s", o.Region)
		}
		o.BaseEndpoint = aws.String(got.url)
	}}
	if _, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}})); err != nil {
		t.Fatal(err)
	}
}

// An invalid request fails before anything is sent.
func TestModel_Stream_invalidRequest(t *testing.T) {
	m, got := serve(t, streamEvent{eventType: "messageStop", payload: `{"stopReason":"end_turn"}`})
	m.ID = "x"
	req := ai.ChatRequest{
		Messages:   []ai.Message{ai.UserText("x")},
		ToolChoice: ai.ToolChoice{Mode: ai.ToolChoiceNamed, Name: "missing"},
	}

	_, err := ai.Collect(m.Stream(t.Context(), req))

	if err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("err = %v, want the request's error", err)
	}
	if got.path != "" {
		t.Errorf("sent a request to %s", got.path)
	}
}
