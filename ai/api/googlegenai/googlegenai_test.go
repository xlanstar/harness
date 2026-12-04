package googlegenai

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xlanstar/harness/ai"
)

// testProvider is the provider name the tests serve the API as.
const testProvider = "google"

// sampleStream is a reply with a thought, text and a signed function call,
// split across responses as Gemini streams them.
var sampleStream = sse(
	`{"candidates":[{"content":{"role":"model","parts":[{"text":"let me ","thought":true}]}}],`+
		`"modelVersion":"gemini-x-001"}`,
	`{"candidates":[{"content":{"role":"model","parts":[{"text":"see","thought":true}]}}]}`,
	`{"candidates":[{"content":{"role":"model","parts":[{"text":"Hi"},{"text":" there"}]}}]}`,
	`{"candidates":[{"content":{"role":"model","parts":[`+
		`{"functionCall":{"id":"fc1","name":"echo","args":{"text":"x"}},"thoughtSignature":"U0lH"}]},`+
		`"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":40,`+
		`"candidatesTokenCount":20,"thoughtsTokenCount":5}}`,
)

// sse returns the server-sent events of responses.
func sse(responses ...string) string {
	var b strings.Builder
	for _, r := range responses {
		b.WriteString("data: " + r + "\r\n\r\n")
	}
	return b.String()
}

// wire is the part of the request body the tests inspect.
type wire struct {
	Contents []struct {
		Role  string     `json:"role"`
		Parts []wirePart `json:"parts"`
	} `json:"contents"`
	SystemInstruction *struct {
		Parts []wirePart `json:"parts"`
	} `json:"systemInstruction"`
	Tools []struct {
		FunctionDeclarations []struct {
			Name                 string          `json:"name"`
			ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema"`
		} `json:"functionDeclarations"`
	} `json:"tools"`
	ToolConfig *struct {
		FunctionCallingConfig struct {
			Mode                 string   `json:"mode"`
			AllowedFunctionNames []string `json:"allowedFunctionNames"`
		} `json:"functionCallingConfig"`
	} `json:"toolConfig"`
	GenerationConfig struct {
		MaxOutputTokens    int             `json:"maxOutputTokens"`
		Temperature        *float64        `json:"temperature"`
		TopP               *float64        `json:"topP"`
		StopSequences      []string        `json:"stopSequences"`
		ResponseMIMEType   string          `json:"responseMimeType"`
		ResponseJSONSchema json.RawMessage `json:"responseJsonSchema"`
		ThinkingConfig     *struct {
			IncludeThoughts bool   `json:"includeThoughts"`
			ThinkingBudget  *int   `json:"thinkingBudget"`
			ThinkingLevel   string `json:"thinkingLevel"`
		} `json:"thinkingConfig"`
	} `json:"generationConfig"`
}

