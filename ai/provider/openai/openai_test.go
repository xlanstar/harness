package openai

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/openaicompletions"
	"github.com/xlanstar/harness/ai/catalog"
	"github.com/xlanstar/harness/ai/internal/httpclient"
)

// request is what the fake server received.
type request struct {
	path   string
	header http.Header
	body   map[string]any
}

// serve answers Responses and Chat Completions requests with a short
// reply, recording the last request.
func serve(t *testing.T) (*httptest.Server, *request) {
	t.Helper()
	got := &request{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path, got.header, got.body = r.URL.Path, r.Header.Clone(), nil
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got.body)
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.HasSuffix(r.URL.Path, "/responses") {
			_, _ = io.WriteString(w, "event: response.completed\n"+
				`data: {"type":"response.completed","response":{"status":"completed","output":[],"usage":{}}}`+"\n\n")
			return
		}
		_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"x"},"finish_reason":"stop"}]}`+"\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

// env clears the variables the constructors read, then sets kv.
func env(t *testing.T, kv ...string) {
	t.Helper()
	for _, k := range []string{"OPENAI_API_KEY", "OPENAI_BASE_URL", "OPENAI_ORG_ID", "OPENAI_PROJECT_ID"} {
		t.Setenv(k, "")
	}
	for i := 0; i+1 < len(kv); i += 2 {
		t.Setenv(kv[i], kv[i+1])
	}
}

// history has a system prompt and a tool call ID longer than OpenAI takes.
func history() []ai.Message {
	call := ai.ToolCall{ID: strings.Repeat("x", 50), Name: "t", Args: json.RawMessage(`{}`)}
	return []ai.Message{
		ai.SystemText("sys"),
		ai.UserText("hi"),
		{Role: ai.RoleAssistant, Content: []ai.Part{{Type: ai.PartToolCall, ToolCall: &call}}},
		{Role: ai.RoleTool, ToolCallID: call.ID, Content: []ai.Part{ai.TextPart("r")}},
	}
}

// jsonString renders v as JSON.
func jsonString(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestNew(t *testing.T) {
	env(t,
		"OPENAI_API_KEY", "env-key",
		"OPENAI_ORG_ID", "org",
		"OPENAI_PROJECT_ID", "proj",
		"OPENAI_BASE_URL", "http://ignored",
	)
	srv, got := serve(t)
	m := New("", "gpt-5.5")
	if m.BaseURL != BaseURL || m.Provider != Provider || !m.Reasoning || New("", "gpt-4.1").Reasoning {
		t.Fatalf("model = %+v", m)
	}
	m.BaseURL = srv.URL
	msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("hi")}}))
	if err != nil {
		t.Fatal(err)
	}
	h := got.header
	if got.path != "/responses" || h.Get("Authorization") != "Bearer env-key" ||
		h.Get("OpenAI-Organization") != "org" || h.Get("OpenAI-Project") != "proj" || msg.Provider != Provider {
		t.Fatalf("request %s %v, msg %+v", got.path, h, msg)
	}
	if m := New("k", "gpt-5.5"); m.APIKey != "k" {
		t.Fatalf("APIKey = %q", m.APIKey)
	}
}

func TestNew_catalog(t *testing.T) {
	env(t)
	m := New("k", "gpt-6-astra")
	want, ok := catalog.Lookup(Provider, ai.ModelTypeChat, "gpt-6-astra")
	if !ok || m.ContextWindow != want.ContextWindow || m.MaxOutput != want.MaxOutput ||
		!reflect.DeepEqual(m.Pricing, want.Pricing) || m.Reasoning != want.Thinking {
		t.Fatalf("model = %+v, want the catalog's %+v", m, want)
	}
	// Reasoning, images and documents follow the catalog; PDFs need vision.
	for _, id := range []string{"gpt-6-astra", "gpt-4o"} {
		want, ok := catalog.Lookup(Provider, ai.ModelTypeChat, id)
		m := NewCompletions("k", id)
		if !ok || m.ContextWindow != want.ContextWindow || m.Reasoning != want.Thinking ||
			m.TextOnly == want.Images || m.Documents != want.Images {
			t.Fatalf("completions = %+v, want the catalog's %+v", m, want)
		}
	}
	// A compatible server's model of the same name is not OpenAI's.
	if m := NewCompatible("http://localhost:1234/v1", "", "gpt-6-astra"); m.ContextWindow != 0 || m.Pricing.Input != 0 {
		t.Fatalf("compatible = %+v", m)
	}
	classifier, _ := catalog.Lookup(Provider, ai.ModelTypeClassifier, "gpt-6-luna")
	if p := NewClassifier("k", "gpt-6-luna").Pricing; p.Input == 0 || !reflect.DeepEqual(p, classifier.Pricing) {
		t.Fatalf("classifier pricing = %+v, want the catalog's %+v", p, classifier.Pricing)
	}
}

// OpenAI's Chat Completions: the developer role for reasoning models, and
// tool call IDs within 40 characters.
func TestNewCompletions(t *testing.T) {
	env(t, "OPENAI_API_KEY", "env-key")
	srv, got := serve(t)
	m := NewCompletions("", "gpt-5.5")
	if m.BaseURL != BaseURL || m.Provider != Provider || !m.Reasoning || NewCompletions("", "gpt-4.1").Reasoning ||
		m.Compat != (openaicompletions.Compat{DeveloperRole: true, MaxToolIDLength: 40, PromptCacheKey: true}) {
		t.Fatalf("model = %+v", m)
	}
	m.BaseURL = srv.URL
	if _, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: history()})); err != nil {
		t.Fatal(err)
	}
	msgs := jsonString(got.body["messages"])
	if got.path != "/chat/completions" || got.header.Get("Authorization") != "Bearer env-key" ||
		!strings.Contains(msgs, `{"content":"sys","role":"developer"}`) ||
		strings.Count(msgs, `"`+strings.Repeat("x", 40)+`"`) != 2 {
		t.Fatalf("request %s %v: %s", got.path, got.header, msgs)
	}
}

// A compatible server gets the standard API, and nothing from OpenAI's
// environment.
func TestNewCompatible(t *testing.T) {
	env(t, "OPENAI_API_KEY", "openai-secret", "OPENAI_ORG_ID", "org")
	srv, got := serve(t)
	m := NewCompatible(srv.URL, "", "gpt-5.5")
	if m.BaseURL != srv.URL || m.Provider != Provider || !m.Reasoning || m.Compat != (openaicompletions.Compat{}) {
		t.Fatalf("model = %+v", m)
	}
	msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: history()}))
	if err != nil {
		t.Fatal(err)
	}
	msgs := jsonString(got.body["messages"])
	if got.header.Get("Authorization") != "" || got.header.Get("OpenAI-Organization") != "" ||
		!strings.Contains(msgs, `{"content":"sys","role":"system"}`) ||
		strings.Count(msgs, `"`+strings.Repeat("x", 50)+`"`) != 2 || msg.Provider != Provider {
		t.Fatalf("request %v: %s", got.header, msgs)
	}
}

func TestNewEmbeddings(t *testing.T) {
	env(t, "OPENAI_API_KEY", "env-key", "OPENAI_ORG_ID", "org", "OPENAI_PROJECT_ID", "proj")
	var (
		path   string
		header http.Header
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, header = r.URL.Path, r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","model":"text-embedding-3-small",`+
			`"data":[{"index":0,"embedding":[0.5]}],"usage":{"prompt_tokens":1}}`)
	}))
	defer srv.Close()
	m := NewEmbeddings("", "text-embedding-3-small")
	if m.BaseURL != BaseURL || m.Provider != Provider || m.ID != "text-embedding-3-small" {
		t.Fatalf("model = %+v", m)
	}
	m.BaseURL = srv.URL

	res, err := m.Embed(t.Context(), ai.EmbeddingRequest{Input: []string{"a cat"}})
	if err != nil {
		t.Fatal(err)
	}

	if path != "/embeddings" || header.Get("Authorization") != "Bearer env-key" ||
		header.Get("OpenAI-Organization") != "org" || header.Get("OpenAI-Project") != "proj" || res.Provider != Provider {
		t.Fatalf("request %s %v, result %+v", path, header, res)
	}
}

