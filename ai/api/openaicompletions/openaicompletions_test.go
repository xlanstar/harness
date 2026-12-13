package openaicompletions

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
)

// sampleStream is a reply with text and a tool call, then the usage. Each
// event stays on one line, as the server sends it, past the usual length.
const sampleStream = `data: {"model":"gpt-x-2025","choices":[{"index":0,"delta":{"role":"assistant","content":"Hel"}}]}

data: {"choices":[{"index":0,"delta":{"content":"lo"}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"echo","arguments":"{\"te"}}]}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"xt\":\"x\"}"}}]}}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: {"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":40},"completion_tokens_details":{"reasoning_tokens":3}}}

data: [DONE]

`

// testProvider is the provider name the tests serve the API as.
const testProvider = "openai"

// wire is the part of the request body the tests inspect.
type wire struct {
	Messages []struct {
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		ToolCallID string          `json:"tool_call_id"`
		ToolCalls  []struct {
			ID       string `json:"id"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	} `json:"messages"`
	Tools []struct {
		Function struct {
			Name       string          `json:"name"`
			Parameters json.RawMessage `json:"parameters"`
		} `json:"function"`
	} `json:"tools"`
	ToolChoice    json.RawMessage `json:"tool_choice"`
	Stream        bool            `json:"stream"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

func TestModel_Stream(t *testing.T) {
	var got wire
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k" || r.URL.Path != "/chat/completions" {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		_, _ = io.WriteString(w, sampleStream)
	}))
	defer srv.Close()
	m := &Model{Provider: testProvider, APIKey: "k", BaseURL: srv.URL, ID: "gpt-x"}
	call := ai.ToolCall{ID: "call_0", Name: "echo", Args: json.RawMessage(`{"text":"a"}`)}
	req := ai.ChatRequest{
		Messages: []ai.Message{
			ai.SystemText("sys"),
			ai.UserText("hi"),
			{Role: ai.RoleAssistant, Content: []ai.Part{
				{Type: ai.PartThinking, Text: "t", Signature: "s"},
				{Type: ai.PartToolCall, ToolCall: &call},
			}},
			{Role: ai.RoleTool, ToolCallID: "call_0", Content: []ai.Part{ai.TextPart("a")}},
		},
		Tools:      []ai.ToolDecl{{Name: "echo"}},
		ToolChoice: ai.ToolChoice{Mode: ai.ToolChoiceRequired},
	}
	msg, err := ai.Collect(m.Stream(t.Context(), req))
	if err != nil {
		t.Fatal(err)
	}
	if msg.Text() != "Hello" || msg.StopReason != ai.StopToolUse || msg.Model != "gpt-x-2025" || msg.Provider != "openai" {
		t.Fatalf("msg = %+v", msg)
	}
	if c := msg.ToolCalls(); len(c) != 1 || c[0].ID != "call_1" || string(c[0].Args) != `{"text":"x"}` {
		t.Fatalf("calls = %+v", c)
	}
	if u := msg.Usage; u.Input != 60 || u.CacheRead != 40 || u.Output != 7 || u.Reasoning != 3 {
		t.Fatalf("usage = %+v", u)
	}
	if len(got.Messages) != 4 || got.Messages[2].ToolCalls[0].Function.Arguments != `{"text":"a"}` ||
		got.Messages[3].ToolCallID != "call_0" || string(got.ToolChoice) != `"required"` ||
		!got.Stream || !got.StreamOptions.IncludeUsage {
		t.Fatalf("wire = %+v", got)
	}
	if string(got.Tools[0].Function.Parameters) != `{"type":"object"}` {
		t.Fatalf("tool schema = %s", got.Tools[0].Function.Parameters)
	}
}

func TestNoToolChoiceWithoutTools(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = nil
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		_, _ = io.WriteString(w, sampleStream)
	}))
	defer srv.Close()
	m := &Model{Provider: testProvider, APIKey: "k", BaseURL: srv.URL, ID: "gpt-x"}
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
	if got["tool_choice"] != "none" {
		t.Errorf("tool_choice = %v, want none", got["tool_choice"])
	}
}