type wirePart struct {
	Text             string `json:"text"`
	Thought          bool   `json:"thought"`
	ThoughtSignature string `json:"thoughtSignature"`
	InlineData       *struct {
		MIMEType string `json:"mimeType"`
		Data     string `json:"data"`
	} `json:"inlineData"`
	FileData *struct {
		MIMEType string `json:"mimeType"`
		FileURI  string `json:"fileUri"`
	} `json:"fileData"`
	FunctionCall *struct {
		ID   string          `json:"id"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"functionCall"`
	FunctionResponse *struct {
		ID       string         `json:"id"`
		Name     string         `json:"name"`
		Response map[string]any `json:"response"`
		Parts    []struct {
			InlineData *struct {
				MIMEType string `json:"mimeType"`
			} `json:"inlineData"`
		} `json:"parts"`
	} `json:"functionResponse"`
}

// server serves body as the reply to every request, recording the last
// request body.
func server(t *testing.T, body string) (*httptest.Server, *wire) {
	t.Helper()
	got := &wire{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "k" || r.URL.Path != "/v1beta/models/gemini-x:streamGenerateContent" ||
			r.URL.Query().Get("alt") != "sse" {
			http.Error(w, `{"error":{"code":400,"message":"bad request","status":"INVALID_ARGUMENT"}}`, http.StatusBadRequest)
			return
		}
		b, _ := io.ReadAll(r.Body)
		*got = wire{}
		_ = json.Unmarshal(b, got)
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

func newModel(baseURL string) *Model {
	return &Model{Provider: testProvider, BaseURL: baseURL, APIKey: "k", ID: "gemini-x"}
}

func TestModel_Info(t *testing.T) {
	for _, tc := range []struct {
		id          string
		hasThinking bool
	}{
		{id: "gemini-3.1-pro-preview", hasThinking: true},
		{id: "gemini-2.5-flash", hasThinking: true},
		{id: "gemini-2.0-flash"},
		{id: "gemini-flash-latest", hasThinking: true},
		{id: "gemma-4-31b-it", hasThinking: true},
		{id: "gemma-3-27b-it"},
	} {
		info := (&Model{Provider: testProvider, ID: tc.id}).Info()
		if info.Thinking != tc.hasThinking || !info.Images || !info.Documents || !info.Tools {
			t.Errorf("%s: info = %+v, want thinking %v", tc.id, info, tc.hasThinking)
		}
		if info.ContextWindow != defaultContextWindow || info.MaxOutput != defaultMaxOutput {
			t.Errorf("%s: limits = %d, %d, want the defaults", tc.id, info.ContextWindow, info.MaxOutput)
		}
	}
}

func TestModel_Stream(t *testing.T) {
	srv, got := server(t, sampleStream)
	m := newModel(srv.URL)
	m.Pricing = ai.Pricing{Input: 1, Output: 2, CacheRead: 0.5}
	req := ai.ChatRequest{
		Messages: []ai.Message{ai.SystemText("be nice"), ai.UserText("hi"), ai.SystemText("new rule")},
		Tools:    []ai.ToolDecl{{Name: "echo", Schema: json.RawMessage(`{"properties":{}}`)}},
		Thinking: ai.ThinkingLow, MaxTokens: 1000,
	}
	msg, err := ai.Collect(m.Stream(t.Context(), req))
	if err != nil {
		t.Fatal(err)
	}
	if len(msg.Content) != 3 || msg.Content[0].Type != ai.PartThinking || msg.Content[0].Text != "let me see" ||
		msg.Text() != "Hi there" || msg.StopReason != ai.StopToolUse || msg.Provider != testProvider ||
		msg.Model != "gemini-x-001" {
		t.Fatalf("msg = %+v", msg)
	}
	calls := msg.ToolCalls()
	if len(calls) != 1 || calls[0].ID != "fc1" || calls[0].Name != "echo" || string(calls[0].Args) != `{"text":"x"}` {
		t.Fatalf("calls = %+v", calls)
	}
	if sig := msg.Content[2].Signature; sig != `{"thoughtSignature":"U0lH"}` {
		t.Errorf("call signature = %q", sig)
	}
	want := ai.Usage{Input: 60, CacheRead: 40, Output: 25, Reasoning: 5, CostUSD: (60*1 + 40*0.5 + 25*2) / 1e6}
	if *msg.Usage != want {
		t.Errorf("usage = %+v, want %+v", *msg.Usage, want)
	}

	if got.SystemInstruction == nil || got.SystemInstruction.Parts[0].Text != "be nice" {
		t.Errorf("system = %+v", got.SystemInstruction)
	}
	if len(got.Contents) != 2 || got.Contents[1].Role != roleUser ||
		got.Contents[1].Parts[0].Text != "<system>\nnew rule\n</system>" {
		t.Errorf("contents = %+v", got.Contents)
	}
	decls := got.Tools[0].FunctionDeclarations
	if len(decls) != 1 || decls[0].Name != "echo" ||
		string(decls[0].ParametersJSONSchema) != `{"properties":{},"type":"object"}` {
		t.Errorf("tools = %+v", got.Tools)
	}
	if got.ToolConfig != nil {
		t.Errorf("tool config = %+v, want none for auto", got.ToolConfig)
	}
	g := got.GenerationConfig
	if g.MaxOutputTokens != 1000 || g.ThinkingConfig == nil || g.ThinkingConfig.ThinkingLevel != "LOW" ||
		!g.ThinkingConfig.IncludeThoughts {
		t.Errorf("generation config = %+v", g)
	}
}

func TestModel_Stream_thoughtSignatureReplay(t *testing.T) {
	srv, got := server(t, sampleStream)
	m := newModel(srv.URL)
	first := ai.ChatRequest{Messages: []ai.Message{ai.UserText("hi")}}
	reply, err := ai.Collect(m.Stream(t.Context(), first))
	if err != nil {
		t.Fatal(err)
	}
	signed := func(provider, sig string) ai.Message {
		call := ai.ToolCall{ID: "fc0", Name: "echo", Args: json.RawMessage(`{}`)}
		return ai.Message{Role: ai.RoleAssistant, Provider: provider, Content: []ai.Part{
			{Type: ai.PartText, Signature: sig},
			{Type: ai.PartToolCall, ToolCall: &call, Signature: sig},
		}}
	}
	next := ai.ChatRequest{Messages: []ai.Message{
		ai.UserText("hi"),
		signed("other", `{"thoughtSignature":"T1RIRVI="}`), // another provider's
		{Role: ai.RoleTool, ToolCallID: "fc0", ToolName: "echo", Content: []ai.Part{ai.TextPart("a")}},
		signed(testProvider, "claude-signature"), // another API's
		{Role: ai.RoleTool, ToolCallID: "fc0", ToolName: "echo", Content: []ai.Part{ai.TextPart("b")}},
		reply,
		{Role: ai.RoleTool, ToolCallID: "fc1", ToolName: "echo", Content: []ai.Part{ai.TextPart("c")}},
	}}
	if _, err := ai.Collect(m.Stream(t.Context(), next)); err != nil {
		t.Fatal(err)
	}
	var signatures []string
	var thoughts int
	for _, c := range got.Contents {
		for _, p := range c.Parts {
			if p.ThoughtSignature != "" {
				signatures = append(signatures, p.ThoughtSignature)
			}
			if p.Thought {
				thoughts++
			}
		}
	}
	// Only this provider's reply in Gemini's form: its thought is replayed
	// unsigned, as it came.
	if want := base64.StdEncoding.EncodeToString([]byte("SIG")); len(signatures) != 1 || signatures[0] != want {
		t.Errorf("signatures = %q, want [%q]", signatures, want)
	}
	if thoughts != 1 {
		t.Errorf("thoughts = %d, want 1", thoughts)
	}
	// Unsigned text without content is not sent.
	if parts := got.Contents[1].Parts; len(parts) != 1 || parts[0].FunctionCall == nil {
		t.Errorf("other provider's turn = %+v", parts)
	}
}

func TestModel_Stream_signatureEndsPart(t *testing.T) {
	srv, _ := server(t, sse(
		`{"candidates":[{"content":{"parts":[{"text":"a"}]}}]}`,
		`{"candidates":[{"content":{"parts":[{"text":"","thoughtSignature":"U0lH"}]}}]}`,
		`{"candidates":[{"content":{"parts":[{"text":"b"}]},"finishReason":"STOP"}]}`,
	))
	req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("hi")}}
	msg, err := ai.Collect(newModel(srv.URL).Stream(t.Context(), req))
	if err != nil {
		t.Fatal(err)
	}
	if len(msg.Content) != 2 || msg.Content[0].Text != "a" || msg.Content[0].Signature == "" ||
		msg.Content[1].Text != "b" || msg.Content[1].Signature != "" || msg.StopReason != ai.StopEnd {
		t.Fatalf("msg = %+v", msg)
	}
}

func TestModel_Stream_callIDs(t *testing.T) {
	// Gemini before 3 sends calls without IDs.
	srv, _ := server(t, sse(
		`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"echo"}},{"functionCall":{"name":"echo"}}]},`+
			`"finishReason":"STOP"}]}`,
	))
	req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("hi")}}
	msg, err := ai.Collect(newModel(srv.URL).Stream(t.Context(), req))
	if err != nil {
		t.Fatal(err)
	}
	calls := msg.ToolCalls()
	if len(calls) != 2 || !strings.HasPrefix(calls[0].ID, "call_") || calls[0].ID == calls[1].ID ||
		string(calls[0].Args) != "{}" {
		t.Fatalf("calls = %+v", calls)
	}
}

