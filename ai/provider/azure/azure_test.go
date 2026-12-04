package azure

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/openaicompletions"
	"github.com/xlanstar/harness/ai/internal/httpclient"
)

// env clears the variables the package reads, then sets kv.
func env(t *testing.T, kv ...string) {
	t.Helper()
	for _, k := range []string{
		"AZURE_OPENAI_API_KEY",
		"AZURE_OPENAI_BASE_URL",
		"AZURE_OPENAI_RESOURCE_NAME",
		"AZURE_OPENAI_API_VERSION",
	} {
		t.Setenv(k, "")
	}
	for i := 0; i+1 < len(kv); i += 2 {
		t.Setenv(kv[i], kv[i+1])
	}
}

func TestBaseURL(t *testing.T) {
	env(t)
	const cognitiveServicesV1 = "https://res.cognitiveservices.azure.com/openai/v1"
	for in, want := range map[string]string{
		"res":                                  "https://res.openai.azure.com/openai/v1",
		"https://res.openai.azure.com":         "https://res.openai.azure.com/openai/v1",
		"https://res.openai.azure.com/openai/": "https://res.openai.azure.com/openai/v1",
		cognitiveServicesV1 + "/responses?api-version=x": cognitiveServicesV1,
		"https://proxy.example/azure":                    "https://proxy.example/azure",
		"":                                               "",
	} {
		if got := BaseURL(in); got != want {
			t.Errorf("BaseURL(%q) = %q, want %q", in, got, want)
		}
	}
	env(t, "AZURE_OPENAI_RESOURCE_NAME", "fromenv")
	if got := BaseURL(""); got != "https://fromenv.openai.azure.com/openai/v1" {
		t.Errorf("from env = %q", got)
	}
}

func TestNew(t *testing.T) {
	env(t, "AZURE_OPENAI_API_KEY", "azure-key", "AZURE_OPENAI_API_VERSION", "preview")
	t.Setenv("OPENAI_API_KEY", "openai-secret")
	var r *http.Request
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r = req
		b, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(b, &body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.completed\n"+
			`data: {"type":"response.completed",`+
			`"response":{"status":"completed","model":"gpt-5.5","output":[],"usage":{}}}`+"\n\n")
	}))
	defer srv.Close()
	m := New("", srv.URL+"/openai/v1", "prod")
	m.Reasoning = true
	msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("hi")}}))
	if err != nil {
		t.Fatal(err)
	}
	if r.URL.Path != "/openai/v1/responses" || r.URL.Query().Get("api-version") != "preview" ||
		r.Header.Get("api-key") != "azure-key" || r.Header.Get("Authorization") != "" {
		t.Fatalf("request %s %v", r.URL, r.Header)
	}
	if body["model"] != "prod" || msg.Provider != Provider || msg.Model != "gpt-5.5" {
		t.Fatalf("body = %v, msg = %+v", body, msg)
	}
	// Azure drops a developer message once reasoning_effort is set: the
	// standard Compat.
	if c := NewCompletions("k", "res", "deepseek"); c.Provider != Provider ||
		c.BaseURL != "https://res.openai.azure.com/openai/v1" || c.Compat != (openaicompletions.Compat{}) || c.Reasoning {
		t.Fatalf("completions = %+v", c)
	}
	clients := []*http.Client{New("k", "res", "prod").HTTPClient, NewCompletions("k", "res", "deepseek").HTTPClient}
	for _, c := range clients {
		if tr, ok := c.Transport.(*http.Transport); !ok || tr.ResponseHeaderTimeout != httpclient.ResponseHeaderTimeout {
			t.Fatalf("transport = %+v", tr)
		}
	}
}
