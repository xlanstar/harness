package provider_test

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/anthropicmessages"
	"github.com/xlanstar/harness/ai/api/bedrockconverse"
	"github.com/xlanstar/harness/ai/api/googlegenai"
	"github.com/xlanstar/harness/ai/api/openaicompletions"
	"github.com/xlanstar/harness/ai/api/openaidecisions"
	"github.com/xlanstar/harness/ai/api/openaiembeddings"
	"github.com/xlanstar/harness/ai/api/openaiimages"
	"github.com/xlanstar/harness/ai/api/openairesponses"
	"github.com/xlanstar/harness/ai/api/systemone"
	"github.com/xlanstar/harness/ai/oauth"
	"github.com/xlanstar/harness/ai/provider"
	"github.com/xlanstar/harness/ai/provider/openaicodex"
	"github.com/xlanstar/harness/ai/provider/openrouter"
	"github.com/xlanstar/harness/ai/retry"
)

func TestFromEnv_azureNeedsEndpointAndDeployment(t *testing.T) {
	env(t, "AZURE_OPENAI_API_KEY", "z")
	_, err := provider.FromEnv(provider.Azure, "dep")
	if err == nil || !strings.Contains(err.Error(), "AZURE_OPENAI_BASE_URL") {
		t.Fatalf("err = %v", err)
	}
	t.Setenv("AZURE_OPENAI_BASE_URL", "https://res.openai.azure.com")
	if _, err := provider.FromEnv(provider.Azure, ""); err == nil || !strings.Contains(err.Error(), "deployment") {
		t.Fatalf("err = %v", err)
	}
}

// env clears the variables FromEnv reads, then sets kv.
func env(t *testing.T, kv ...string) {
	t.Helper()
	for _, k := range []string{
		"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL",
		"OPENAI_API_KEY", "OPENAI_BASE_URL", "OPENAI_ORG_ID", "OPENAI_PROJECT_ID", "OPENROUTER_API_KEY",
		"AZURE_OPENAI_API_KEY", "AZURE_OPENAI_BASE_URL", "AZURE_OPENAI_RESOURCE_NAME", "AZURE_OPENAI_API_VERSION",
		"AWS_BEARER_TOKEN_BEDROCK", "AWS_REGION", "TYPESAFE_API_KEY",
		"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_GEMINI_BASE_URL", "OPENAI_CODEX_TOKEN", "CODEX_HOME",
		"CLAUDE_CODE_OAUTH_TOKEN", "DEEPSEEK_API_KEY",
	} {
		t.Setenv(k, "")
	}
	for i := 0; i+1 < len(kv); i += 2 {
		t.Setenv(kv[i], kv[i+1])
	}
}

// checkHeaderTimeout fails the test unless c is a client the provider
// package builds, with header timeout want.
func checkHeaderTimeout(t *testing.T, c *http.Client, want time.Duration) {
	t.Helper()
	tr, ok := c.Transport.(*http.Transport)
	if !ok || tr.ResponseHeaderTimeout != want {
		t.Fatalf("http client = %+v", c)
	}
}

// leakyEnv sets every variable the provider packages and SDKs read to a
// value that starts with "env-", which New must not send.
func leakyEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "OPENAI_API_KEY", "OPENAI_ORG_ID", "OPENAI_PROJECT_ID",
		"OPENROUTER_API_KEY", "AZURE_OPENAI_API_KEY", "AZURE_OPENAI_RESOURCE_NAME", "AZURE_OPENAI_API_VERSION",
		"AWS_BEARER_TOKEN_BEDROCK", "AWS_REGION", "AWS_PROFILE", "TYPESAFE_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY",
		"OPENAI_CODEX_TOKEN", "CODEX_HOME", "CLAUDE_CODE_OAUTH_TOKEN", "DEEPSEEK_API_KEY",
	} {
		t.Setenv(k, "env-"+strings.ToLower(k))
	}
	for _, k := range []string{
		"ANTHROPIC_BASE_URL", "OPENAI_BASE_URL", "AZURE_OPENAI_BASE_URL", "GOOGLE_GEMINI_BASE_URL",
		"AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_BEDROCK_RUNTIME",
	} {
		t.Setenv(k, "http://env-host.invalid")
	}
}

// codexToken is an unsigned ChatGPT access token for account acct-1.
var codexToken = "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(
	[]byte(`{"https://api.openai.com/auth":{"chatgpt_account_id":"acct-1"}}`)) + ".sig"

