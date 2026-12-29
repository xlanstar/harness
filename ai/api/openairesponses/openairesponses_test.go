package openairesponses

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

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/cache"
	"github.com/xlanstar/harness/ai/internal/gpt"
)

// testProvider is the provider name the tests serve the API as.
const testProvider = "openai"

// newModel returns model id served as testProvider.
func newModel(id string) *Model {
	return &Model{Provider: testProvider, BaseURL: "http://unused", ID: id, Reasoning: gpt.IsReasoning(id)}
}

// sse renders events as a server-sent event stream.
func sse(events ...string) string {
	var b strings.Builder
	for _, e := range events {
		var typ struct{ Type string }
		_ = json.Unmarshal([]byte(e), &typ)
		b.WriteString("event: ")
		b.WriteString(typ.Type)
		b.WriteString("\ndata: ")
		b.WriteString(e)
		b.WriteString("\n\n")
	}
	return b.String()
}

var responseStream = sse(
	`{"type":"response.created","response":{"id":"resp_1","model":"gpt-5.5-2026"}}`,
	`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[]}}`,
	`{"type":"response.reasoning_summary_part.added","output_index":0,"summary_index":0}`,
	`{"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"Think"}`,
	`{"type":"response.reasoning_summary_part.added","output_index":0,"summary_index":1}`,
	`{"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"more"}`,
	`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_1",`+
		`"summary":[{"type":"summary_text","text":"Think"},{"type":"summary_text","text":"more"}]}}`,
	`{"type":"response.output_item.added","output_index":1,`+
		`"item":{"type":"message","id":"msg_1","role":"assistant","content":[]}}`,
	`{"type":"response.output_text.delta","output_index":1,"delta":"Hel"}`,
	`{"type":"response.output_text.delta","output_index":1,"delta":"lo"}`,
	`{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant",`+
		`"phase":"commentary","content":[{"type":"output_text","text":"Hello"}]}}`,
	`{"type":"response.output_item.added","output_index":2,`+
		`"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"echo","arguments":""}}`,
	`{"type":"response.function_call_arguments.delta","output_index":2,"delta":"{\"text\":"}`,
	`{"type":"response.function_call_arguments.done","output_index":2,"arguments":"{\"text\":\"x\"}"}`,
	`{"type":"response.output_item.done","output_index":2,`+
		`"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"echo","arguments":"{\"text\":\"x\"}"}}`,
	`{"type":"response.output_item.added","output_index":3,"item":{"type":"web_search_call","id":"ws_1"}}`,
	// Azure sends the encrypted content only in the completed response.
	`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.5-2026",`+
		`"output":[{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"ENC"}],`+
		`"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":40},`+
		`"output_tokens":7,"output_tokens_details":{"reasoning_tokens":5}}}}`,
)

