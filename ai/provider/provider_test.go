package provider_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/futurenestit/harness/ai"
	"github.com/futurenestit/harness/ai/api/anthropicmessages"
	"github.com/futurenestit/harness/ai/api/bedrockconverse"
	"github.com/futurenestit/harness/ai/api/googlegenai"
	"github.com/futurenestit/harness/ai/api/openaicompletions"
	"github.com/futurenestit/harness/ai/api/openaidecisions"
	"github.com/futurenestit/harness/ai/api/openaiembeddings"
	"github.com/futurenestit/harness/ai/api/openaiimages"
	"github.com/futurenestit/harness/ai/api/openairesponses"
	"github.com/futurenestit/harness/ai/api/systemone"
	"github.com/futurenestit/harness/ai/provider"
	"github.com/futurenestit/harness/ai/provider/openrouter"
)

func TestFromEnvAzureNeedsEndpointAndDeployment(t *testing.T) {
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
		"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_GEMINI_BASE_URL",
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

func TestFromEnvPicksFirstKey(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  []string
		want string // provider of the model
	}{
		{"anthropic first", []string{"ANTHROPIC_API_KEY", "a", "OPENAI_API_KEY", "o"}, provider.Anthropic},
		{"openai", []string{"OPENAI_API_KEY", "o", "OPENROUTER_API_KEY", "r"}, provider.OpenAI},
		{"openrouter", []string{"OPENROUTER_API_KEY", "r", "AZURE_OPENAI_API_KEY", "z"}, provider.OpenRouter},
		{"azure", []string{"AZURE_OPENAI_API_KEY", "z", "AZURE_OPENAI_RESOURCE_NAME", "res", "AWS_BEARER_TOKEN_BEDROCK", "b"}, provider.Azure},
		{"bedrock", []string{"AWS_BEARER_TOKEN_BEDROCK", "b", "GEMINI_API_KEY", "g"}, provider.Bedrock},
		{"gemini key", []string{"GEMINI_API_KEY", "g"}, provider.Google},
		{"google api key", []string{"GOOGLE_API_KEY", "o"}, provider.Google},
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

func TestFromEnvNoKey(t *testing.T) {
	env(t)
	if _, err := provider.FromEnv("", ""); err == nil {
		t.Fatal("no error without a key")
	}
}

func TestFromEnvExplicit(t *testing.T) {
	env(t, "ANTHROPIC_API_KEY", "a", "OPENAI_API_KEY", "o", "OPENAI_BASE_URL", "http://localhost:1234/v1", "AWS_REGION", "eu-west-1")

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

func TestFromEnvGoogle(t *testing.T) {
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

func TestFromEnvRouters(t *testing.T) {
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

func TestFromEnvErrors(t *testing.T) {
	env(t)
	for name, want := range map[string]string{
		provider.Anthropic:  "ANTHROPIC_API_KEY",
		provider.OpenAI:     "OPENAI_API_KEY",
		provider.OpenRouter: "OPENROUTER_API_KEY",
		provider.Azure:      "AZURE_OPENAI_API_KEY",
		provider.TypeSafe:   "serves no chat models",
		provider.Google:     "GEMINI_API_KEY or GOOGLE_API_KEY",
		"gemini":            "unknown provider",
	} {
		m, err := provider.FromEnv(name, "")
		if err == nil || !strings.Contains(err.Error(), want) || m != nil {
			t.Errorf("FromEnv(%q) = %v, %v; want error about %s", name, m, err, want)
		}
	}
}

func TestFromEnvMaxRetries(t *testing.T) {
	env(t, "ANTHROPIC_API_KEY", "a", "OPENAI_API_KEY", "o", "OPENROUTER_API_KEY", "r",
		"AZURE_OPENAI_API_KEY", "z", "AZURE_OPENAI_RESOURCE_NAME", "res", "GEMINI_API_KEY", "g")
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
	for _, name := range []string{provider.Anthropic, provider.OpenAI, provider.OpenRouter, provider.Azure, provider.Bedrock, provider.Google} {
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

func TestClassifierFromEnvDecisionModels(t *testing.T) {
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
		"":                  "OPENAI_API_KEY, TYPESAFE_API_KEY or OPENROUTER_API_KEY",
		provider.OpenAI:     "OPENAI_API_KEY",
		provider.TypeSafe:   "TYPESAFE_API_KEY",
		provider.OpenRouter: "OPENROUTER_API_KEY",
		provider.Anthropic:  "serves no classifier models",
		provider.Azure:      "serves no classifier models",
		provider.Bedrock:    "serves no classifier models",
		provider.Google:     "serves no classifier models",
		"gemini":            "unknown provider",
	} {
		c, err := provider.ClassifierFromEnv(name, "")
		if err == nil || !strings.Contains(err.Error(), want) || c != nil {
			t.Errorf("ClassifierFromEnv(%q) = %v, %v; want error about %s", name, c, err, want)
		}
	}

	env(t, "ANTHROPIC_API_KEY", "a", "OPENROUTER_API_KEY", "r", "AZURE_OPENAI_API_KEY", "z",
		"AWS_BEARER_TOKEN_BEDROCK", "b", "TYPESAFE_API_KEY", "t")
	for name, want := range map[string]string{
		"":                  "OPENAI_API_KEY",
		provider.OpenAI:     "OPENAI_API_KEY",
		provider.Anthropic:  "serves no image models",
		provider.OpenRouter: "serves no image models",
		provider.Azure:      "serves no image models",
		provider.Bedrock:    "serves no image models",
		provider.TypeSafe:   "serves no image models",
		provider.Google:     "serves no image models",
		"gemini":            "unknown provider",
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