func TestNewImages(t *testing.T) {
	env(t, "OPENAI_API_KEY", "env-key", "OPENAI_ORG_ID", "org", "OPENAI_PROJECT_ID", "proj")
	var (
		path   string
		header http.Header
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, header = r.URL.Path, r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"created":1,"data":[{"b64_json":"aW1n"}]}`)
	}))
	defer srv.Close()
	m := NewImages("", "gpt-image-1")
	if m.BaseURL != BaseURL || m.Provider != Provider || m.ID != "gpt-image-1" {
		t.Fatalf("model = %+v", m)
	}
	m.BaseURL = srv.URL

	res, err := m.Generate(t.Context(), ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}})
	if err != nil {
		t.Fatal(err)
	}

	if path != "/images/generations" || header.Get("Authorization") != "Bearer env-key" ||
		header.Get("OpenAI-Organization") != "org" || header.Get("OpenAI-Project") != "proj" || res.Provider != Provider {
		t.Fatalf("request %s %v, result %+v", path, header, res)
	}
	if m := NewImages("k", "gpt-image-1"); m.APIKey != "k" {
		t.Fatalf("APIKey = %q", m.APIKey)
	}
}

func TestNewClassifier(t *testing.T) {
	env(t, "OPENAI_API_KEY", "env-key", "OPENAI_ORG_ID", "org", "OPENAI_PROJECT_ID", "proj")
	var (
		path   string
		header http.Header
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, header = r.URL.Path, r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"gpt-6-luna",`+
			`"answers":[{"type":"predicate","name":"q","probability":0.5}],"usage":{}}`)
	}))
	defer srv.Close()
	m := NewClassifier("", "gpt-6-luna")
	if m.BaseURL != BaseURL || m.Provider != Provider || m.ID != "gpt-6-luna" {
		t.Fatalf("model = %+v", m)
	}
	m.BaseURL = srv.URL
	req := ai.ClassifierRequest{Questions: map[string]ai.ClassifierQuestion{
		"q": ai.BoolQuestion{Instructions: "is it?", True: "yes", False: "no"},
	}}

	res, err := m.Classify(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}

	if path != "/decisions" || header.Get("Authorization") != "Bearer env-key" ||
		header.Get("OpenAI-Organization") != "org" || header.Get("OpenAI-Project") != "proj" || res.Provider != Provider {
		t.Fatalf("request %s %v, result %+v", path, header, res)
	}
	if m := NewClassifier("k", "gpt-6-luna"); m.APIKey != "k" {
		t.Fatalf("APIKey = %q", m.APIKey)
	}
}

