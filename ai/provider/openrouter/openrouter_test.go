package openrouter

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/openaicompletions"
	"github.com/xlanstar/harness/ai/api/systemone"
	"github.com/xlanstar/harness/ai/catalog"
	"github.com/xlanstar/harness/ai/internal/httpclient"
)

const messagesStream = `event: message_start
data: {"type":"message_start","message":{"model":"anthropic/claude-sonnet-4.6","usage":{"input_tokens":10,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"hi"}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2,"cost":0.01}}

event: message_stop
data: {"type":"message_stop"}

`

const completionsStream = `data: {"model":"google/gemini-3-pro","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}

data: {"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2,"cost":0.02}}

data: [DONE]

`

func TestAPIByModel(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "router-key")
	t.Setenv("ANTHROPIC_API_KEY", "anthropic-secret")
	t.Setenv("OPENAI_API_KEY", "openai-secret")
	type got struct {
		path, auth, key string
		body            map[string]any
	}
	var g got
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g = got{path: r.URL.Path, auth: r.Header.Get("Authorization"), key: r.Header.Get("x-api-key")}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &g.body)
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.HasSuffix(r.URL.Path, "/messages") {
			_, _ = io.WriteString(w, messagesStream)
		} else {
			_, _ = io.WriteString(w, completionsStream)
		}
	}))
	defer srv.Close()
	routing := map[string]any{"order": []any{"anthropic"}}
	for id, want := range map[string]struct {
		path, auth, key string
		cost            float64
	}{
		"anthropic/claude-sonnet-4.6": {path: "/api/v1/messages", key: "router-key", cost: 0.01},
		"google/gemini-3-pro":         {path: "/api/v1/chat/completions", auth: "Bearer router-key", cost: 0.02},
	} {
		m := New("", id)
		m.BaseURL, m.Routing = srv.URL+"/api/v1", routing
		msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}))
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if g.path != want.path || g.auth != want.auth || g.key != want.key {
			t.Errorf("%s: request %+v", id, g)
		}
		if b, _ := json.Marshal(g.body["provider"]); string(b) != `{"order":["anthropic"]}` {
			t.Errorf("%s: provider = %s", id, b)
		}
		if msg.Text() != "hi" || msg.Provider != Provider || msg.Usage.CostUSD != want.cost {
			t.Errorf("%s: msg = %+v", id, msg)
		}
		if info := m.Info(); info.Provider != Provider || info.ID != id {
			t.Errorf("%s: info = %+v", id, info)
		}
	}
	if !UsesMessages("~anthropic/claude-sonnet-latest") || UsesMessages("anthropic/claude-3.5-sonnet:batch") {
		t.Error("UsesMessages")
	}
}

func TestCompletionsCompat(t *testing.T) {
	for id, want := range map[string]openaicompletions.Compat{
		// Developer messages and cache_control reach Anthropic models.
		"anthropic/claude-sonnet-4.6": {
			DeveloperRole: true,
			CacheControl:  true,
			Thinking:      openaicompletions.ThinkingFormatReasoning,
			ReportsCost:   true,
		},
		"~anthropic/claude-sonnet-latest": {
			CacheControl: true,
			Thinking:     openaicompletions.ThinkingFormatReasoning,
			ReportsCost:  true,
		},
		"openai/gpt-5.5": {
			DeveloperRole: true,
			Thinking:      openaicompletions.ThinkingFormatReasoning,
			ReportsCost:   true,
		},
		// Other models: system role, no cache markers.
		"google/gemini-3-pro": {Thinking: openaicompletions.ThinkingFormatReasoning, ReportsCost: true},
	} {
		if got := CompletionsCompat(id); got != want {
			t.Errorf("%s: compat = %+v, want %+v", id, got, want)
		}
	}
	if c := New("k", "google/gemini-3-pro").CompletionsModel(); c.Compat != CompletionsCompat(c.ID) ||
		!c.Reasoning || c.BaseURL != BaseURL {
		t.Errorf("completions = %+v", c)
	}
	if a := New("k", "anthropic/claude-sonnet-4.6").MessagesModel(); !a.Compat.ReportsCost ||
		a.BaseURL != "https://openrouter.ai/api" {
		t.Errorf("messages = %+v", a)
	}
}

func TestNew_catalog(t *testing.T) {
	m := New("k", "anthropic/claude-sonnet-4.6")
	if tr, ok := m.HTTPClient.Transport.(*http.Transport); !ok ||
		tr.ResponseHeaderTimeout != httpclient.ResponseHeaderTimeout {
		t.Fatalf("transport = %+v", tr)
	}
	info := m.Info()
	want, ok := catalog.Lookup(Provider, ai.ModelTypeChat, "anthropic/claude-sonnet-4.6")
	if !ok || info.ContextWindow != want.ContextWindow || info.MaxOutput != want.MaxOutput ||
		!reflect.DeepEqual(info.Pricing, want.Pricing) || !info.Images || !info.Documents {
		t.Fatalf("info = %+v, want the catalog's %+v", info, want)
	}
	// gpt-oss takes no images: they are replaced with a note. OpenRouter
	// parses its documents.
	oss, ok := catalog.Lookup(Provider, ai.ModelTypeChat, "openai/gpt-oss-120b")
	if m := New("k", "openai/gpt-oss-120b"); !ok || !m.TextOnly || m.Info().Images || !m.Info().Documents ||
		m.ContextWindow != oss.ContextWindow {
		t.Fatalf("model = %+v, want the catalog's %+v", m, oss)
	}
	if m := New("k", "google/gemini-3-pro"); m.ContextWindow != 0 || m.TextOnly || m.Pricing != (ai.Pricing{}) {
		t.Fatalf("unknown model = %+v", m)
	}
}

func TestNewClassifier(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "env")
	tests := []struct {
		name     string
		apiKey   string
		expected string
	}{
		{name: "key given", apiKey: "k", expected: "k"},
		{name: "key from the environment", apiKey: "", expected: "env"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := NewClassifier(tt.apiKey, "typesafe/jev-1.14")

			if tr, ok := m.HTTPClient.Transport.(*http.Transport); !ok || tr.ResponseHeaderTimeout != httpclient.ResultTimeout {
				t.Fatalf("transport = %+v", tr)
			}
			want := systemone.Model{
				Provider: Provider, BaseURL: BaseURL, APIKey: tt.expected, ID: "typesafe/jev-1.14",
				ImageInput: systemone.ImageInputStateURLs, HTTPClient: m.HTTPClient,
			}
			if !reflect.DeepEqual(*m, want) {
				t.Errorf("NewClassifier() = %+v, want %+v", *m, want)
			}
		})
	}
}
