package openaicompletions

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/xlanstar/harness/ai"
)

// requestBody returns the JSON request body for req, served as
// testProvider unless m names another provider.
func requestBody(t *testing.T, m *Model, req ai.ChatRequest) map[string]any {
	t.Helper()
	if m.Provider == "" {
		m.Provider = testProvider
	}
	b, err := json.Marshal(m.convert(req))
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestToolSchemaType(t *testing.T) {
	w := requestBody(t, &Model{ID: "x"}, ai.ChatRequest{Tools: []ai.ToolDecl{
		{Name: "untyped", Schema: json.RawMessage(`{"properties":{"a":{"type":"string"}}}`)},
	}})
	params := w["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)
	if params["type"] != "object" || params["properties"] == nil {
		t.Fatalf("parameters = %v", params)
	}
}

func TestToolResultImages(t *testing.T) {
	img := ai.Part{Type: ai.PartImage, URL: "https://x/a.png"}
	c1 := ai.ToolCall{ID: "c1", Name: "shot", Args: json.RawMessage(`{}`)}
	c2 := ai.ToolCall{ID: "c2", Name: "shot", Args: json.RawMessage(`{}`)}
	w := requestBody(t, &Model{ID: "x"}, ai.ChatRequest{Messages: []ai.Message{
		ai.UserText("look"),
		{Role: ai.RoleAssistant, Content: []ai.Part{
			{Type: ai.PartToolCall, ToolCall: &c1},
			{Type: ai.PartToolCall, ToolCall: &c2},
		}},
		{Role: ai.RoleTool, ToolCallID: "c1", Content: []ai.Part{img}},
		{Role: ai.RoleTool, ToolCallID: "c2", Content: []ai.Part{ai.TextPart("no image")}},
		ai.UserText("next"),
	}})
	msgs := w["messages"].([]any)
	var roles []string
	for _, m := range msgs {
		roles = append(roles, m.(map[string]any)["role"].(string))
	}
	if got := len(roles); got != 6 ||
		roles[2] != "tool" || roles[3] != "tool" ||
		roles[4] != "user" || roles[5] != "user" {
		t.Fatalf("roles = %v", roles)
	}
	if c := msgs[2].(map[string]any)["content"]; c != "(images follow)" {
		t.Fatalf("tool content = %v", c)
	}
	parts := msgs[4].(map[string]any)["content"].([]any)
	if len(parts) != 2 || parts[1].(map[string]any)["image_url"].(map[string]any)["url"] != img.URL {
		t.Fatalf("image message = %v", parts)
	}
}

func TestMaxImages(t *testing.T) {
	img := ai.Part{Type: ai.PartImage, URL: "https://x/a.png"}
	w := requestBody(t, &Model{ID: "x", Compat: Compat{MaxImages: 1}}, ai.ChatRequest{Messages: []ai.Message{
		{Role: ai.RoleUser, Content: []ai.Part{img, ai.TextPart("old")}},
		{Role: ai.RoleUser, Content: []ai.Part{img, ai.TextPart("new")}},
	}})
	got := jsonString(w["messages"])
	if strings.Count(got, `"type":"image_url"`) != 1 || !strings.Contains(got, "too many images") {
		t.Fatalf("messages = %s", got)
	}
}

func TestDocuments(t *testing.T) {
	pdf := ai.Part{Type: ai.PartDocument, MediaType: "application/pdf", Data: []byte("x"), Name: "q3.pdf"}
	call := ai.ToolCall{ID: "c1", Name: "fetch", Args: json.RawMessage(`{}`)}
	req := ai.ChatRequest{Messages: []ai.Message{
		{Role: ai.RoleUser, Content: []ai.Part{
			pdf, {Type: ai.PartDocument, MediaType: "application/pdf", URL: "https://x/a.pdf"}, ai.TextPart("compare"),
		}},
		{Role: ai.RoleAssistant, Content: []ai.Part{{Type: ai.PartToolCall, ToolCall: &call}}},
		{Role: ai.RoleTool, ToolCallID: "c1", Content: []ai.Part{pdf}},
	}}

	got := jsonString(requestBody(t, &Model{ID: "x", Documents: true}, req)["messages"])
	for _, want := range []string{
		`{"file":{"file_data":"data:application/pdf;base64,eA==","filename":"q3.pdf"},"type":"file"}`,
		`{"text":"(document \"https://x/a.pdf\" omitted: the API takes inline documents only)","type":"text"}`,
		`"content":"(document \"q3.pdf\" omitted: tool results take text and images only)"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}

	// Compatible servers take no files by default.
	got = jsonString(requestBody(t, &Model{ID: "x"}, req)["messages"])
	note := `"content":"(document \"q3.pdf\" omitted: model does not support documents)`
	if strings.Contains(got, `"type":"file"`) || !strings.Contains(got, note) {
		t.Errorf("messages = %s", got)
	}
}

func TestReasoningEffort(t *testing.T) {
	for _, tc := range []struct {
		id      string
		efforts map[ai.Thinking]string
		t       ai.Thinking
		want    any
	}{
		{id: "gpt-5.5", t: ai.ThinkingOff, want: "none"},
		{id: "gpt-5-mini", t: ai.ThinkingOff, want: "minimal"},
		{id: "o4-mini", t: ai.ThinkingOff, want: "low"},
		{id: "gpt-6-astra", t: ai.ThinkingOff, want: "low"},
		{id: "gpt-5.5", t: ai.ThinkingHigh, want: "high"},
		{id: "gpt-5.5", t: ai.ThinkingDefault},
		{id: "x", efforts: map[ai.Thinking]string{ai.ThinkingOff: "minimal"}, t: ai.ThinkingOff, want: "minimal"},
		{id: "x", efforts: map[ai.Thinking]string{ai.ThinkingLow: ""}, t: ai.ThinkingLow},
		{id: "gpt-5.5", t: ai.ThinkingMax, want: "xhigh"},
		{id: "gpt-6-astra", t: ai.ThinkingMax, want: "max"},
		{id: "gpt-5.1", t: ai.ThinkingMinimal, want: "low"},
		{id: "o3", t: ai.ThinkingXHigh, want: "high"},
		// A compatible server's model gets the level's name.
		{id: "deepseek-v4", t: ai.ThinkingMax, want: "max"},
	} {
		m := &Model{ID: tc.id, Reasoning: true, Efforts: tc.efforts}
		if got := requestBody(t, m, ai.ChatRequest{Thinking: tc.t})["reasoning_effort"]; got != tc.want {
			t.Errorf("%s %q: reasoning_effort = %v, want %v", tc.id, tc.t, got, tc.want)
		}
	}
}

func TestSameIndexParallelCalls(t *testing.T) {
	srv := serve(t, `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"x","arguments":"{\"v\":1}"}}]}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"a","function":{"arguments":""}}]}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"b","function":{"name":"y","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}

`)
	msg, err := collect(t, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	c := msg.ToolCalls()
	if len(c) != 2 || c[0].ID != "a" || string(c[0].Args) != `{"v":1}` || c[1].ID != "b" || c[1].Name != "y" {
		t.Fatalf("calls = %+v", c)
	}
}

func TestCompatibleOverflow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"the request exceeds the available context size, try increasing it"}}`)
	}))
	defer srv.Close()
	_, err := collect(t, srv.URL)
	if !errors.Is(err, ai.ErrContextOverflow) {
		t.Fatalf("err = %v", err)
	}
}

// OpenRouter streams reasoning_details in fragments, reports cache writes
// and the cost, and needs the details back on the next request.
func TestOpenRouterReasoningDetails(t *testing.T) {
	srv := serve(t, `: OPENROUTER PROCESSING

data: {"model":"google/gemini-3-pro","choices":[{"index":0,"delta":{"reasoning":"Let ","reasoning_details":[{"type":"reasoning.text","text":"Let ","format":"google-gemini-v1","index":0}]}}]}

data: {"choices":[{"index":0,"delta":{"reasoning":"me see","reasoning_details":[{"type":"reasoning.text","text":"me see","index":0}]}}]}

data: {"choices":[{"index":0,"delta":{"reasoning_details":[{"type":"reasoning.text","text":"","signature":"SIG","index":0},{"type":"reasoning.encrypted","data":"ENC","id":"tool_1","format":"google-gemini-v1","index":1}]}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"tool_1","function":{"name":"x","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}

data: {"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":7,"cost":0.0042,"prompt_tokens_details":{"cached_tokens":60,"cache_write_tokens":30},"completion_tokens_details":{"reasoning_tokens":4}}}

data: [DONE]

`)
	m := &Model{
		APIKey: "k", BaseURL: srv.URL, ID: "google/gemini-3-pro", Provider: "openrouter", Pricing: ai.Pricing{Input: 1000},
		Compat: Compat{ReportsCost: true},
	}
	msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if u := msg.Usage; u.Input != 10 || u.CacheRead != 60 || u.CacheWrite != 30 ||
		u.Output != 7 || u.Reasoning != 4 || u.CostUSD != 0.0042 {
		t.Fatalf("usage = %+v", u)
	}
	think := msg.Content[0]
	if think.Type != ai.PartThinking || think.Text != "Let me see" {
		t.Fatalf("thinking = %+v", think)
	}
	var details []map[string]any
	if err := json.Unmarshal([]byte(think.Signature), &details); err != nil {
		t.Fatalf("signature %q: %v", think.Signature, err)
	}
	if len(details) != 2 || details[0]["text"] != "Let me see" || details[0]["signature"] != "SIG" ||
		details[0]["format"] != "google-gemini-v1" || details[1]["data"] != "ENC" || details[1]["id"] != "tool_1" {
		t.Fatalf("details = %v", details)
	}

	// Replayed to the same provider, dropped for another one.
	history := []ai.Message{ai.UserText("go"), msg}
	assistant := func(m *Model) map[string]any {
		return requestBody(t, m, ai.ChatRequest{Messages: history})["messages"].([]any)[1].(map[string]any)
	}
	got, _ := json.Marshal(assistant(m)["reasoning_details"])
	want, _ := json.Marshal(details)
	if string(got) != string(want) {
		t.Fatalf("replayed = %s, want %s", got, want)
	}
	if d, ok := assistant(&Model{ID: "gpt"})["reasoning_details"]; ok {
		t.Fatalf("replayed to another provider: %v", d)
	}
}

// The compat OpenRouter needs for Anthropic models (see package openrouter).
func TestOpenRouterCompat(t *testing.T) {
	m := &Model{
		ID: "anthropic/claude-sonnet-4.6", Provider: "openrouter", BaseURL: "https://openrouter.ai/api/v1", Reasoning: true,
		Compat: Compat{DeveloperRole: true, Thinking: ThinkingFormatReasoning, CacheControl: true, ReportsCost: true},
	}
	call := ai.ToolCall{ID: "c1", Name: "t", Args: json.RawMessage(`{}`)}
	w := requestBody(t, m, ai.ChatRequest{
		Messages: []ai.Message{
			ai.SystemText("sys"),
			ai.UserText("hi"),
			{Role: ai.RoleAssistant, Content: []ai.Part{{Type: ai.PartToolCall, ToolCall: &call}}},
			{Role: ai.RoleTool, ToolCallID: "c1", Content: []ai.Part{ai.TextPart("r")}},
		},
		Tools:    []ai.ToolDecl{{Name: "t"}},
		Thinking: ai.ThinkingOff,
	})
	cc := `"cache_control":{"type":"ephemeral"}`
	msgs := w["messages"].([]any)
	wantSystem := `{"content":[{"cache_control":{"type":"ephemeral"},"text":"sys","type":"text"}],"role":"developer"}`
	if m := jsonString(msgs[0]); m != wantSystem {
		t.Errorf("system = %s", m)
	}
	if m := jsonString(msgs[3]); !strings.Contains(m, cc) || strings.Contains(jsonString(msgs[1]), cc) {
		t.Errorf("last message = %s", m)
	}
	if !strings.Contains(jsonString(w["tools"]), cc) {
		t.Errorf("tools = %s", jsonString(w["tools"]))
	}
	if jsonString(w["reasoning"]) != `{"effort":"none"}` || w["reasoning_effort"] != nil {
		t.Errorf("body = %s", jsonString(w))
	}
	// OpenRouter's efforts stop at xhigh; minimal goes through for it to map.
	for level, want := range map[ai.Thinking]string{
		ai.ThinkingMax:     `{"effort":"xhigh"}`,
		ai.ThinkingXHigh:   `{"effort":"xhigh"}`,
		ai.ThinkingMinimal: `{"effort":"minimal"}`,
	} {
		if got := jsonString(requestBody(t, m, ai.ChatRequest{Thinking: level})["reasoning"]); got != want {
			t.Errorf("%s: reasoning = %s, want %s", level, got, want)
		}
	}
	m.Efforts = map[ai.Thinking]string{ai.ThinkingMax: "max"}
	got := jsonString(requestBody(t, m, ai.ChatRequest{Thinking: ai.ThinkingMax})["reasoning"])
	if got != `{"effort":"max"}` {
		t.Errorf("overridden max: reasoning = %s", got)
	}
}

func TestNoThinkingWhenToolForced(t *testing.T) {
	tools := []ai.ToolDecl{{Name: "t", Schema: json.RawMessage(`{"type":"object"}`)}}
	efforts := map[ai.Thinking]string{ai.ThinkingOff: "none"}
	for _, tc := range []struct {
		name     string
		compat   Compat
		choice   ai.ToolChoice
		thinking ai.Thinking
		want     any
	}{
		{
			name:     "required call turns thinking off",
			compat:   Compat{NoThinkingWhenToolForced: true},
			choice:   ai.ToolChoice{Mode: ai.ToolChoiceRequired},
			thinking: ai.ThinkingHigh,
			want:     "none",
		},
		{
			name:     "named call turns the default thinking off",
			compat:   Compat{NoThinkingWhenToolForced: true},
			choice:   ai.ToolChoice{Mode: ai.ToolChoiceNamed, Name: "t"},
			thinking: ai.ThinkingDefault,
			want:     "none",
		},
		{
			name:     "auto keeps thinking",
			compat:   Compat{NoThinkingWhenToolForced: true},
			thinking: ai.ThinkingHigh,
			want:     "high",
		},
		{
			name:     "without the quirk thinking stays",
			choice:   ai.ToolChoice{Mode: ai.ToolChoiceRequired},
			thinking: ai.ThinkingHigh,
			want:     "high",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Model{ID: "x", Reasoning: true, Efforts: efforts, Compat: tc.compat}
			req := ai.ChatRequest{Tools: tools, ToolChoice: tc.choice, Thinking: tc.thinking}
			if got := requestBody(t, m, req)["reasoning_effort"]; got != tc.want {
				t.Errorf("reasoning_effort = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCompatQuirks(t *testing.T) {
	m := &Model{ID: "x", Provider: "local", BaseURL: "http://x", Reasoning: true, Compat: Compat{
		LegacyMaxTokens: true, ToolResultName: true, AssistantAfterToolResult: true,
		ThinkingAsText: true, NoStreamUsage: true,
	}}
	call := ai.ToolCall{ID: "c1", Name: "t", Args: json.RawMessage(`{}`)}
	w := requestBody(t, m, ai.ChatRequest{MaxTokens: 100, Messages: []ai.Message{
		ai.UserText("hi"),
		{Role: ai.RoleAssistant, Content: []ai.Part{
			{Type: ai.PartThinking, Text: "hmm"},
			{Type: ai.PartToolCall, ToolCall: &call},
		}},
		{Role: ai.RoleTool, ToolCallID: "c1", ToolName: "t", Content: []ai.Part{ai.TextPart("r")}},
		ai.UserText("next"),
	}})
	if w["max_tokens"] != 100.0 || w["max_completion_tokens"] != nil || w["stream_options"] != nil {
		t.Errorf("body = %s", jsonString(w))
	}
	got := jsonString(w["messages"])
	for _, want := range []string{
		`"content":[{"text":"hmm","type":"text"}]`,
		`{"content":"r","name":"t","role":"tool","tool_call_id":"c1"}`,
		`{"content":"I have processed the tool results.","role":"assistant"},{"content":"next","role":"user"}`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("messages lack %s: %s", want, got)
		}
	}
}

func TestReasoningFieldReplay(t *testing.T) {
	srv := serve(t, `data: {"choices":[{"index":0,"delta":{"reasoning_content":"hmm","reasoning":"hmm"}}]}

data: {"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}

`)
	m := &Model{
		BaseURL:   srv.URL,
		ID:        "deepseek",
		Provider:  "local",
		Reasoning: true,
		Compat:    Compat{EmptyReasoningContent: true},
	}
	msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	// One reasoning field read, its name kept to replay the text in it.
	if think := msg.Content[0]; think.Text != "hmm" || think.Signature != "reasoning_content" {
		t.Fatalf("thinking = %+v", think)
	}
	req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("q"), msg, ai.AssistantText("plain")}}
	a := requestBody(t, m, req)["messages"].([]any)
	wantReplayed := `{"content":"ok","reasoning_content":"hmm","role":"assistant"}`
	wantPlain := `{"content":"plain","reasoning_content":"","role":"assistant"}`
	if jsonString(a[1]) != wantReplayed || jsonString(a[2]) != wantPlain {
		t.Fatalf("replay = %s", jsonString(a))
	}
}

func TestModel_toolID(t *testing.T) {
	m := &Model{ID: "x", Compat: Compat{MaxToolIDLength: 40}}
	long := "call_" + strings.Repeat("a", 30) + "|fc_" + strings.Repeat("b+/", 150)
	for id, want := range map[string]string{
		"call_1|fc_1":           "call_1_fc_1",
		"toolu_01":              "toolu_01",
		strings.Repeat("x", 50): strings.Repeat("x", 40),
	} {
		if got := m.toolID(id); got != want {
			t.Errorf("toolID(%q) = %q, want %q", id, got, want)
		}
	}
	if got := m.toolID(long); len(got) != 40 || !strings.HasPrefix(got, "call_aaa") || got == m.toolID(long+"c") {
		t.Errorf("toolID(long) = %q", got)
	}
	// An empty call part must not panic.
	if got := m.toolID("|fc_" + strings.Repeat("b", 50)); len(got) > 40 || !strings.HasPrefix(got, "call_") {
		t.Errorf("toolID(empty call) = %q", got)
	}
	// Without a limit, only Responses API IDs are shortened.
	m.Compat = Compat{}
	if id := strings.Repeat("x", 50); m.toolID(id) != id || len(m.toolID(long)) != 40 {
		t.Errorf("toolID without a limit = %q", m.toolID(id))
	}
}

func TestFinishReasons(t *testing.T) {
	for finish, want := range map[string]ai.StopReason{"stop": ai.StopEnd, "length": ai.StopLength, "eos": ai.StopEnd} {
		srv := serve(t, `data: {"choices":[{"index":0,"delta":{"content":"x"},"finish_reason":"`+finish+`"}]}`+"\n\n")
		msg, err := collect(t, srv.URL)
		if err != nil || msg.StopReason != want {
			t.Errorf("%s: %v, %v", finish, msg.StopReason, err)
		}
	}
	// Refusals and the content filter refuse: sending the request again
	// gets the same answer. Error stops may not happen again.
	for name, tc := range map[string]struct {
		delta, finish          string
		isRefusal, isTransient bool
	}{
		"content filter": {delta: `{"content":"x"}`, finish: "content_filter", isRefusal: true},
		"refusal":        {delta: `{"refusal":"x"}`, finish: "stop", isRefusal: true},
		"network error":  {delta: `{"content":"x"}`, finish: "network_error", isTransient: true},
		"insufficient system resource": {
			delta: `{"content":"x"}`, finish: "insufficient_system_resource", isTransient: true,
		},
		"aborted": {delta: `{"content":"x"}`, finish: "aborted", isTransient: true},
	} {
		event := `data: {"model":"m-1","choices":[{"index":0,"delta":` + tc.delta + `,"finish_reason":"` + tc.finish + `"}]}`
		srv := serve(t, event+"\n\n")
		msg, err := collect(t, srv.URL)
		isRefused, isTransient := errors.Is(err, ai.ErrRefused), errors.Is(err, ai.ErrTransient)
		if err == nil || isRefused != tc.isRefusal || isTransient != tc.isTransient {
			t.Errorf("%s: err = %v, want refused %t, transient %t", name, err, tc.isRefusal, tc.isTransient)
		}
		if msg.Text() != "x" || msg.Provider != testProvider || msg.Model != "m-1" {
			t.Errorf("%s: msg = %+v", name, msg)
		}
	}
	// A call ended with "stop" still runs.
	srv := serve(t, `data: {"choices":[{"index":0,`+
		`"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"x","arguments":"{}"}}]},`+
		`"finish_reason":"stop"}]}`+"\n\n")
	if msg, err := collect(t, srv.URL); err != nil || msg.StopReason != ai.StopToolUse {
		t.Errorf("stop with calls: %v, %v", msg.StopReason, err)
	}
}

func TestOtherProvider(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "openai-secret")
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"x"},"finish_reason":"stop"}]}`+"\n\n")
	}))
	defer srv.Close()
	m := &Model{BaseURL: srv.URL, Provider: "ollama"}
	if _, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{})); err != nil {
		t.Fatal(err)
	}
	if auth != "" {
		t.Fatalf("Authorization = %q", auth)
	}
	if _, err := ai.Collect((&Model{Provider: "ollama"}).Stream(t.Context(), ai.ChatRequest{})); err == nil {
		t.Fatal("no error without BaseURL")
	}
	if _, err := ai.Collect((&Model{BaseURL: srv.URL}).Stream(t.Context(), ai.ChatRequest{})); err == nil {
		t.Fatal("no error without Provider")
	}
}

func jsonString(v any) string { b, _ := json.Marshal(v); return string(b) }

// The bridge message is not shared between requests: marking it as a
// cache breakpoint in one request must not mark it in the next.
func TestBridgeMessageNotShared(t *testing.T) {
	m := &Model{ID: "x", Compat: Compat{AssistantAfterToolResult: true, CacheControl: true}}
	call := ai.ToolCall{ID: "c1", Name: "t", Args: json.RawMessage(`{}`)}
	afterToolResult := func(last ai.Message) ai.ChatRequest {
		return ai.ChatRequest{Messages: []ai.Message{
			ai.UserText("hi"),
			{Role: ai.RoleAssistant, Content: []ai.Part{{Type: ai.PartToolCall, ToolCall: &call}}},
			{Role: ai.RoleTool, ToolCallID: "c1", Content: []ai.Part{ai.TextPart("r")}},
			last,
		}}
	}
	// An image-only user message has no text to mark: the bridge before it
	// is marked.
	imageOnly := ai.Message{Role: ai.RoleUser, Content: []ai.Part{{Type: ai.PartImage, URL: "https://x/a.png"}}}
	marked := `{"content":[{"cache_control":{"type":"ephemeral"},` +
		`"text":"I have processed the tool results.","type":"text"}],"role":"assistant"}`
	if got := jsonString(requestBody(t, m, afterToolResult(imageOnly))["messages"].([]any)[3]); got != marked {
		t.Fatalf("bridge = %s, want %s", got, marked)
	}
	unmarked := `{"content":"I have processed the tool results.","role":"assistant"}`
	got := jsonString(requestBody(t, m, afterToolResult(ai.UserText("next")))["messages"].([]any)[3])
	if got != unmarked {
		t.Fatalf("bridge of the next request = %s", got)
	}
}

func TestSamplingAndOutputSchema(t *testing.T) {
	sampling := ai.ChatRequest{Temperature: new(0.2), TopP: new(0.9)}
	for _, tc := range []struct {
		name      string
		model     *Model
		thinking  ai.Thinking
		wantFound bool
	}{
		{name: "model without reasoning", model: &Model{ID: "gpt-4.1"}, thinking: ai.ThinkingHigh, wantFound: true},
		{
			name:      "openai reasoning off",
			model:     &Model{ID: "gpt-5.5", Reasoning: true},
			thinking:  ai.ThinkingOff,
			wantFound: true,
		},
		{name: "openai reasoning drops sampling", model: &Model{ID: "gpt-5.5", Reasoning: true}, thinking: ai.ThinkingHigh},
		{name: "openai default reasons", model: &Model{ID: "o4-mini", Reasoning: true}, thinking: ai.ThinkingDefault},
		{
			name:      "other reasoning models take sampling",
			model:     &Model{ID: "qwen3-32b", Reasoning: true},
			thinking:  ai.ThinkingHigh,
			wantFound: true,
		},
		{
			name:      "openrouter drops what a model does not take",
			model:     &Model{ID: "openai/gpt-5.5", Reasoning: true, Compat: Compat{Thinking: ThinkingFormatReasoning}},
			thinking:  ai.ThinkingHigh,
			wantFound: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := sampling
			req.Thinking = tc.thinking
			b := requestBody(t, tc.model, req)
			_, hasTemperature := b["temperature"]
			_, hasTopP := b["top_p"]
			if hasTemperature != tc.wantFound || hasTopP != tc.wantFound {
				t.Errorf("body = %v, want sampling %v", b, tc.wantFound)
			}
		})
	}

	req := ai.ChatRequest{
		Stop: []string{"END"}, CacheKey: "session-1",
		OutputSchema: &ai.OutputSchema{Name: "answer", Schema: json.RawMessage(`{"type":"object","properties":{}}`)},
	}
	b := requestBody(t, &Model{ID: "gpt-4.1"}, req)
	format, _ := json.Marshal(b["response_format"])
	wantFormat := `{"json_schema":{"name":"answer","schema":{"properties":{},"type":"object"},"strict":false},` +
		`"type":"json_schema"}`
	if string(format) != wantFormat {
		t.Errorf("response_format = %s, want %s", format, wantFormat)
	}
	if stop, _ := json.Marshal(b["stop"]); string(stop) != `["END"]` {
		t.Errorf("stop = %s, want [\"END\"]", stop)
	}
	if _, ok := b["prompt_cache_key"]; ok {
		t.Errorf("prompt_cache_key sent without Compat.PromptCacheKey: %v", b)
	}
	b = requestBody(t, &Model{ID: "gpt-4.1", Compat: Compat{PromptCacheKey: true}}, req)
	if b["prompt_cache_key"] != "session-1" {
		t.Errorf("prompt_cache_key = %v, want session-1", b["prompt_cache_key"])
	}
}