// Every model bounds the wait for its response to start; only chat replies
// start before they are complete.
func TestConstructorsHeaderTimeout(t *testing.T) {
	env(t)
	for name, tc := range map[string]struct {
		client *http.Client
		want   time.Duration
	}{
		"New": {
			client: New("k", "gpt-5.5").HTTPClient,
			want:   httpclient.ResponseHeaderTimeout,
		},
		"NewCompletions": {
			client: NewCompletions("k", "gpt-5.5").HTTPClient,
			want:   httpclient.ResponseHeaderTimeout,
		},
		"NewCompatible": {
			client: NewCompatible("http://localhost/v1", "", "qwen").HTTPClient,
			want:   httpclient.ResponseHeaderTimeout,
		},
		"NewImages": {
			client: NewImages("k", "gpt-image-1").HTTPClient,
			want:   httpclient.ResultTimeout,
		},
		"NewEmbeddings": {
			client: NewEmbeddings("k", "text-embedding-3-small").HTTPClient,
			want:   httpclient.ResultTimeout,
		},
		"NewClassifier": {
			client: NewClassifier("k", "gpt-6-luna").HTTPClient,
			want:   httpclient.ResultTimeout,
		},
	} {
		t.Run(name, func(t *testing.T) {
			if tr, ok := tc.client.Transport.(*http.Transport); !ok || tr.ResponseHeaderTimeout != tc.want {
				t.Fatalf("http client = %+v, want header timeout %v", tc.client, tc.want)
			}
		})
	}
}
