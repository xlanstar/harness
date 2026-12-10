package anthropic

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/catalog"
	"github.com/xlanstar/harness/ai/internal/httpclient"
)

// sampleStream is a short text reply that reports a cost.
const sampleStream = `event: message_start
data: {"type":"message_start","message":{"model":"claude-x-20250101","usage":{"input_tokens":10,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"hi"}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2,"cost":0.5}}

event: message_stop
data: {"type":"message_stop"}

`

// env clears the variables New reads, then sets kv.
func env(t *testing.T, kv ...string) {
	t.Helper()
	for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL"} {
		t.Setenv(k, "")
	}
	for i := 0; i+1 < len(kv); i += 2 {
		t.Setenv(kv[i], kv[i+1])
	}
}

func TestNew(t *testing.T) {
	type got struct{ path, auth, key string }
	var g got
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g = got{path: r.URL.Path, auth: r.Header.Get("Authorization"), key: r.Header.Get("x-api-key")}
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, sampleStream)
	}))
	defer srv.Close()
	for name, tc := range map[string]struct {
		env    []string
		apiKey string
		want   got
	}{
		"key": {
			env:    []string{"ANTHROPIC_AUTH_TOKEN", "tok"},
			apiKey: "k",
			want:   got{path: "/v1/messages", key: "k"},
		},
		"env key": {
			env:  []string{"ANTHROPIC_API_KEY", "env", "ANTHROPIC_AUTH_TOKEN", "tok"},
			want: got{path: "/v1/messages", key: "env"},
		},
		"auth token": {
			env:  []string{"ANTHROPIC_AUTH_TOKEN", "tok"},
			want: got{path: "/v1/messages", auth: "Bearer tok"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			env(t, append(tc.env, "ANTHROPIC_BASE_URL", srv.URL)...)
			m := New(tc.apiKey, "claude-x")
			msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}))
			if err != nil {
				t.Fatal(err)
			}
			if g != tc.want {
				t.Errorf("request %+v, want %+v", g, tc.want)
			}
			// Anthropic reports no cost: none is read.
			if msg.Provider != Provider || msg.Text() != "hi" || msg.Usage.CostUSD != 0 {
				t.Errorf("msg = %+v", msg)
			}
		})
	}
	env(t)
	if m := New("k", "claude-x"); m.BaseURL != BaseURL || m.Provider != Provider || m.Info().Provider != Provider ||
		m.Compat.MaxImages != maxImages {
		t.Fatalf("model = %+v", m)
	}
	if tr, ok := New("k", "claude-x").HTTPClient.Transport.(*http.Transport); !ok ||
		tr.ResponseHeaderTimeout != httpclient.ResponseHeaderTimeout {
		t.Fatalf("transport = %+v", tr)
	}
}

func TestNew_catalog(t *testing.T) {
	env(t)
	info := New("k", "claude-opus-4-8").Info()
	want, ok := catalog.Lookup(Provider, ai.ModelTypeChat, "claude-opus-4-8")
	if !ok || info.ContextWindow != want.ContextWindow || info.MaxOutput != want.MaxOutput ||
		info.Pricing != want.Pricing {
		t.Fatalf("info = %+v, want the catalog's %+v", info, want)
	}
	// Unknown to the catalog: the adapter's defaults, and no prices.
	if m := New("k", "claude-x"); m.ContextWindow != 0 || m.MaxOutput != 0 || m.Pricing != (ai.Pricing{}) {
		t.Fatalf("model = %+v", m)
	}
}