func TestModel_Stream_stopReasons(t *testing.T) {
	for _, tc := range []struct {
		name        string
		response    string
		want        ai.StopReason
		wantErr     error // nil: an error that is not a refusal, when want is ""
		wantMessage string
	}{
		{
			name:     "max tokens",
			response: `{"candidates":[{"content":{"parts":[{"text":"a"}]},"finishReason":"MAX_TOKENS"}]}`,
			want:     ai.StopLength,
		},
		{
			name:        "safety",
			response:    `{"candidates":[{"finishReason":"SAFETY"}]}`,
			wantErr:     ai.ErrRefused,
			wantMessage: "SAFETY",
		},
		{
			name:        "recitation",
			response:    `{"candidates":[{"finishReason":"RECITATION"}]}`,
			wantErr:     ai.ErrRefused,
			wantMessage: "RECITATION",
		},
		{
			name:        "prohibited",
			response:    `{"candidates":[{"finishReason":"PROHIBITED_CONTENT"}]}`,
			wantErr:     ai.ErrRefused,
			wantMessage: "PROHIBITED_CONTENT",
		},
		{
			name:        "blocklist",
			response:    `{"candidates":[{"finishReason":"BLOCKLIST"}]}`,
			wantErr:     ai.ErrRefused,
			wantMessage: "BLOCKLIST",
		},
		{
			name:        "blocked prompt",
			response:    `{"promptFeedback":{"blockReason":"SAFETY","blockReasonMessage":"unsafe"}}`,
			wantErr:     ai.ErrRefused,
			wantMessage: "unsafe",
		},
		{
			name:        "malformed call",
			response:    `{"candidates":[{"finishReason":"MALFORMED_FUNCTION_CALL"}]}`,
			wantMessage: "MALFORMED_FUNCTION_CALL",
		},
		{name: "unknown", response: `{"candidates":[{"finishReason":"NEW_REASON"}]}`, wantMessage: "NEW_REASON"},
		{name: "no reason", response: `{"candidates":[{"content":{"parts":[{"text":"a"}]}}]}`, wantErr: ai.ErrIncomplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := server(t, sse(tc.response))
			req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("hi")}}
			msg, err := ai.Collect(newModel(srv.URL).Stream(t.Context(), req))
			if tc.want != "" {
				if err != nil || msg.StopReason != tc.want {
					t.Fatalf("stop = %q, %v; want %q", msg.StopReason, err, tc.want)
				}
				return
			}
			switch {
			case err == nil:
				t.Fatal("no error")
			case tc.wantErr != nil && !errors.Is(err, tc.wantErr):
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			case tc.wantErr == nil && (errors.Is(err, ai.ErrRefused) || errors.Is(err, ai.ErrTransient)):
				t.Fatalf("err = %v, want a plain error", err)
			case !strings.Contains(err.Error(), tc.wantMessage):
				t.Fatalf("err = %v, want it to mention %q", err, tc.wantMessage)
			}
			if tc.wantErr != ai.ErrIncomplete && msg.Provider != testProvider { //nolint:errorlint // sentinel identity
				t.Errorf("provider = %q, want the provider reported with the error", msg.Provider)
			}
		})
	}
}

