package google

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/catalog"
	"github.com/xlanstar/harness/ai/internal/httpclient"
)

// sampleStream is a short text reply.
const sampleStream = "data: " +
	`{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"STOP"}],` +
	`"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2}}` +
	"\r\n\r\n"

// env clears the variables New reads, then sets kv.
func env(t *testing.T, kv ...string) {
	t.Helper()
	for _, k := range []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_GEMINI_BASE_URL"} {
		t.Setenv(k, "")
	}
	for i := 0; i+1 < len(kv); i += 2 {
		t.Setenv(kv[i], kv[i+1])
	}
}

func TestNew(t *testing.T) {
	var gotKey, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey, gotPath = r.Header.Get("x-goog-api-key"), r.URL.Path
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, sampleStream)
	}))
	defer srv.Close()
	for name, tc := range map[string]struct {
		env     []string
		apiKey  string
		wantKey string
	}{
		"key":            {env: []string{"GEMINI_API_KEY", "g"}, apiKey: "k", wantKey: "k"},
		"gemini key":     {env: []string{"GEMINI_API_KEY", "g", "GOOGLE_API_KEY", "o"}, wantKey: "g"},
		"google api key": {env: []string{"GOOGLE_API_KEY", "o"}, wantKey: "o"},
	} {
		t.Run(name, func(t *testing.T) {
			env(t, append(tc.env, "GOOGLE_GEMINI_BASE_URL", srv.URL)...)
			m := New(tc.apiKey, "gemini-x")
			msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}))
			if err != nil {
				t.Fatal(err)
			}
			if gotKey != tc.wantKey || gotPath != "/v1beta/models/gemini-x:streamGenerateContent" {
				t.Errorf("request key %q, path %q; want key %q", gotKey, gotPath, tc.wantKey)
			}
			if msg.Provider != Provider || msg.Text() != "hi" {
				t.Errorf("msg = %+v", msg)
			}
		})
	}
	env(t)
	if m := New("k", "gemini-x"); m.BaseURL != BaseURL || m.Provider != Provider || m.Compat.MaxImages != maxImages {
		t.Fatalf("model = %+v", m)
	}
	if tr, ok := New("k", "gemini-x").HTTPClient.Transport.(*http.Transport); !ok ||
		tr.ResponseHeaderTimeout != httpclient.ResponseHeaderTimeout {
		t.Fatalf("transport = %+v", tr)
	}
}

func TestNew_catalog(t *testing.T) {
	env(t)
	info := New("k", "gemini-2.5-pro").Info()
	want, ok := catalog.Lookup(Provider, ai.ModelTypeChat, "gemini-2.5-pro")
	if !ok || info.ContextWindow != want.ContextWindow || info.MaxOutput != want.MaxOutput ||
		info.Pricing != want.Pricing || !info.Thinking {
		t.Fatalf("info = %+v, want the catalog's %+v", info, want)
	}
	// Unknown to the catalog: the adapter's defaults, and no prices.
	if m := New("k", "gemini-x"); m.ContextWindow != 0 || m.MaxOutput != 0 || m.Pricing != (ai.Pricing{}) {
		t.Fatalf("model = %+v", m)
	}
}