// requestBody returns the JSON request body for req.
func requestBody(t *testing.T, m *Model, req ai.ChatRequest) map[string]any {
	t.Helper()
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

// serve answers with body and records the request.
func serve(t *testing.T, body string, got *map[string]any, headers *http.Header) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			http.Error(w, "bad path "+r.URL.Path, http.StatusNotFound)
			return
		}
		if headers != nil {
			*headers = r.Header.Clone()
		}
		b, _ := io.ReadAll(r.Body)
		if got != nil {
			_ = json.Unmarshal(b, got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestModel_Stream(t *testing.T) {
	var got map[string]any
	srv := serve(t, responseStream, &got, nil)
	m := newModel("gpt-5.5")
	m.APIKey, m.BaseURL, m.Pricing = "k", srv.URL, ai.Pricing{Input: 1e6}
	msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{
		Messages: []ai.Message{ai.SystemText("sys"), ai.UserText("hi")},
		Tools:    []ai.ToolDecl{{Name: "echo", Schema: json.RawMessage(`{"properties":{"text":{"type":"string"}}}`)}},
		Thinking: ai.ThinkingHigh, MaxTokens: 8,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(msg.Content) != 3 || msg.StopReason != ai.StopToolUse ||
		msg.Model != "gpt-5.5-2026" || msg.Provider != testProvider {
		t.Fatalf("msg = %+v", msg)
	}
	think, text := msg.Content[0], msg.Content[1]
	if think.Type != ai.PartThinking || think.Text != "Think\n\nmore" ||
		!strings.Contains(think.Signature, `"encrypted_content":"ENC"`) {
		t.Fatalf("thinking = %+v", think)
	}
	if text.Text != "Hello" || text.Signature != `{"v":1,"id":"msg_1","phase":"commentary"}` {
		t.Fatalf("text = %+v", text)
	}
	if c := msg.ToolCalls(); len(c) != 1 || c[0].ID != "call_1|fc_1" || string(c[0].Args) != `{"text":"x"}` {
		t.Fatalf("calls = %+v", c)
	}
	if u := msg.Usage; u.Input != 60 || u.CacheRead != 40 || u.Output != 7 || u.Reasoning != 5 || u.CostUSD != 60 {
		t.Fatalf("usage = %+v", u)
	}

	if jsonString(got["reasoning"]) != `{"effort":"high","summary":"auto"}` ||
		jsonString(got["include"]) != `["reasoning.encrypted_content"]` ||
		got["store"] != false || got["max_output_tokens"] != 16.0 || got["stream"] != true {
		t.Errorf("request = %s", jsonString(got))
	}
	wantInput := `[{"content":"sys","role":"developer"},{"content":[{"text":"hi","type":"input_text"}],"role":"user"}]`
	if jsonString(got["input"]) != wantInput {
		t.Errorf("input = %s", jsonString(got["input"]))
	}
	wantTools := `[{"name":"echo","parameters":{"properties":{"text":{"type":"string"}},"type":"object"},` +
		`"strict":false,"type":"function"}]`
	if jsonString(got["tools"]) != wantTools {
		t.Errorf("tools = %s", jsonString(got["tools"]))
	}

	// The reply replayed to the same provider keeps its items; another
	// provider gets plain items.
	result := ai.Message{Role: ai.RoleTool, ToolCallID: "call_1|fc_1", Content: []ai.Part{ai.TextPart("x")}}
	history := []ai.Message{ai.UserText("hi"), msg, result}
	input := func(m *Model) string {
		return jsonString(requestBody(t, m, ai.ChatRequest{Messages: history})["input"])
	}
	want := `[{"content":[{"text":"hi","type":"input_text"}],"role":"user"},` +
		`{"encrypted_content":"ENC","id":"rs_1","summary":[],"type":"reasoning"},` +
		`{"content":[{"annotations":[],"text":"Hello","type":"output_text"}],"id":"msg_1",` +
		`"phase":"commentary","role":"assistant","status":"completed","type":"message"},` +
		`{"arguments":"{\"text\":\"x\"}","call_id":"call_1","id":"fc_1","name":"echo","type":"function_call"},` +
		`{"call_id":"call_1","output":"x","type":"function_call_output"}]`
	if got := input(m); got != want {
		t.Errorf("replay =\n%s\nwant\n%s", got, want)
	}
	other := &Model{ID: "gpt-5.5", Provider: "azure", BaseURL: "http://x"}
	want = `[{"content":[{"text":"hi","type":"input_text"}],"role":"user"},` +
		`{"content":"Hello","role":"assistant"},` +
		`{"arguments":"{\"text\":\"x\"}","call_id":"call_1","name":"echo","type":"function_call"},` +
		`{"call_id":"call_1","output":"x","type":"function_call_output"}]`
	if got := input(other); got != want {
		t.Errorf("replay to another provider =\n%s\nwant\n%s", got, want)
	}
}

func TestReplayRules(t *testing.T) {
	reasoning := ai.Part{
		Type:      ai.PartThinking,
		Text:      "t",
		Signature: `{"type":"reasoning","id":"rs_1","summary":[],"status":null}`,
	}
	img := ai.Part{Type: ai.PartImage, MediaType: "image/png", Data: []byte("x")}
	call := ai.ToolCall{ID: "toolu_01.x", Name: "shot", Args: json.RawMessage(`{}`)}
	in := jsonString(requestBody(t, newModel("gpt-5.5"), ai.ChatRequest{Messages: []ai.Message{
		ai.UserText("a"),
		// A reasoning item without the item it led to, and one from an
		// aborted reply, are not replayed.
		{Role: ai.RoleAssistant, Provider: testProvider, Content: []ai.Part{reasoning}},
		ai.UserText("b"),
		{
			Role:       ai.RoleAssistant,
			Provider:   testProvider,
			StopReason: ai.StopAborted,
			Content:    []ai.Part{reasoning, ai.TextPart("x")},
		},
		// Another API's signature and a foreign tool call ID.
		{Role: ai.RoleAssistant, Provider: testProvider, Content: []ai.Part{
			{Type: ai.PartThinking, Text: "t", Signature: `[{"type":"reasoning.text","text":"t"}]`},
			{Type: ai.PartToolCall, ToolCall: &call},
		}},
		{Role: ai.RoleTool, ToolCallID: "toolu_01.x", Content: []ai.Part{ai.TextPart("shot"), img}},
	}})["input"])
	if strings.Contains(in, "rs_1") || strings.Contains(in, "reasoning.text") {
		t.Errorf("reasoning replayed: %s", in)
	}
	wantOutput := `"output":[{"text":"shot","type":"input_text"},` +
		`{"detail":"auto","image_url":"data:image/png;base64,eA==","type":"input_image"}]`
	if strings.Count(in, `"call_id":"toolu_01_x"`) != 2 || !strings.Contains(in, wantOutput) {
		t.Errorf("tool call = %s", in)
	}
}

func TestMaxImages(t *testing.T) {
	img := ai.Part{Type: ai.PartImage, MediaType: "image/png", Data: []byte("x")}
	m := newModel("gpt-5.5")
	m.Compat.MaxImages = 1
	in := jsonString(requestBody(t, m, ai.ChatRequest{Messages: []ai.Message{
		{Role: ai.RoleUser, Content: []ai.Part{img, ai.TextPart("old")}},
		{Role: ai.RoleUser, Content: []ai.Part{img, ai.TextPart("new")}},
	}})["input"])
	if strings.Count(in, `"type":"input_image"`) != 1 || !strings.Contains(in, "too many images") {
		t.Fatalf("input = %s", in)
	}
}

func TestDocuments(t *testing.T) {
	pdf := ai.Part{Type: ai.PartDocument, MediaType: "application/pdf", Data: []byte("x")}
	call := ai.ToolCall{ID: "c1", Name: "fetch", Args: json.RawMessage(`{}`)}
	in := jsonString(requestBody(t, newModel("gpt-5.5"), ai.ChatRequest{Messages: []ai.Message{
		{Role: ai.RoleUser, Content: []ai.Part{
			pdf, {Type: ai.PartDocument, MediaType: "application/pdf", URL: "https://x/a.pdf"}, ai.TextPart("compare"),
		}},
		{Role: ai.RoleAssistant, Content: []ai.Part{{Type: ai.PartToolCall, ToolCall: &call}}},
		{Role: ai.RoleTool, ToolCallID: "c1", Content: []ai.Part{
			{Type: ai.PartDocument, MediaType: "application/pdf", Data: []byte("x"), Name: "q3.pdf"},
		}},
	}})["input"])
	for _, want := range []string{
		`{"file_data":"data:application/pdf;base64,eA==","filename":"document.pdf","type":"input_file"}`,
		`{"file_url":"https://x/a.pdf","type":"input_file"}`,
		`"output":[{"file_data":"data:application/pdf;base64,eA==","filename":"q3.pdf","type":"input_file"}]`,
	} {
		if !strings.Contains(in, want) {
			t.Errorf("missing %s in %s", want, in)
		}
	}
}

func TestReasoningEffort(t *testing.T) {
	for _, tc := range []struct {
		id   string
		t    ai.Thinking
		want string
	}{
		{id: "gpt-5.5", t: ai.ThinkingOff, want: `{"effort":"none"}`},
		{id: "gpt-5", t: ai.ThinkingOff, want: `{"effort":"minimal","summary":"auto"}`},
		{id: "gpt-6-astra", t: ai.ThinkingOff, want: `{"effort":"low","summary":"auto"}`},
		{id: "gpt-5.5", t: ai.ThinkingDefault, want: `{"summary":"auto"}`},
		{id: "gpt-4.1", t: ai.ThinkingHigh, want: `null`},
		{id: "gpt-6-astra", t: ai.ThinkingMax, want: `{"effort":"max","summary":"auto"}`},
		{id: "gpt-5.5", t: ai.ThinkingMax, want: `{"effort":"xhigh","summary":"auto"}`},
		{id: "gpt-5", t: ai.ThinkingMinimal, want: `{"effort":"minimal","summary":"auto"}`},
		{id: "gpt-6-astra", t: ai.ThinkingMinimal, want: `{"effort":"low","summary":"auto"}`},
	} {
		got := jsonString(requestBody(t, newModel(tc.id), ai.ChatRequest{Thinking: tc.t})["reasoning"])
		if got != tc.want {
			t.Errorf("%s %q: reasoning = %s, want %s", tc.id, tc.t, got, tc.want)
		}
	}
}

func TestCacheRetentionAndToolChoice(t *testing.T) {
	m := newModel("gpt-5.5")
	m.Cache = cache.Long
	b := requestBody(t, m, ai.ChatRequest{
		Tools:      []ai.ToolDecl{{Name: "t"}},
		ToolChoice: ai.ToolChoice{Mode: ai.ToolChoiceNamed, Name: "t"},
	})
	if b["prompt_cache_retention"] != "24h" || jsonString(b["tool_choice"]) != `{"name":"t","type":"function"}` {
		t.Errorf("body = %s", jsonString(b))
	}

	m.Compat.NoCacheRetention = true
	if b := requestBody(t, m, ai.ChatRequest{}); b["prompt_cache_retention"] != nil {
		t.Errorf("body = %s, want no prompt_cache_retention with NoCacheRetention", jsonString(b))
	}
}

func TestNoToolChoiceWithoutTools(t *testing.T) {
	var got map[string]any
	srv := serve(t, responseStream, &got, nil)
	m := newModel("gpt-5.5")
	m.APIKey, m.BaseURL = "k", srv.URL
	req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("hi")}, ToolChoice: ai.ToolChoice{Mode: ai.ToolChoiceNone}}
	if _, err := ai.Collect(m.Stream(t.Context(), req)); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["tool_choice"]; ok {
		t.Errorf("tool_choice sent without tools: %s", jsonString(got))
	}
	req.Tools = []ai.ToolDecl{{Name: "echo"}}
	if _, err := ai.Collect(m.Stream(t.Context(), req)); err != nil {
		t.Fatal(err)
	}
	if got["tool_choice"] != "none" {
		t.Errorf("tool_choice = %v, want none", got["tool_choice"])
	}
}

// An error reply is an ai.APIError, with the wait the server asked for, and
// so is an error event, without a status.
func TestAPIError(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		rateLimited(w, r)
	}))
	defer srv.Close()
	m := &Model{Provider: testProvider, APIKey: "k", BaseURL: srv.URL}

	_, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{}))

	checkRateLimited(t, err)
	if requests.Load() != 1 {
		t.Errorf("sent %d requests, want 1", requests.Load())
	}

	srv = serve(t, sse(`{"type":"error","code":"server_error","message":"boom"}`), nil, nil)
	m.BaseURL = srv.URL
	_, err = ai.Collect(m.Stream(t.Context(), ai.ChatRequest{}))
	apiErr, ok := errors.AsType[*ai.APIError](err)
	if !ok || apiErr.Status != 0 || apiErr.Code != "server_error" || apiErr.Message != "boom" {
		t.Errorf("err = %v, want an ai.APIError for the event", err)
	}

	// The ChatGPT backend answers with a detail and no error object.
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"detail":"Unsupported parameter: temperature"}`)
	}))
	defer srv.Close()
	m.BaseURL = srv.URL
	_, err = ai.Collect(m.Stream(t.Context(), ai.ChatRequest{}))
	apiErr, ok = errors.AsType[*ai.APIError](err)
	if !ok || apiErr.Status != 400 || apiErr.Message != "Unsupported parameter: temperature" {
		t.Errorf("err = %v, want an ai.APIError with the detail", err)
	}
}

func rateLimited(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After-Ms", "1500")
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = io.WriteString(w, `{"error":{"message":"slow down","code":"rate_limit_exceeded"}}`)
}

// checkRateLimited fails t unless err is the transient ai.APIError of
// rateLimited.
func checkRateLimited(t *testing.T, err error) {
	t.Helper()
	apiErr, ok := errors.AsType[*ai.APIError](err)
	if !ok || !errors.Is(err, ai.ErrTransient) {
		t.Fatalf("err = %v, want a transient ai.APIError", err)
	}
	want := ai.APIError{
		Provider:   testProvider,
		Status:     429,
		Code:       "rate_limit_exceeded",
		Message:    "slow down",
		RetryAfter: 1500 * time.Millisecond,
	}
	got := *apiErr
	got.Err = nil
	if apiErr.Err == nil || got != want {
		t.Errorf("APIError = %+v, want %+v and the SDK's error", *apiErr, want)
	}
}

func TestModel_Stream_errors(t *testing.T) {
	completed := func(status, reason string) string {
		return sse(`{"type":"response.completed","response":{"status":"` + status +
			`","incomplete_details":{"reason":"` + reason + `"},"output":[],"usage":{}}}`)
	}
	for name, tc := range map[string]struct {
		body string
		want error // nil: any error
		stop ai.StopReason
	}{
		"overflow": {
			body: sse(`{"type":"response.failed","response":{"status":"failed","error":{"code":"context_length_exceeded",` +
				`"message":"Your input exceeds the context window of this model."}}}`),
			want: ai.ErrContextOverflow,
		},
		"error": {body: sse(`{"type":"error","code":"server_error","message":"boom"}`), want: ai.ErrTransient},
		"rate limit": {
			body: sse(`{"type":"response.failed","response":{"status":"failed",` +
				`"error":{"code":"rate_limit_exceeded","message":"slow down"}}}`),
			want: ai.ErrTransient,
		},
		"truncated": {
			body: sse(`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"m"}}`),
			want: ai.ErrIncomplete,
		},
		"filtered": {body: completed("incomplete", "content_filter"), want: ai.ErrRefused},
		"length":   {body: completed("incomplete", "max_output_tokens"), stop: ai.StopLength},
		"unfinished": {
			body: sse(`{"type":"response.output_item.added","output_index":0,`+
				`"item":{"type":"function_call","id":"fc_1","call_id":"c","name":"x"}}`) +
				completed("completed", ""),
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := serve(t, tc.body, nil, nil)
			m := &Model{Provider: testProvider, APIKey: "k", BaseURL: srv.URL}
			msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{}))
			switch {
			case tc.stop != "":
				if err != nil || msg.StopReason != tc.stop {
					t.Fatalf("msg = %+v, err = %v", msg, err)
				}
			case err == nil || tc.want != nil && !errors.Is(err, tc.want):
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// A refusal is kept as the text of the reply, and fails the call with
// ai.ErrRefused, whether it is streamed or comes only with the item.
func TestModel_Stream_refusal(t *testing.T) {
	completed := `{"type":"response.completed","response":{"status":"completed","model":"gpt-5.5-2026",` +
		`"output":[],"usage":{"input_tokens":3,"output_tokens":2}}}`
	refused := `{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_1",` +
		`"role":"assistant","content":[{"type":"refusal","refusal":"I can't help with that."}]}}`
	for name, body := range map[string]string{
		"streamed": sse(
			`{"type":"response.output_item.added","output_index":0,`+
				`"item":{"type":"message","id":"msg_1","role":"assistant","content":[]}}`,
			`{"type":"response.refusal.delta","output_index":0,"delta":"I can't "}`,
			`{"type":"response.refusal.delta","output_index":0,"delta":"help with that."}`,
			refused,
			completed,
		),
		"item only": sse(refused, completed),
	} {
		t.Run(name, func(t *testing.T) {
			srv := serve(t, body, nil, nil)
			m := newModel("gpt-5.5")
			m.APIKey, m.BaseURL = "k", srv.URL

			msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("hi")}}))

			if !errors.Is(err, ai.ErrRefused) || errors.Is(err, ai.ErrTransient) {
				t.Fatalf("err = %v, want ai.ErrRefused only", err)
			}
			if msg.Text() != "I can't help with that." ||
				msg.Provider != testProvider || msg.Model != "gpt-5.5-2026" {
				t.Errorf("msg = %+v", msg)
			}
		})
	}
}