func TestModel_Stream_errors(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		header       http.Header
		body         string
		wantStatus   int
		wantCode     string
		wantRetry    time.Duration
		isTransient  bool
		isOverflow   bool
		isStreamBody bool
	}{
		{
			name: "rate limit", status: 429, header: http.Header{"Retry-After": {"3"}},
			body: `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).",` +
				`"status":"RESOURCE_EXHAUSTED"}}`,
			wantStatus: 429, wantCode: "RESOURCE_EXHAUSTED", wantRetry: 3 * time.Second, isTransient: true,
		},
		{
			name: "quota", status: 429,
			body: `{"error":{"code":429,` +
				`"message":"You exceeded your current quota, please check your plan and billing details.",` +
				`"status":"RESOURCE_EXHAUSTED"}}`,
			wantStatus: 429, wantCode: "RESOURCE_EXHAUSTED",
		},
		{
			name: "overflow", status: 400,
			body: `{"error":{"code":400,` +
				`"message":"The input token count (1196265) exceeds the maximum number of tokens allowed (1048575).",` +
				`"status":"INVALID_ARGUMENT"}}`,
			wantStatus: 400, wantCode: "INVALID_ARGUMENT", isOverflow: true,
		},
		{
			name: "not json", status: 503, body: "upstream down",
			wantStatus: 503, isTransient: true,
		},
		{
			name: "stream error event", status: 200, isStreamBody: true,
			body: sse(`{"error":{"code":503,"message":"The model is overloaded. Please try again later.",` +
				`"status":"UNAVAILABLE"}}`),
			wantCode:    "UNAVAILABLE",
			isTransient: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				maps.Copy(w.Header(), tc.header)
				if tc.isStreamBody {
					w.Header().Set("content-type", "text/event-stream")
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("hi")}}
			_, err := ai.Collect(newModel(srv.URL).Stream(t.Context(), req))
			apiErr, ok := errors.AsType[*ai.APIError](err)
			if !ok {
				t.Fatalf("err = %v, want an APIError", err)
			}
			if apiErr.Provider != testProvider || apiErr.Status != tc.wantStatus || apiErr.Code != tc.wantCode ||
				apiErr.RetryAfter != tc.wantRetry || apiErr.Message == "" {
				t.Errorf("api error = %+v", apiErr)
			}
			if errors.Is(err, ai.ErrTransient) != tc.isTransient || errors.Is(err, ai.ErrContextOverflow) != tc.isOverflow {
				t.Errorf("err = %v, want transient %v, overflow %v", err, tc.isTransient, tc.isOverflow)
			}
		})
	}
}

