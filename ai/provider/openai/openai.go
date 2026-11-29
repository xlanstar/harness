// Package openai is the OpenAI provider: OpenAI's models at
// api.openai.com, and OpenAI-compatible servers (vLLM, llama.cpp,
// Ollama…).
//
// OpenAI's models use the Responses API (New, package openairesponses),
// which replays their encrypted reasoning across turns without storing
// anything; NewCompletions serves them through Chat Completions (package
// openaicompletions). Compatible servers implement Chat Completions only
// (NewCompatible). NewClassifier serves classifier models (gpt-6-luna)
// through the Decisions API (package openaidecisions), as pi does; a Chat
// Completions model can also classify from the logprobs of its answer
// through openaicompletions.Classifier. NewImages serves image models
// through the Images API (package openaiimages), and NewEmbeddings
// embedding models through the Embeddings API (package openaiembeddings).
//
// The constructors' HTTPClient fails a response that has not started within
// two minutes, or ten for classifier, image and embedding models, whose
// results are sent only once they are ready.
package openai

import (
	"cmp"
	"os"

	"github.com/openai/openai-go/v3/option"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/openaicompletions"
	"github.com/xlanstar/harness/ai/api/openaidecisions"
	"github.com/xlanstar/harness/ai/api/openaiembeddings"
	"github.com/xlanstar/harness/ai/api/openaiimages"
	"github.com/xlanstar/harness/ai/api/openairesponses"
	"github.com/xlanstar/harness/ai/catalog"
	"github.com/xlanstar/harness/ai/internal/gpt"
	"github.com/xlanstar/harness/ai/internal/httpclient"
)

// Provider is the provider name reported on messages.
const Provider = "openai"

// BaseURL is OpenAI's API.
const BaseURL = "https://api.openai.com/v1"

// completionsCompat is how OpenAI's Chat Completions API departs from the
// compatible servers' common ground: its reasoning models take the
// developer role, and it takes tool call IDs of at most 40 characters.
var completionsCompat = openaicompletions.Compat{DeveloperRole: true, MaxToolIDLength: 40, PromptCacheKey: true}

// New returns model id served by OpenAI through the Responses API.
//
// An empty apiKey defaults to OPENAI_API_KEY. OPENAI_ORG_ID and
// OPENAI_PROJECT_ID, when set, are sent as the organization and project
// headers. The environment is read once, here.
//
// The context window, output limit, prices and reasoning of a model the
// catalog knows come from it (package catalog); other models reason when
// their id names an OpenAI reasoning model.
func New(apiKey, id string) *openairesponses.Model {
	m := &openairesponses.Model{
		Provider: Provider, BaseURL: BaseURL, APIKey: apiKeyOrEnv(apiKey), ID: id,
		Reasoning: gpt.IsReasoning(id), Options: accountOptions(),
		HTTPClient: httpclient.New(httpclient.ResponseHeaderTimeout),
	}
	if info, ok := catalog.Lookup(Provider, ai.ModelTypeChat, id); ok {
		m.ContextWindow, m.MaxOutput, m.Pricing, m.Reasoning = info.ContextWindow, info.MaxOutput, info.Pricing, info.Thinking
	}
	return m
}

// NewCompletions returns model id served by OpenAI through the Chat
// Completions API. Arguments, environment and catalog are as for New; the
// catalog sets the image and document input too: OpenAI's models read PDFs
// as text and page images, so only vision models take them.
func NewCompletions(apiKey, id string) *openaicompletions.Model {
	m := &openaicompletions.Model{
		Provider: Provider, BaseURL: BaseURL, APIKey: apiKeyOrEnv(apiKey), ID: id,
		Reasoning: gpt.IsReasoning(id), Documents: true, Compat: completionsCompat, Options: accountOptions(),
		HTTPClient: httpclient.New(httpclient.ResponseHeaderTimeout),
	}
	if info, ok := catalog.Lookup(Provider, ai.ModelTypeChat, id); ok {
		m.ContextWindow, m.MaxOutput, m.Pricing = info.ContextWindow, info.MaxOutput, info.Pricing
		m.Reasoning, m.TextOnly, m.Documents = info.Thinking, !info.Images, info.Images
	}
	return m
}

// NewCompatible returns model id served by the OpenAI-compatible server at
// baseURL (e.g. "http://localhost:11434/v1") through Chat Completions. The
// provider name is Provider; set the model's Provider to name the server,
// and its Compat for the server's quirks. apiKey may be empty: nothing is
// read from the environment.
func NewCompatible(baseURL, apiKey, id string) *openaicompletions.Model {
	return &openaicompletions.Model{
		Provider: Provider, BaseURL: baseURL, APIKey: apiKey, ID: id, Reasoning: gpt.IsReasoning(id),
		HTTPClient: httpclient.New(httpclient.ResponseHeaderTimeout),
	}
}

// NewImages returns image model id (e.g. "gpt-image-1") served by OpenAI
// through the Images API. Arguments and environment are as for New.
func NewImages(apiKey, id string) *openaiimages.Model {
	return &openaiimages.Model{
		Provider: Provider, BaseURL: BaseURL, APIKey: apiKeyOrEnv(apiKey), ID: id, Options: accountOptions(),
		HTTPClient: httpclient.New(httpclient.ResultTimeout),
	}
}

// NewEmbeddings returns embedding model id (e.g. "text-embedding-3-small")
// served by OpenAI through the Embeddings API. Arguments and environment
// are as for New. The catalog's source has no embedding models: set
// Pricing and ContextWindow to have them.
func NewEmbeddings(apiKey, id string) *openaiembeddings.Model {
	return &openaiembeddings.Model{
		Provider: Provider, BaseURL: BaseURL, APIKey: apiKeyOrEnv(apiKey), ID: id, Options: accountOptions(),
		HTTPClient: httpclient.New(httpclient.ResultTimeout),
	}
}

// NewClassifier returns classifier model id (e.g. "gpt-6-luna") served by
// OpenAI through the Decisions API. Arguments and environment are as for
// New; the key must be an API key. The prices of a model the catalog knows
// come from it.
func NewClassifier(apiKey, id string) *openaidecisions.Model {
	m := &openaidecisions.Model{
		Provider: Provider, BaseURL: BaseURL, APIKey: apiKeyOrEnv(apiKey), ID: id, Options: accountOptions(),
		HTTPClient: httpclient.New(httpclient.ResultTimeout),
	}
	if info, ok := catalog.Lookup(Provider, ai.ModelTypeClassifier, id); ok {
		m.Pricing = info.Pricing
	}
	return m
}

func apiKeyOrEnv(apiKey string) string { return cmp.Or(apiKey, os.Getenv("OPENAI_API_KEY")) }

// accountOptions returns the organization and project headers from the
// environment.
func accountOptions() []option.RequestOption {
	var opts []option.RequestOption
	if v := os.Getenv("OPENAI_ORG_ID"); v != "" {
		opts = append(opts, option.WithOrganization(v))
	}
	if v := os.Getenv("OPENAI_PROJECT_ID"); v != "" {
		opts = append(opts, option.WithProject(v))
	}
	return opts
}