// The request goes to the WithBaseURL server with the WithAPIKey key, and
// nothing from the environment.
func TestNew(t *testing.T) {
	leakyEnv(t)
	var got *http.Request
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"bad request"}}`)
	})
	srv := httptest.NewServer(handler)
	defer srv.Close()
	// The AWS SDK sends bearer tokens over HTTPS only.
	tlsSrv := httptest.NewTLSServer(handler)
	defer tlsSrv.Close()
	for _, tc := range []struct {
		name, id string
		opts     []provider.Option
		path     string
		header   string // carries the key
		key      string // header value
	}{
		{name: provider.Anthropic, id: "claude-x", path: "/v1/messages", header: "X-Api-Key", key: "k"},
		{name: provider.OpenAI, id: "qwen", path: "/chat/completions", header: "Authorization", key: "Bearer k"},
		{
			name: provider.OpenRouter, id: "google/gemini-x",
			path: "/chat/completions", header: "Authorization", key: "Bearer k",
		},
		{name: provider.Azure, id: "prod", path: "/responses", header: "api-key", key: "k"},
		{name: provider.DeepSeek, id: "deepseek-x", path: "/chat/completions", header: "Authorization", key: "Bearer k"},
		{
			name: provider.OpenAICodex, id: "gpt-x", opts: []provider.Option{provider.WithAPIKey(codexToken)},
			path: "/responses", header: "Authorization", key: "Bearer " + codexToken,
		},
		{
			name: provider.Google, id: "gemini-x",
			path: "/v1beta/models/gemini-x:streamGenerateContent", header: "x-goog-api-key", key: "k",
		},
		{
			name: provider.Bedrock, id: "amazon.nova-x",
			opts: []provider.Option{provider.WithRegion("us-east-1"), provider.WithBaseURL(tlsSrv.URL)},
			path: "/model/amazon.nova-x/converse-stream", header: "Authorization", key: "Bearer k",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got = nil
			opts := append([]provider.Option{provider.WithAPIKey("k"), provider.WithBaseURL(srv.URL)}, tc.opts...)
			m, err := provider.New(tc.name, tc.id, opts...)
			if err != nil {
				t.Fatal(err)
			}
			if b, ok := m.(*bedrockconverse.Model); ok {
				checkHeaderTimeout(t, b.HTTPClient, provider.ResponseHeaderTimeout)
				b.HTTPClient = tlsSrv.Client()
			}
			req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}
			if _, err := ai.Collect(m.Stream(t.Context(), req)); err == nil {
				t.Fatal("no error from a failing server")
			}
			if got == nil {
				t.Fatal("no request reached the server")
			}
			if got.URL.Path != tc.path || got.Header.Get(tc.header) != tc.key {
				t.Errorf("request %s %v, want %s with %s: %s", got.URL, got.Header, tc.path, tc.header, tc.key)
			}
			if sent := fmt.Sprint(got.URL.RawQuery, got.Header); strings.Contains(sent, "env-") {
				t.Errorf("the environment leaked into the request: %s", sent)
			}
		})
	}
}

// Without WithBaseURL, the provider's own endpoint, whatever the
// environment says.
func TestNew_defaultEndpoints(t *testing.T) {
	leakyEnv(t)
	key := provider.WithAPIKey("k")

	m, err := provider.New(provider.Anthropic, "", key)
	if err != nil {
		t.Fatal(err)
	}
	if a := m.(*anthropicmessages.Model); a.BaseURL != "https://api.anthropic.com" || a.APIKey != "k" ||
		a.Tokens != nil || a.ID != provider.DefaultAnthropicModel {
		t.Fatalf("anthropic = %+v", a)
	}
	checkHeaderTimeout(t, m.(*anthropicmessages.Model).HTTPClient, provider.ResponseHeaderTimeout)

	m, err = provider.New(provider.OpenAI, "", key)
	if err != nil {
		t.Fatal(err)
	}
	if o := m.(*openairesponses.Model); o.BaseURL != "https://api.openai.com/v1" || o.APIKey != "k" || o.Options != nil {
		t.Fatalf("openai = %+v", o)
	}

	m, err = provider.New(provider.Google, "", key)
	if err != nil {
		t.Fatal(err)
	}
	if g := m.(*googlegenai.Model); g.BaseURL != "https://generativelanguage.googleapis.com" || g.APIKey != "k" {
		t.Fatalf("google = %+v", g)
	}

	m, err = provider.New(provider.OpenRouter, "", key)
	if err != nil {
		t.Fatal(err)
	}
	if r := m.(*openrouter.Model); r.BaseURL != "" || r.APIKey != "k" || r.ID != provider.DefaultOpenRouterModel {
		t.Fatalf("openrouter = %+v", r)
	}

	m, err = provider.New(provider.OpenAICodex, "", key)
	if err != nil {
		t.Fatal(err)
	}
	if c := m.(*openaicodex.Model); c.BaseURL != "" || c.Tokens != oauth.StaticToken("k") ||
		c.ID != provider.DefaultOpenAICodexModel {
		t.Fatalf("openai-codex = %+v", c)
	}

	m, err = provider.New(provider.DeepSeek, "", key)
	if err != nil {
		t.Fatal(err)
	}
	if d := m.(*openaicompletions.Model); d.BaseURL != "https://api.deepseek.com" || d.APIKey != "k" ||
		d.ID != provider.DefaultDeepSeekModel || d.Provider != provider.DeepSeek {
		t.Fatalf("deepseek = %+v", d)
	}

	m, err = provider.New(provider.Bedrock, "", key, provider.WithRegion("eu-west-1"))
	if err != nil {
		t.Fatal(err)
	}
	if b := m.(*bedrockconverse.Model); b.Region != "eu-west-1" || b.APIKey != "k" || b.BaseURL != "" || b.Config == nil {
		t.Fatalf("bedrock = %+v", b)
	}

	// A compatible server may take no key.
	m, err = provider.New(provider.OpenAI, "qwen", provider.WithBaseURL("http://localhost:1234/v1"))
	if err != nil {
		t.Fatal(err)
	}
	if c := m.(*openaicompletions.Model); c.APIKey != "" || c.BaseURL != "http://localhost:1234/v1" {
		t.Fatalf("compatible = %+v", c)
	}
}

// A missing key is an error even when the environment has one.
func TestNew_errors(t *testing.T) {
	leakyEnv(t)
	for _, tc := range []struct {
		name string
		id   string
		opts []provider.Option
		want string
	}{
		{name: "", want: "provider name"},
		{name: provider.Anthropic, want: "WithAPIKey"},
		{name: provider.Anthropic, opts: []provider.Option{provider.WithAPIKey("")}, want: "WithAPIKey"},
		{name: provider.OpenAI, want: "WithAPIKey"},
		{name: provider.OpenRouter, want: "WithAPIKey"},
		{name: provider.Google, want: "WithAPIKey"},
		{name: provider.OpenAICodex, want: "WithAPIKey"},
		{name: provider.DeepSeek, want: "WithAPIKey"},
		{name: provider.Azure, id: "prod", opts: []provider.Option{provider.WithBaseURL("res")}, want: "WithAPIKey"},
		{name: provider.Azure, id: "prod", opts: []provider.Option{provider.WithAPIKey("k")}, want: "WithBaseURL"},
		{
			name: provider.Azure, opts: []provider.Option{provider.WithAPIKey("k"), provider.WithBaseURL("res")},
			want: "deployment",
		},
		{name: provider.Bedrock, opts: []provider.Option{provider.WithRegion("us-east-1")}, want: "WithAPIKey"},
		{name: provider.Bedrock, opts: []provider.Option{provider.WithAPIKey("k")}, want: "WithRegion"},
		{name: provider.OpenAI, opts: []provider.Option{provider.WithTokenSource(oauth.StaticToken("t"))}, want: "oauth"},
		{
			name: provider.Anthropic, opts: []provider.Option{provider.WithAPIKey("k"), provider.WithTokenSource(oauth.StaticToken("t"))},
			want: "set one",
		},
		{name: provider.TypeSafe, opts: []provider.Option{provider.WithAPIKey("k")}, want: "serves no chat models"},
		{name: "gemini", opts: []provider.Option{provider.WithAPIKey("k")}, want: "unknown provider"},
	} {
		m, err := provider.New(tc.name, tc.id, tc.opts...)
		if err == nil || !strings.Contains(err.Error(), tc.want) || m != nil {
			t.Errorf("New(%q) = %v, %v; want error about %s", tc.name, m, err, tc.want)
		}
	}
}

func TestFromEnv_picksFirstKey(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  []string
		want string // provider of the model
	}{
		{name: "anthropic first", env: []string{"ANTHROPIC_API_KEY", "a", "OPENAI_API_KEY", "o"}, want: provider.Anthropic},
		{
			name: "claude subscription",
			env:  []string{"CLAUDE_CODE_OAUTH_TOKEN", "sk-ant-oat01-c", "OPENAI_API_KEY", "o"},
			want: provider.Anthropic,
		},
		{name: "openai", env: []string{"OPENAI_API_KEY", "o", "OPENROUTER_API_KEY", "r"}, want: provider.OpenAI},
		{
			name: "openrouter",
			env:  []string{"OPENROUTER_API_KEY", "r", "AZURE_OPENAI_API_KEY", "z"},
			want: provider.OpenRouter,
		},
		{
			name: "azure",
			env:  []string{"AZURE_OPENAI_API_KEY", "z", "AZURE_OPENAI_RESOURCE_NAME", "res", "AWS_BEARER_TOKEN_BEDROCK", "b"},
			want: provider.Azure,
		},
		{name: "bedrock", env: []string{"AWS_BEARER_TOKEN_BEDROCK", "b", "GEMINI_API_KEY", "g"}, want: provider.Bedrock},
		{name: "gemini key", env: []string{"GEMINI_API_KEY", "g"}, want: provider.Google},
		{name: "google before deepseek", env: []string{"GOOGLE_API_KEY", "o", "DEEPSEEK_API_KEY", "d"}, want: provider.Google},
		{
			name: "deepseek before openai codex",
			env:  []string{"DEEPSEEK_API_KEY", "d", "OPENAI_CODEX_TOKEN", "c"},
			want: provider.DeepSeek,
		},
		{name: "openai codex token", env: []string{"OPENAI_CODEX_TOKEN", "c"}, want: provider.OpenAICodex},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env(t, tc.env...)
			m, err := provider.FromEnv("", "dep")
			if err != nil {
				t.Fatal(err)
			}
			if got := m.Info().Provider; got != tc.want {
				t.Fatalf("provider = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFromEnv_noKey(t *testing.T) {
	env(t)
	if _, err := provider.FromEnv("", ""); err == nil {
		t.Fatal("no error without a key")
	}
}

func TestFromEnv_explicit(t *testing.T) {
	env(t,
		"ANTHROPIC_API_KEY", "a",
		"OPENAI_API_KEY", "o",
		"OPENAI_BASE_URL", "http://localhost:1234/v1",
		"AWS_REGION", "eu-west-1",
	)

	m, err := provider.FromEnv(provider.Anthropic, "")
	if err != nil {
		t.Fatal(err)
	}
	a := m.(*anthropicmessages.Model)
	if a.APIKey != "a" || a.ID != provider.DefaultAnthropicModel || a.BaseURL != "https://api.anthropic.com" {
		t.Fatalf("anthropic = %+v", a)
	}
	checkHeaderTimeout(t, a.HTTPClient, provider.ResponseHeaderTimeout)

	m, err = provider.FromEnv(provider.OpenAI, "gpt-x")
	if err != nil {
		t.Fatal(err)
	}
	// A compatible server: Chat Completions.
	o := m.(*openaicompletions.Model)
	if o.APIKey != "o" || o.ID != "gpt-x" || o.BaseURL != "http://localhost:1234/v1" ||
		o.Provider != provider.OpenAI || o.Compat != (openaicompletions.Compat{}) {
		t.Fatalf("openai = %+v", o)
	}
	checkHeaderTimeout(t, o.HTTPClient, provider.ResponseHeaderTimeout)

	// OpenAI itself: the Responses API.
	t.Setenv("OPENAI_BASE_URL", "")
	m, err = provider.FromEnv(provider.OpenAI, "")
	if err != nil {
		t.Fatal(err)
	}
	if r := m.(*openairesponses.Model); r.APIKey != "o" || r.ID != provider.DefaultOpenAIModel || !r.Reasoning ||
		r.BaseURL != "https://api.openai.com/v1" {
		t.Fatalf("openai = %+v", r)
	}

	// Bedrock needs no key: the AWS credential chain is used.
	m, err = provider.FromEnv(provider.Bedrock, "")
	if err != nil {
		t.Fatal(err)
	}
	b := m.(*bedrockconverse.Model)
	if b.Region != "eu-west-1" || b.ID != provider.DefaultBedrockModel || b.Provider != provider.Bedrock {
		t.Fatalf("bedrock = %+v", b)
	}
	checkHeaderTimeout(t, b.HTTPClient, provider.ResponseHeaderTimeout)
}

func TestFromEnv_google(t *testing.T) {
	env(t, "GEMINI_API_KEY", "g", "GOOGLE_API_KEY", "o")
	m, err := provider.FromEnv(provider.Google, "")
	if err != nil {
		t.Fatal(err)
	}
	g := m.(*googlegenai.Model)
	if g.APIKey != "g" || g.ID != provider.DefaultGoogleModel || g.Provider != provider.Google ||
		g.BaseURL != "https://generativelanguage.googleapis.com" {
		t.Fatalf("google = %+v", g)
	}
	checkHeaderTimeout(t, g.HTTPClient, provider.ResponseHeaderTimeout)

	t.Setenv("GEMINI_API_KEY", "")
	if m, err = provider.FromEnv(provider.Google, "gemini-x"); err != nil || m.(*googlegenai.Model).APIKey != "o" {
		t.Fatalf("FromEnv = %+v, %v; want the GOOGLE_API_KEY", m, err)
	}
}

func TestFromEnv_deepSeek(t *testing.T) {
	env(t, "DEEPSEEK_API_KEY", "d", "OPENAI_API_KEY", "o", "OPENAI_BASE_URL", "http://localhost:1234/v1")
	m, err := provider.FromEnv(provider.DeepSeek, "")
	if err != nil {
		t.Fatal(err)
	}
	d := m.(*openaicompletions.Model)
	if d.APIKey != "d" || d.ID != provider.DefaultDeepSeekModel || d.Provider != provider.DeepSeek ||
		d.BaseURL != "https://api.deepseek.com" || d.Pricing.Input == 0 {
		t.Fatalf("deepseek = %+v", d)
	}
	checkHeaderTimeout(t, d.HTTPClient, provider.ResponseHeaderTimeout)
}

func TestFromEnv_claudeSubscription(t *testing.T) {
	env(t, "CLAUDE_CODE_OAUTH_TOKEN", "sk-ant-oat01-c")
	m, err := provider.FromEnv(provider.Anthropic, "")
	if err != nil {
		t.Fatal(err)
	}
	if a := m.(*anthropicmessages.Model); a.APIKey != "" || a.Tokens != oauth.StaticToken("sk-ant-oat01-c") || a.Compat.SystemPreamble == "" {
		t.Fatalf("anthropic = %+v, want the subscription token", a)
	}
	m, err = provider.New(provider.Anthropic, "", provider.WithAPIKey("sk-ant-oat01-k"))
	if err != nil {
		t.Fatal(err)
	}
	if a := m.(*anthropicmessages.Model); a.APIKey != "" || a.Tokens != oauth.StaticToken("sk-ant-oat01-k") || a.Compat.SystemPreamble == "" {
		t.Fatalf("anthropic = %+v, want the subscription token", a)
	}
}

// Named without a key, Anthropic signs in with Claude Code's sign-in.
func TestFromEnv_claudeSignIn(t *testing.T) {
	env(t)
	m, err := provider.FromEnv(provider.Anthropic, "")
	if err != nil {
		t.Fatal(err)
	}
	a := m.(*anthropicmessages.Model)
	if _, ok := a.Tokens.(*oauth.Source); !ok || a.APIKey != "" ||
		a.Compat.SystemPreamble == "" || a.ID != provider.DefaultAnthropicModel || a.BaseURL != "https://api.anthropic.com" {
		t.Fatalf("anthropic = %+v, want Claude Code's sign-in", a)
	}
}

func TestNew_tokenSource(t *testing.T) {
	leakyEnv(t)
	tokens := provider.WithTokenSource(oauth.StaticToken("t"))
	m, err := provider.New(provider.Anthropic, "", tokens)
	if err != nil {
		t.Fatal(err)
	}
	if a := m.(*anthropicmessages.Model); a.Tokens != oauth.StaticToken("t") || a.APIKey != "" ||
		a.Compat.SystemPreamble == "" || a.BaseURL != "https://api.anthropic.com" {
		t.Fatalf("anthropic = %+v, want the token source", a)
	}
	m, err = provider.New(provider.OpenAICodex, "", tokens)
	if err != nil {
		t.Fatal(err)
	}
	if c := m.(*openaicodex.Model); c.Tokens != oauth.StaticToken("t") {
		t.Fatalf("openai-codex = %+v, want the token source", c)
	}
}

func TestFromEnv_openAICodex(t *testing.T) {
	env(t, "OPENAI_API_KEY", "o")
	m, err := provider.FromEnv(provider.OpenAICodex, "")
	if err != nil {
		t.Fatal(err)
	}
	c := m.(*openaicodex.Model)
	if _, ok := c.Tokens.(*oauth.Source); !ok || c.ID != provider.DefaultOpenAICodexModel || c.BaseURL != "" {
		t.Fatalf("openai-codex = %+v, want Codex CLI's sign-in", c)
	}
	checkHeaderTimeout(t, c.HTTPClient, provider.ResponseHeaderTimeout)

	t.Setenv("OPENAI_CODEX_TOKEN", "c")
	if m, err = provider.FromEnv(provider.OpenAICodex, "gpt-x"); err != nil ||
		m.(*openaicodex.Model).Tokens != oauth.StaticToken("c") {
		t.Fatalf("FromEnv = %+v, %v; want OPENAI_CODEX_TOKEN", m, err)
	}
}

func TestFromEnv_routers(t *testing.T) {
	env(t, "OPENROUTER_API_KEY", "r", "AZURE_OPENAI_API_KEY", "z", "AZURE_OPENAI_RESOURCE_NAME", "res")

	m, err := provider.FromEnv(provider.OpenRouter, "")
	if err != nil {
		t.Fatal(err)
	}
	r := m.(*openrouter.Model)
	if r.APIKey != "r" || r.ID != provider.DefaultOpenRouterModel {
		t.Fatalf("openrouter = %+v", r)
	}
	checkHeaderTimeout(t, r.HTTPClient, provider.ResponseHeaderTimeout)

	m, err = provider.FromEnv(provider.Azure, "prod-gpt")
	if err != nil {
		t.Fatal(err)
	}
	a := m.(*openairesponses.Model)
	if a.ID != "prod-gpt" || a.Provider != provider.Azure || a.BaseURL != "https://res.openai.azure.com/openai/v1" {
		t.Fatalf("azure = %+v", a)
	}
	checkHeaderTimeout(t, a.HTTPClient, provider.ResponseHeaderTimeout)
}

func TestFromEnv_errors(t *testing.T) {
	env(t)
	for name, want := range map[string]string{
		provider.OpenAI:     "OPENAI_API_KEY",
		provider.OpenRouter: "OPENROUTER_API_KEY",
		provider.Azure:      "AZURE_OPENAI_API_KEY",
		provider.TypeSafe:   "serves no chat models",
		provider.Google:     "GEMINI_API_KEY or GOOGLE_API_KEY",
		provider.DeepSeek:   "DEEPSEEK_API_KEY",
		"gemini":            "unknown provider",
	} {
		m, err := provider.FromEnv(name, "")
		if err == nil || !strings.Contains(err.Error(), want) || m != nil {
			t.Errorf("FromEnv(%q) = %v, %v; want error about %s", name, m, err, want)
		}
	}
}

// Options for New are not mixed with the environment's keys.
func TestFromEnv_rejectsNewOptions(t *testing.T) {
	env(t, "ANTHROPIC_API_KEY", "a", "OPENAI_API_KEY", "o")
	newOptions := []provider.Option{
		provider.WithAPIKey("k"), provider.WithTokenSource(oauth.StaticToken("t")), provider.WithBaseURL("http://x"),
		provider.WithRegion("r"),
	}
	for _, opt := range newOptions {
		if m, err := provider.FromEnv(provider.Anthropic, "", opt); err == nil ||
			!strings.Contains(err.Error(), "for New") {
			t.Errorf("FromEnv = %v, %v; want an error", m, err)
		}
		if m, err := provider.ClassifierFromEnv(provider.OpenAI, "", opt); err == nil ||
			!strings.Contains(err.Error(), "for New") {
			t.Errorf("ClassifierFromEnv = %v, %v; want an error", m, err)
		}
		if m, err := provider.ImageFromEnv(provider.OpenAI, "", opt); err == nil ||
			!strings.Contains(err.Error(), "for New") {
			t.Errorf("ImageFromEnv = %v, %v; want an error", m, err)
		}
		if m, err := provider.EmbeddingFromEnv(provider.OpenAI, "", opt); err == nil ||
			!strings.Contains(err.Error(), "for New") {
			t.Errorf("EmbeddingFromEnv = %v, %v; want an error", m, err)
		}
	}
}

func TestFromEnv_maxRetries(t *testing.T) {
	env(t, "ANTHROPIC_API_KEY", "a", "OPENAI_API_KEY", "o", "OPENROUTER_API_KEY", "r",
		"AZURE_OPENAI_API_KEY", "z", "AZURE_OPENAI_RESOURCE_NAME", "res", "GEMINI_API_KEY", "g", "DEEPSEEK_API_KEY", "d")
	maxRetries := func(m ai.ChatModel) *int {
		switch m := m.(type) {
		case *anthropicmessages.Model:
			return m.MaxRetries
		case *openairesponses.Model:
			return m.MaxRetries
		case *openaicompletions.Model:
			return m.MaxRetries
		case *bedrockconverse.Model:
			return m.MaxRetries
		case *openrouter.Model:
			return m.MaxRetries
		case *googlegenai.Model:
			return m.MaxRetries
		case *openaicodex.Model:
			return m.MaxRetries
		}
		t.Fatalf("unexpected model %T", m)
		return nil
	}
	check := func(name string) {
		t.Helper()
		m, err := provider.FromEnv(name, "dep")
		if err != nil {
			t.Fatal(err)
		}
		if n := maxRetries(m); n != nil {
			t.Errorf("%s: MaxRetries = %d without the option, want nil (the SDK's default)", name, *n)
		}
		m, err = provider.FromEnv(name, "dep", provider.WithMaxRetries(0))
		if err != nil {
			t.Fatal(err)
		}
		if n := maxRetries(m); n == nil || *n != 0 {
			t.Errorf("%s: MaxRetries = %v, want 0", name, n)
		}
	}
	for _, name := range []string{
		provider.Anthropic,
		provider.OpenAI,
		provider.OpenRouter,
		provider.Azure,
		provider.Bedrock,
		provider.Google,
		provider.OpenAICodex,
		provider.DeepSeek,
	} {
		check(name)
	}
	t.Setenv("OPENAI_BASE_URL", "http://localhost:1234/v1") // Chat Completions
	check(provider.OpenAI)
}

func TestClassifierFromEnv(t *testing.T) {
	env(t, "OPENAI_API_KEY", "o", "OPENAI_ORG_ID", "org", "ANTHROPIC_API_KEY", "a")

	// No name picks OpenAI, the only provider of classifiers, even when
	// another provider's key comes first for chat.
	m, err := provider.ClassifierFromEnv("", "")
	if err != nil {
		t.Fatal(err)
	}
	d := m.(*openaidecisions.Model)
	if d.APIKey != "o" || d.ID != provider.DefaultOpenAIClassifierModel || d.BaseURL != "https://api.openai.com/v1" ||
		d.Provider != provider.OpenAI || len(d.Options) == 0 {
		t.Fatalf("openai = %+v", d)
	}
	if info := m.Info(); info.Type != ai.ModelTypeClassifier {
		t.Fatalf("type = %q", info.Type)
	}
	checkHeaderTimeout(t, d.HTTPClient, provider.ResultTimeout)

	// A compatible server has no Decisions API: Chat Completions logprobs.
	t.Setenv("OPENAI_BASE_URL", "http://localhost:1234/v1")
	m, err = provider.ClassifierFromEnv(provider.OpenAI, "qwen")
	if err != nil {
		t.Fatal(err)
	}
	c := m.(*openaicompletions.Classifier)
	if c.Model.APIKey != "o" || c.Model.ID != "qwen" || c.Model.BaseURL != "http://localhost:1234/v1" {
		t.Fatalf("compatible = %+v", c.Model)
	}
	if info := m.Info(); info.Type != ai.ModelTypeClassifier {
		t.Fatalf("type = %q", info.Type)
	}
	checkHeaderTimeout(t, c.Model.HTTPClient, provider.ResultTimeout)
}

func TestClassifierFromEnv_decisionModels(t *testing.T) {
	tests := []struct {
		name         string
		env          []string
		provider     string
		id           string
		wantProvider string
		wantID       string
		wantKey      string
		wantImages   systemone.ImageInput
	}{
		{
			name:     "typesafe default model",
			env:      []string{"TYPESAFE_API_KEY", "t"},
			provider: provider.TypeSafe, wantProvider: provider.TypeSafe,
			wantID: provider.DefaultTypeSafeClassifierModel, wantKey: "t", wantImages: systemone.ImageInputAssets,
		},
		{
			name:     "openrouter named model",
			env:      []string{"OPENROUTER_API_KEY", "r"},
			provider: provider.OpenRouter, id: "liquid/d1", wantProvider: provider.OpenRouter,
			wantID: "liquid/d1", wantKey: "r", wantImages: systemone.ImageInputStateURLs,
		},
		{
			name:         "no name picks typesafe before openrouter",
			env:          []string{"OPENROUTER_API_KEY", "r", "TYPESAFE_API_KEY", "t", "ANTHROPIC_API_KEY", "a"},
			wantProvider: provider.TypeSafe, wantID: provider.DefaultTypeSafeClassifierModel,
			wantKey: "t", wantImages: systemone.ImageInputAssets,
		},
		{
			name:         "no name falls back to openrouter",
			env:          []string{"OPENROUTER_API_KEY", "r"},
			wantProvider: provider.OpenRouter, wantID: provider.DefaultOpenRouterClassifierModel,
			wantKey: "r", wantImages: systemone.ImageInputStateURLs,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env(t, tt.env...)

			m, err := provider.ClassifierFromEnv(tt.provider, tt.id)
			if err != nil {
				t.Fatal(err)
			}

			s := m.(*systemone.Model)
			if s.Provider != tt.wantProvider || s.ID != tt.wantID || s.APIKey != tt.wantKey || s.ImageInput != tt.wantImages {
				t.Errorf("model = %+v", s)
			}
			checkHeaderTimeout(t, s.HTTPClient, provider.ResultTimeout)
		})
	}
}

func TestImageFromEnv(t *testing.T) {
	env(t, "OPENAI_API_KEY", "o", "OPENAI_ORG_ID", "org")

	m, err := provider.ImageFromEnv("", "")
	if err != nil {
		t.Fatal(err)
	}
	i := m.(*openaiimages.Model)
	if i.APIKey != "o" || i.ID != provider.DefaultOpenAIImageModel || i.BaseURL != "https://api.openai.com/v1" ||
		i.Provider != provider.OpenAI || len(i.Options) == 0 {
		t.Fatalf("openai = %+v", i)
	}
	if info := m.Info(); info.Type != ai.ModelTypeImage {
		t.Fatalf("type = %q", info.Type)
	}
	checkHeaderTimeout(t, i.HTTPClient, provider.ResultTimeout)

	// Another server gets the key the operator set for it, but not
	// OpenAI's account headers.
	t.Setenv("OPENAI_BASE_URL", "http://localhost:1234/v1")
	m, err = provider.ImageFromEnv(provider.OpenAI, "flux")
	if err != nil {
		t.Fatal(err)
	}
	if i := m.(*openaiimages.Model); i.ID != "flux" || i.BaseURL != "http://localhost:1234/v1" || i.Options != nil {
		t.Fatalf("compatible = %+v", i)
	}
}

func TestEmbeddingFromEnv(t *testing.T) {
	env(t, "OPENAI_API_KEY", "o", "OPENAI_ORG_ID", "org")

	m, err := provider.EmbeddingFromEnv("", "")
	if err != nil {
		t.Fatal(err)
	}
	e := m.(*openaiembeddings.Model)
	if e.APIKey != "o" || e.ID != provider.DefaultOpenAIEmbeddingModel || e.BaseURL != "https://api.openai.com/v1" ||
		e.Provider != provider.OpenAI || len(e.Options) == 0 || e.MaxRetries != nil {
		t.Fatalf("openai = %+v", e)
	}
	if info := m.Info(); info.Type != ai.ModelTypeEmbedding {
		t.Fatalf("type = %q", info.Type)
	}
	checkHeaderTimeout(t, e.HTTPClient, provider.ResultTimeout)

	t.Setenv("OPENAI_BASE_URL", "http://localhost:1234/v1")
	m, err = provider.EmbeddingFromEnv(provider.OpenAI, "nomic-embed", provider.WithMaxRetries(0))
	if err != nil {
		t.Fatal(err)
	}
	if e := m.(*openaiembeddings.Model); e.ID != "nomic-embed" || e.BaseURL != "http://localhost:1234/v1" ||
		e.Options != nil || e.MaxRetries == nil || *e.MaxRetries != 0 {
		t.Fatalf("compatible = %+v", e)
	}

	// WithInfo writes the limits and prices back to the adapter.
	m, err = provider.EmbeddingFromEnv("", "", provider.WithInfo(func(info *ai.ModelInfo) {
		info.ContextWindow, info.Pricing.Input = 8191, 0.02
		info.Type = ai.ModelTypeChat // cannot be edited
	}))
	if err != nil {
		t.Fatal(err)
	}
	if info := m.Info(); info.Type != ai.ModelTypeEmbedding || info.ContextWindow != 8191 || info.Pricing.Input != 0.02 {
		t.Fatalf("edited info = %+v", info)
	}

	env(t, "ANTHROPIC_API_KEY", "a", "OPENROUTER_API_KEY", "r")
	for name, want := range map[string]string{
		"":                  "OPENAI_API_KEY",
		provider.Anthropic:  "serves no embedding models",
		provider.OpenRouter: "serves no embedding models",
		"gemini":            "unknown provider",
	} {
		e, err := provider.EmbeddingFromEnv(name, "")
		if err == nil || !strings.Contains(err.Error(), want) || e != nil {
			t.Errorf("EmbeddingFromEnv(%q) = %v, %v; want error about %s", name, e, err, want)
		}
	}
}

func TestClassifierAndImageFromEnvErrors(t *testing.T) {
	env(t, "ANTHROPIC_API_KEY", "a", "AZURE_OPENAI_API_KEY", "z", "AWS_BEARER_TOKEN_BEDROCK", "b")
	for name, want := range map[string]string{
		"":                   "OPENAI_API_KEY, TYPESAFE_API_KEY or OPENROUTER_API_KEY",
		provider.OpenAI:      "OPENAI_API_KEY",
		provider.TypeSafe:    "TYPESAFE_API_KEY",
		provider.OpenRouter:  "OPENROUTER_API_KEY",
		provider.Anthropic:   "serves no classifier models",
		provider.Azure:       "serves no classifier models",
		provider.Bedrock:     "serves no classifier models",
		provider.Google:      "serves no classifier models",
		provider.OpenAICodex: "serves no classifier models",
		provider.DeepSeek:    "serves no classifier models",
		"gemini":             "unknown provider",
	} {
		c, err := provider.ClassifierFromEnv(name, "")
		if err == nil || !strings.Contains(err.Error(), want) || c != nil {
			t.Errorf("ClassifierFromEnv(%q) = %v, %v; want error about %s", name, c, err, want)
		}
	}

	env(t, "ANTHROPIC_API_KEY", "a", "OPENROUTER_API_KEY", "r", "AZURE_OPENAI_API_KEY", "z",
		"AWS_BEARER_TOKEN_BEDROCK", "b", "TYPESAFE_API_KEY", "t")
	for name, want := range map[string]string{
		"":                   "OPENAI_API_KEY",
		provider.OpenAI:      "OPENAI_API_KEY",
		provider.Anthropic:   "serves no image models",
		provider.OpenRouter:  "serves no image models",
		provider.Azure:       "serves no image models",
		provider.Bedrock:     "serves no image models",
		provider.TypeSafe:    "serves no image models",
		provider.Google:      "serves no image models",
		provider.OpenAICodex: "serves no image models",
		provider.DeepSeek:    "serves no image models",
		"gemini":             "unknown provider",
	} {
		i, err := provider.ImageFromEnv(name, "")
		if err == nil || !strings.Contains(err.Error(), want) || i != nil {
			t.Errorf("ImageFromEnv(%q) = %v, %v; want error about %s", name, i, err, want)
		}
	}
}

func TestClassifierAndImageFromEnvMaxRetries(t *testing.T) {
	env(t, "OPENAI_API_KEY", "o")
	maxRetries := func(m any) *int {
		switch m := m.(type) {
		case *openaidecisions.Model:
			return m.MaxRetries
		case *openaicompletions.Classifier:
			return m.Model.MaxRetries
		case *openaiimages.Model:
			return m.MaxRetries
		}
		t.Fatalf("unexpected model %T", m)
		return nil
	}
	check := func() {
		t.Helper()
		for _, opts := range [][]provider.Option{nil, {provider.WithMaxRetries(0)}} {
			c, err := provider.ClassifierFromEnv(provider.OpenAI, "", opts...)
			if err != nil {
				t.Fatal(err)
			}
			i, err := provider.ImageFromEnv(provider.OpenAI, "", opts...)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range []any{c, i} {
				n := maxRetries(m)
				if opts == nil && n != nil {
					t.Errorf("%T: MaxRetries = %d without the option, want nil (the SDK's default)", m, *n)
				}
				if opts != nil && (n == nil || *n != 0) {
					t.Errorf("%T: MaxRetries = %v, want 0", m, n)
				}
			}
		}
	}
	check()
	t.Setenv("OPENAI_BASE_URL", "http://localhost:1234/v1") // Chat Completions classifier
	check()
}

// usageStream is an Anthropic reply that used a million input tokens and
// reports no cost.
const usageStream = `event: message_start
data: {"type":"message_start","message":{"model":"claude-x","usage":{"input_tokens":1000000,"output_tokens":0}}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":0}}

event: message_stop
data: {"type":"message_stop"}

`

// countingServer fails the first failures requests with a 503, then
// answers with reply; it returns the number of requests it got.
func countingServer(t *testing.T, failures int, reply string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if int(n.Add(1)) <= failures {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"message":"overloaded"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

var fastRetry = retry.Policy{MaxRetries: 1, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}

func TestWithRetry(t *testing.T) {
	env(t)
	t.Run("transient failure", func(t *testing.T) {
		srv, n := countingServer(t, 1, usageStream)
		m, err := provider.New(provider.Anthropic, "claude-x", provider.WithAPIKey("k"), provider.WithBaseURL(srv.URL),
			provider.WithRetry(fastRetry), provider.WithInfo(func(info *ai.ModelInfo) { info.ContextWindow = 1234 }))
		if err != nil {
			t.Fatal(err)
		}
		if info := m.Info(); info.ContextWindow != 1234 || info.ID != "claude-x" {
			t.Fatalf("info = %+v, want the edited one", info)
		}
		if _, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}})); err != nil {
			t.Fatal(err)
		}
		if got := n.Load(); got != 2 {
			t.Fatalf("requests = %d, want 2", got)
		}
	})
	// WithRetry overrides WithMaxRetries: the SDK does not retry by itself.
	t.Run("no sdk retries", func(t *testing.T) {
		srv, n := countingServer(t, 100, "")
		m, err := provider.New(provider.Anthropic, "claude-x", provider.WithAPIKey("k"), provider.WithBaseURL(srv.URL),
			provider.WithRetry(fastRetry), provider.WithMaxRetries(3))
		if err != nil {
			t.Fatal(err)
		}
		req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}
		if _, err := ai.Collect(m.Stream(t.Context(), req)); !errors.Is(err, ai.ErrTransient) {
			t.Fatalf("err = %v, want a transient error", err)
		}
		if got := n.Load(); got != 2 {
			t.Fatalf("requests = %d, want 2: one attempt and one retry", got)
		}
	})
}

// WithRetry means the same for every kind of model.
func TestWithRetry_otherModels(t *testing.T) {
	for name, call := range map[string]func(opts ...provider.Option) error{
		"classifier": func(opts ...provider.Option) error {
			m, err := provider.ClassifierFromEnv(provider.OpenAI, "qwen", opts...)
			if err != nil {
				return err
			}
			_, err = m.Classify(t.Context(), ai.ClassifierRequest{Questions: map[string]ai.ClassifierQuestion{
				"q": ai.BoolQuestion{Instructions: "is it?", True: "yes", False: "no"},
			}})
			return err
		},
		"image": func(opts ...provider.Option) error {
			m, err := provider.ImageFromEnv(provider.OpenAI, "", opts...)
			if err != nil {
				return err
			}
			_, err = m.Generate(t.Context(), ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}})
			return err
		},
		"embedding": func(opts ...provider.Option) error {
			m, err := provider.EmbeddingFromEnv(provider.OpenAI, "", opts...)
			if err != nil {
				return err
			}
			_, err = m.Embed(t.Context(), ai.EmbeddingRequest{Input: []string{"a cat"}})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv, n := countingServer(t, 100, "")
			env(t, "OPENAI_API_KEY", "o", "OPENAI_BASE_URL", srv.URL)
			if err := call(provider.WithRetry(fastRetry), provider.WithMaxRetries(3)); !errors.Is(err, ai.ErrTransient) {
				t.Fatalf("err = %v, want a transient error", err)
			}
			if got := n.Load(); got != 2 {
				t.Fatalf("requests = %d, want 2: one attempt and one retry", got)
			}
		})
	}
}

func TestWithInfo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, usageStream)
	}))
	defer srv.Close()
	env(t, "ANTHROPIC_API_KEY", "a", "ANTHROPIC_BASE_URL", srv.URL, "OPENAI_API_KEY", "o")

	m, err := provider.FromEnv(provider.Anthropic, "claude-x", provider.WithInfo(func(info *ai.ModelInfo) {
		info.ContextWindow, info.Pricing.Input, info.Thinking = 500_000, 1, false
		info.Provider, info.ID = "other", "other-model" // cannot be edited
	}))
	if err != nil {
		t.Fatal(err)
	}
	info := m.Info()
	if info.Provider != provider.Anthropic || info.ID != "claude-x" || info.ContextWindow != 500_000 ||
		info.Thinking || info.Pricing.Input != 1 {
		t.Fatalf("info = %+v", info)
	}
	// The adapter prices the reply with the edited price.
	msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}))
	if err != nil {
		t.Fatal(err)
	}
	if msg.Usage.CostUSD != 1 {
		t.Fatalf("cost = %v, want 1", msg.Usage.CostUSD)
	}

	c, err := provider.ClassifierFromEnv(provider.OpenAI, "", provider.WithInfo(func(info *ai.ModelInfo) {
		info.Pricing.Input = 2
		info.Type = ai.ModelTypeChat // cannot be edited
	}))
	if err != nil {
		t.Fatal(err)
	}
	if info := c.Info(); info.Type != ai.ModelTypeClassifier || info.Pricing.Input != 2 || info.ContextWindow != 0 {
		t.Fatalf("classifier info = %+v", info)
	}

	// A compatible server takes no documents unless told.
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	cc, err := provider.FromEnv(provider.OpenAI, "local", provider.WithInfo(func(info *ai.ModelInfo) {
		info.Documents = true
	}))
	if err != nil {
		t.Fatal(err)
	}
	if info := cc.Info(); !info.Documents || !info.Images {
		t.Fatalf("compatible info = %+v", info)
	}

	i, err := provider.ImageFromEnv(provider.OpenAI, "", provider.WithInfo(func(info *ai.ModelInfo) {
		info.Pricing.Output = 40
	}))
	if err != nil {
		t.Fatal(err)
	}
	if info := i.Info(); info.Type != ai.ModelTypeImage || info.Pricing.Output != 40 {
		t.Fatalf("image info = %+v", info)
	}
}

func TestWithInfo_google(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+`{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"STOP"}],`+
			`"usageMetadata":{"promptTokenCount":1000000}}`+"\r\n\r\n")
	}))
	defer srv.Close()
	env(t, "GEMINI_API_KEY", "g", "GOOGLE_GEMINI_BASE_URL", srv.URL)
	m, err := provider.FromEnv(provider.Google, "gemini-x", provider.WithInfo(func(info *ai.ModelInfo) {
		info.MaxOutput, info.Pricing.Input = 1234, 1
	}))
	if err != nil {
		t.Fatal(err)
	}
	msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}))
	if err != nil {
		t.Fatal(err)
	}
	// The adapter sends the edited output limit and prices with the edited
	// price.
	if !strings.Contains(body, `"maxOutputTokens":1234`) || msg.Usage.CostUSD != 1 {
		t.Fatalf("cost = %v, body = %s", msg.Usage.CostUSD, body)
	}
}

func TestWithInfo_openAICodex(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+`{"type":"response.completed","response":{"status":"completed",`+
			`"output":[],"usage":{"input_tokens":1000000,"output_tokens":0}}}`+"\n\n")
	}))
	defer srv.Close()
	env(t)
	m, err := provider.New(provider.OpenAICodex, "gpt-x", provider.WithAPIKey(codexToken), provider.WithBaseURL(srv.URL),
		provider.WithInfo(func(info *ai.ModelInfo) { info.Pricing.Input = 1 }))
	if err != nil {
		t.Fatal(err)
	}
	msg, err := ai.Collect(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}))
	if err != nil {
		t.Fatal(err)
	}
	if msg.Usage.CostUSD != 1 {
		t.Fatalf("cost = %v, want the edited price", msg.Usage.CostUSD)
	}
}