func TestModel_Stream_connectionError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	_, err := ai.Collect(newModel(srv.URL).Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("hi")}}))
	if !errors.Is(err, ai.ErrTransient) {
		t.Fatalf("err = %v, want a transient error", err)
	}
	if _, ok := errors.AsType[*ai.APIError](err); ok {
		t.Errorf("err = %v: a failure to reach the service is not an APIError", err)
	}
}

func TestModel_Stream_maxRetries(t *testing.T) {
	for _, tc := range []struct {
		name       string
		maxRetries *int
		want       int32
	}{
		{name: "sdk default", want: 1},
		{name: "one retry", maxRetries: new(1), want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				http.Error(w, `{"error":{"code":500,"message":"internal","status":"INTERNAL"}}`, http.StatusInternalServerError)
			}))
			defer srv.Close()
			m := newModel(srv.URL)
			m.MaxRetries = tc.maxRetries
			req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("hi")}}
			if _, err := ai.Collect(m.Stream(t.Context(), req)); err == nil {
				t.Fatal("no error")
			}
			if got := requests.Load(); got != tc.want {
				t.Fatalf("requests = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestModel_Stream_requiredSettings(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "env")
	t.Setenv("GOOGLE_API_KEY", "env")
	for name, m := range map[string]*Model{
		"provider": {BaseURL: "http://x", APIKey: "k", ID: "gemini-x"},
		"base url": {Provider: testProvider, APIKey: "k", ID: "gemini-x"},
		"api key":  {Provider: testProvider, BaseURL: "http://x", ID: "gemini-x"}, // not the environment's
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("hi")}}))
			if err == nil || !strings.Contains(err.Error(), "not set") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestModel_Stream_invalidRequest(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer srv.Close()
	req := ai.ChatRequest{
		Messages:   []ai.Message{ai.UserText("hi")},
		ToolChoice: ai.ToolChoice{Mode: ai.ToolChoiceRequired},
	}
	if _, err := ai.Collect(newModel(srv.URL).Stream(t.Context(), req)); err == nil {
		t.Fatal("no error for a required tool choice without tools")
	}
	if requests.Load() != 0 {
		t.Error("an invalid request was sent")
	}
}