func TestOverflow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"too long","code":"context_length_exceeded"}}`)
	}))
	defer srv.Close()
	_, err := collect(t, srv.URL)
	if !errors.Is(err, ai.ErrContextOverflow) {
		t.Fatalf("err = %v", err)
	}
}

// serve answers every request with the event stream body. Raw bodies keep
// each event on one line, as the server sends it, past the usual length.
func serve(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// collect returns the reply of the server at baseURL to an empty request.
func collect(t *testing.T, baseURL string) (ai.Message, error) {
	t.Helper()
	m := &Model{Provider: testProvider, APIKey: "k", BaseURL: baseURL}
	return ai.Collect(m.Stream(t.Context(), ai.ChatRequest{}))
}

func TestCompatible(t *testing.T) {
	// Compatible servers stream reasoning in fields the SDK does not model,
	// and may need no API key.
	t.Setenv("OPENAI_API_KEY", "")
	srv := serve(t, `data: {"model":"local","choices":[{"index":0,"delta":{"reasoning_content":"hmm"}}]}

data: {"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}

data: [DONE]

`)
	m := &Model{BaseURL: srv.URL, ID: "local", Provider: "ollama"}
	msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}))
	if err != nil {
		t.Fatal(err)
	}
	if len(msg.Content) != 2 || msg.Content[0].Type != ai.PartThinking || msg.Content[0].Text != "hmm" ||
		msg.Text() != "ok" || msg.StopReason != ai.StopEnd || msg.Provider != "ollama" {
		t.Fatalf("msg = %+v", msg)
	}
}

func TestModel_Stream_errors(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want error
	}{
		"overflow event": {
			body: `data: {"error":{"message":"too long","code":"context_length_exceeded"}}` + "\n\n",
			want: ai.ErrContextOverflow,
		},
		"truncated": {body: `data: {"choices":[{"index":0,"delta":{"content":"Hel"}}]}` + "\n\n", want: ai.ErrIncomplete},
		"server error": {
			body: `data: {"error":{"message":"The server had an error","code":"server_error"}}` + "\n\n",
			want: ai.ErrTransient,
		},
		"network error": {
			body: `data: {"choices":[{"index":0,"delta":{},"finish_reason":"network_error"}]}` + "\n\n",
			want: ai.ErrTransient,
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := serve(t, tc.body)
			_, err := collect(t, srv.URL)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// An error reply is an ai.APIError, with the wait the server asked for.
func TestAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(rateLimited))
	defer srv.Close()
	m := &Model{Provider: testProvider, APIKey: "k", BaseURL: srv.URL, MaxRetries: new(0)}

	_, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{}))

	checkRateLimited(t, err)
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

func TestTransient(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		want   bool
	}{
		"unavailable": {status: http.StatusServiceUnavailable, body: `{"error":{"message":"busy"}}`, want: true},
		"quota": {
			status: http.StatusTooManyRequests,
			body:   `{"error":{"message":"You exceeded your current quota","code":"insufficient_quota"}}`,
		},
		"bad request": {status: http.StatusBadRequest, body: `{"error":{"message":"invalid tool"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			m := &Model{Provider: testProvider, APIKey: "k", BaseURL: srv.URL, MaxRetries: new(0)}
			_, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{}))
			if err == nil || errors.Is(err, ai.ErrTransient) != tc.want || requests.Load() != 1 {
				t.Fatalf("err = %v after %d requests, want transient %v", err, requests.Load(), tc.want)
			}
		})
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

// A server without json_schema fails a request with an output schema
// before sending it.
func TestModel_Stream_noJSONSchema(t *testing.T) {
	var sent atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sent.Add(1) }))
	defer srv.Close()
	m := &Model{Provider: testProvider, APIKey: "k", BaseURL: srv.URL, ID: "x", Compat: Compat{NoJSONSchema: true}}
	req := ai.ChatRequest{
		Messages:     []ai.Message{ai.UserText("x")},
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