// The API reads nothing from the environment: a provider gets its own
// credentials only.
func TestOtherProvider(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "openai-secret")
	t.Setenv("OPENAI_ORG_ID", "org")
	var h http.Header
	srv := serve(t, sse(`{"type":"response.completed","response":{"status":"completed","output":[],"usage":{}}}`), nil, &h)
	m := &Model{ID: "x", Provider: "azure", BaseURL: srv.URL}
	if _, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{})); err != nil {
		t.Fatal(err)
	}
	if h.Get("Authorization") != "" || h.Get("OpenAI-Organization") != "" {
		t.Fatalf("headers = %v", h)
	}
	if _, err := ai.Collect((&Model{ID: "x", Provider: "azure"}).Stream(t.Context(), ai.ChatRequest{})); err == nil {
		t.Fatal("no error without BaseURL")
	}
	if _, err := ai.Collect((&Model{ID: "x", BaseURL: srv.URL}).Stream(t.Context(), ai.ChatRequest{})); err == nil {
		t.Fatal("no error without Provider")
	}
}

func jsonString(v any) string { b, _ := json.Marshal(v); return string(b) }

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

func TestSamplingAndOutputSchema(t *testing.T) {
	sampling := ai.ChatRequest{Temperature: new(0.2), TopP: new(0.9)}
	for _, tc := range []struct {
		name      string
		model     *Model
		thinking  ai.Thinking
		wantFound bool
	}{
		{name: "model without reasoning", model: &Model{ID: "gpt-4.1"}, thinking: ai.ThinkingHigh, wantFound: true},
		{name: "reasoning off", model: newModel("gpt-5.5"), thinking: ai.ThinkingOff, wantFound: true},
		{name: "reasoning drops sampling", model: newModel("gpt-5.5"), thinking: ai.ThinkingDefault},
		{name: "lowest effort still reasons", model: newModel("gpt-5"), thinking: ai.ThinkingOff},
		{
			name:     "server without sampling",
			model:    &Model{ID: "gpt-4.1", Compat: Compat{NoSampling: true}},
			thinking: ai.ThinkingHigh,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := sampling
			req.Thinking = tc.thinking
			b := requestBody(t, tc.model, req)
			_, hasTemperature := b["temperature"]
			_, hasTopP := b["top_p"]
			if hasTemperature != tc.wantFound || hasTopP != tc.wantFound {
				t.Errorf("body = %s, want sampling %v", jsonString(b), tc.wantFound)
			}
		})
	}

	b := requestBody(t, newModel("gpt-5.5"), ai.ChatRequest{
		CacheKey: strings.Repeat("é", 70),
		OutputSchema: &ai.OutputSchema{
			Name: "answer", Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`), Strict: true,
		},
	})
	wantFormat := `{"format":{"name":"answer","schema":{"additionalProperties":false,"type":"object"},` +
		`"strict":true,"type":"json_schema"}}`
	if got := jsonString(b["text"]); got != wantFormat {
		t.Errorf("text = %s, want %s", got, wantFormat)
	}
	if b["prompt_cache_key"] != strings.Repeat("é", 64) {
		t.Errorf("prompt_cache_key = %v, want the key cut to 64 characters", b["prompt_cache_key"])
	}
	if b := requestBody(t, newModel("gpt-5.5"), ai.ChatRequest{}); b["prompt_cache_key"] != nil || b["text"] != nil {
		t.Errorf("default request = %s, want no prompt_cache_key or text", jsonString(b))
	}
}

// The API has no stop sequences, and dropping them would return text the
// caller asked to cut.
func TestModel_Stream_stopSequences(t *testing.T) {
	var sent atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sent.Add(1) }))
	defer srv.Close()
	m := &Model{Provider: testProvider, APIKey: "k", BaseURL: srv.URL, ID: "x"}
	req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}, Stop: []string{"END"}}

	_, err := ai.Collect(m.Stream(t.Context(), req))

	if !errors.Is(err, errStopSequences) {
		t.Errorf("err = %v, want errStopSequences", err)
	}
	if sent.Load() != 0 {
		t.Errorf("sent %d requests, want none", sent.Load())
	}
}
