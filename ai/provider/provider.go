// Package provider picks an LLM adapter from the environment, for programs
// that let the user or operator choose the provider and model at run time:
// FromEnv for chat models, ClassifierFromEnv for classifier models,
// ImageFromEnv for image models and EmbeddingFromEnv for embedding models.
//
// The adapters follow pi's split between APIs and providers. An API is a
// wire format, implemented once in a package under ai/api that reads no
// environment and knows no provider: the provider name, endpoint, key and
// quirks (a Compat struct) are its inputs.
//
//	anthropic-messages       anthropicmessages.Model
//	bedrock-converse-stream  bedrockconverse.Model
//	openai-responses         openairesponses.Model
//	openai-completions       openaicompletions.Model
//	openai-decisions         openaidecisions.Model (classifiers)
//	openai-images            openaiimages.Model (images)
//	openai-embeddings        openaiembeddings.Model (embeddings)
//	typesafe-system-one      systemone.Model (classifiers: decision models)
//	google-generative-ai     googlegenai.Model
//
// A provider package fills them in: its name, default endpoint, keys from
// the environment and per-model quirks. It serves models through one or
// more APIs:
//
//	anthropic   anthropic.New (Anthropic Messages)
//	openai      openai.New (Responses), openai.NewCompletions (Chat Completions);
//	            openai.NewCompatible for compatible servers (Chat Completions)
//	azure       azure.New (Responses); azure.NewCompletions for non-OpenAI models
//	openrouter  openrouter.New: Anthropic Messages for anthropic/ models, Chat Completions otherwise
//	bedrock     bedrock.New (Bedrock Converse)
//	google      google.New (Google Generative AI)
//
// Classifier models are served by OpenAI (openai.NewClassifier, Decisions)
// and by the decision models of TypeSafe (typesafe.New) and OpenRouter
// (openrouter.NewClassifier) through System One. TypeSafe serves no chat
// models. Image and embedding models are served by OpenAI only
// (openai.NewImages, openai.NewEmbeddings).
//
// The constructors fill in the limits, prices and capabilities of the
// models package catalog knows; WithInfo edits them for the models
// FromEnv, ClassifierFromEnv, ImageFromEnv and EmbeddingFromEnv return.
//
// API keys are read only from the environment, never from flags, which
// would show them in ps. Programs that need more control construct the
// adapters directly.
package provider

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/futurenestit/harness/ai"
	"github.com/futurenestit/harness/ai/api/openaicompletions"
	"github.com/futurenestit/harness/ai/provider/anthropic"
	"github.com/futurenestit/harness/ai/provider/azure"
	"github.com/futurenestit/harness/ai/provider/bedrock"
	"github.com/futurenestit/harness/ai/provider/google"
	"github.com/futurenestit/harness/ai/provider/openai"
	"github.com/futurenestit/harness/ai/provider/openrouter"
	"github.com/futurenestit/harness/ai/provider/typesafe"
)

// Provider names accepted by FromEnv, ClassifierFromEnv, ImageFromEnv and
// EmbeddingFromEnv.
const (
	Anthropic  = anthropic.Provider
	OpenAI     = openai.Provider
	Azure      = azure.Provider
	OpenRouter = openrouter.Provider
	Bedrock    = bedrock.Provider
	TypeSafe   = typesafe.Provider
	Google     = google.Provider
)

// Default model IDs, used when FromEnv, ClassifierFromEnv, ImageFromEnv or
// EmbeddingFromEnv is given no ID. Azure has none: its models are deployments, named by the
// resource's owner.
const (
	DefaultAnthropicModel            = "claude-sonnet-5-5"
	DefaultOpenAIModel               = "gpt-6-astra"
	DefaultOpenAIClassifierModel     = "gpt-6-luna"
	DefaultOpenAIImageModel          = "gpt-image-1"
	DefaultOpenAIEmbeddingModel      = "text-embedding-3-small"
	DefaultOpenRouterModel           = "anthropic/claude-sonnet-5.5"
	DefaultOpenRouterClassifierModel = "typesafe/jev-1.14"
	DefaultTypeSafeClassifierModel   = "jev-latest"
	DefaultBedrockModel              = "global.anthropic.claude-sonnet-4-6"
	DefaultGoogleModel               = "gemini-3.1-pro-preview"
)

// ResponseHeaderTimeout bounds the wait for a chat model's response to
// start. There is no overall timeout: a streamed reply may legitimately
// take minutes.
const ResponseHeaderTimeout = 2 * time.Minute

// ResultTimeout bounds the wait for a classifier, image or embedding
// model's response to start. Their responses are not streamed: they start only once the
// whole result is ready, and generating images may take minutes.
const ResultTimeout = 10 * time.Minute

// FromEnv returns model id of provider name.
//
// An empty name picks the first provider whose key is set:
// ANTHROPIC_API_KEY, OPENAI_API_KEY, OPENROUTER_API_KEY,
// AZURE_OPENAI_API_KEY, AWS_BEARER_TOKEN_BEDROCK, then GEMINI_API_KEY or
// GOOGLE_API_KEY. Bedrock may also be named explicitly to use the AWS
// credential chain (AWS_PROFILE, an IAM role…); its region comes from
// AWS_REGION or the AWS configuration.
//
// OpenAI uses the Responses API, or Chat Completions at OPENAI_BASE_URL
// when it is set, for compatible servers. Azure needs AZURE_OPENAI_BASE_URL
// or AZURE_OPENAI_RESOURCE_NAME, and id is the deployment name. An empty id
// selects the provider's Default…Model.
//
// FromEnv does no I/O beyond reading the environment.
func FromEnv(name, id string, opts ...Option) (ai.ChatModel, error) {
	c := newConfig(opts)
	m, err := chatFromEnv(name, id, c)
	if err != nil || c.editInfo == nil {
		return m, err
	}
	return editChatInfo(m, c.editInfo), nil
}

func chatFromEnv(name, id string, c config) (ai.ChatModel, error) {
	if name == "" {
		var err error
		if name, err = providerWithKey(); err != nil {
			return nil, err
		}
	}
	switch name {
	case Anthropic:
		key, err := requireEnv("ANTHROPIC_API_KEY")
		if err != nil {
			return nil, err
		}
		m := anthropic.New(key, cmp.Or(id, DefaultAnthropicModel))
		m.HTTPClient, m.MaxRetries = newHTTPClient(ResponseHeaderTimeout), c.maxRetries
		return m, nil
	case OpenAI:
		key, err := requireEnv("OPENAI_API_KEY")
		if err != nil {
			return nil, err
		}
		if base := os.Getenv("OPENAI_BASE_URL"); base != "" {
			m := openai.NewCompatible(base, key, cmp.Or(id, DefaultOpenAIModel))
			m.HTTPClient, m.MaxRetries = newHTTPClient(ResponseHeaderTimeout), c.maxRetries
			return m, nil
		}
		m := openai.New(key, cmp.Or(id, DefaultOpenAIModel))
		m.HTTPClient, m.MaxRetries = newHTTPClient(ResponseHeaderTimeout), c.maxRetries
		return m, nil
	case OpenRouter:
		key, err := requireEnv("OPENROUTER_API_KEY")
		if err != nil {
			return nil, err
		}
		m := openrouter.New(key, cmp.Or(id, DefaultOpenRouterModel))
		m.HTTPClient, m.MaxRetries = newHTTPClient(ResponseHeaderTimeout), c.maxRetries
		return m, nil
	case Azure:
		key, err := requireEnv("AZURE_OPENAI_API_KEY")
		if err != nil {
			return nil, err
		}
		if azure.BaseURL("") == "" {
			return nil, errors.New("AZURE_OPENAI_BASE_URL or AZURE_OPENAI_RESOURCE_NAME is not set")
		}
		if id == "" {
			return nil, errors.New("azure needs the deployment name as the model id")
		}
		m := azure.New(key, "", id)
		m.HTTPClient, m.MaxRetries = newHTTPClient(ResponseHeaderTimeout), c.maxRetries
		return m, nil
	case Bedrock:
		m := bedrock.New(os.Getenv("AWS_REGION"), cmp.Or(id, DefaultBedrockModel))
		m.HTTPClient, m.MaxRetries = newHTTPClient(ResponseHeaderTimeout), c.maxRetries
		return m, nil
	case Google:
		key, err := googleKey()
		if err != nil {
			return nil, err
		}
		m := google.New(key, cmp.Or(id, DefaultGoogleModel))
		m.HTTPClient, m.MaxRetries = newHTTPClient(ResponseHeaderTimeout), c.maxRetries
		return m, nil
	case TypeSafe:
		return nil, servesNo(name, "chat")
	}
	return nil, unknownProvider(name)
}

// ClassifierFromEnv returns classifier model id of provider name: OpenAI,
// TypeSafe or OpenRouter. An empty name picks the first whose key is set:
// OPENAI_API_KEY, TYPESAFE_API_KEY, then OPENROUTER_API_KEY.
//
// OpenAI uses the Decisions API. When OPENAI_BASE_URL is set, compatible
// servers having no Decisions API, the model is a Chat Completions model
// there that classifies from the logprobs of its answer
// (openaicompletions.Classifier). TypeSafe and OpenRouter serve decision
// models through System One, which does not retry: WithMaxRetries does not
// apply to them. An empty id selects the provider's
// Default…ClassifierModel.
//
// ClassifierFromEnv does no I/O beyond reading the environment.
func ClassifierFromEnv(name, id string, opts ...Option) (ai.ClassifierModel, error) {
	c := newConfig(opts)
	m, err := classifierFromEnv(name, id, c)
	if err != nil || c.editInfo == nil {
		return m, err
	}
	return editClassifierInfo(m, c.editInfo), nil
}

func classifierFromEnv(name, id string, c config) (ai.ClassifierModel, error) {
	if name == "" {
		var err error
		if name, err = classifierProviderWithKey(); err != nil {
			return nil, err
		}
	}
	switch name {
	case OpenAI:
		key, err := requireEnv("OPENAI_API_KEY")
		if err != nil {
			return nil, err
		}
		id = cmp.Or(id, DefaultOpenAIClassifierModel)
		if base := os.Getenv("OPENAI_BASE_URL"); base != "" {
			m := openai.NewCompatible(base, key, id)
			m.HTTPClient, m.MaxRetries = newHTTPClient(ResultTimeout), c.maxRetries
			return &openaicompletions.Classifier{Model: m}, nil
		}
		m := openai.NewClassifier(key, id)
		m.HTTPClient, m.MaxRetries = newHTTPClient(ResultTimeout), c.maxRetries
		return m, nil
	case TypeSafe:
		key, err := requireEnv("TYPESAFE_API_KEY")
		if err != nil {
			return nil, err
		}
		m := typesafe.New(key, cmp.Or(id, DefaultTypeSafeClassifierModel))
		m.HTTPClient = newHTTPClient(ResultTimeout)
		return m, nil
	case OpenRouter:
		key, err := requireEnv("OPENROUTER_API_KEY")
		if err != nil {
			return nil, err
		}
		m := openrouter.NewClassifier(key, cmp.Or(id, DefaultOpenRouterClassifierModel))
		m.HTTPClient = newHTTPClient(ResultTimeout)
		return m, nil
	case Anthropic, Azure, Bedrock, Google:
		return nil, servesNo(name, "classifier")
	}
	return nil, unknownProvider(name)
}

func classifierProviderWithKey() (string, error) {
	for _, p := range []struct{ name, env string }{
		{OpenAI, "OPENAI_API_KEY"},
		{TypeSafe, "TYPESAFE_API_KEY"},
		{OpenRouter, "OPENROUTER_API_KEY"},
	} {
		if os.Getenv(p.env) != "" {
			return p.name, nil
		}
	}
	return "", errors.New("set OPENAI_API_KEY, TYPESAFE_API_KEY or OPENROUTER_API_KEY")
}

// ImageFromEnv returns image model id of provider name. Only OpenAI serves
// image models; an empty name picks it, and other providers return an
// error.
//
// OpenAI uses the Images API, at OPENAI_BASE_URL when it is set, as
// FromEnv does. An empty id selects DefaultOpenAIImageModel.
//
// ImageFromEnv does no I/O beyond reading the environment.
func ImageFromEnv(name, id string, opts ...Option) (ai.ImageModel, error) {
	c := newConfig(opts)
	key, err := openAIOnly(name, "image")
	if err != nil {
		return nil, err
	}
	m := openai.NewImages(key, cmp.Or(id, DefaultOpenAIImageModel))
	if base := os.Getenv("OPENAI_BASE_URL"); base != "" {
		// As openai.NewCompatible: OpenAI's account headers are not sent to
		// another server.
		m.BaseURL, m.Options = base, nil
	}
	m.HTTPClient, m.MaxRetries = newHTTPClient(ResultTimeout), c.maxRetries
	if c.editInfo != nil {
		return editImageInfo(m, c.editInfo), nil
	}
	return m, nil
}

// EmbeddingFromEnv returns embedding model id of provider name. Only OpenAI
// serves embedding models; an empty name picks it, and other providers
// return an error.
//
// OpenAI uses the Embeddings API, at OPENAI_BASE_URL when it is set, as
// FromEnv does. An empty id selects DefaultOpenAIEmbeddingModel.
//
// EmbeddingFromEnv does no I/O beyond reading the environment.
func EmbeddingFromEnv(name, id string, opts ...Option) (ai.EmbeddingModel, error) {
	c := newConfig(opts)
	key, err := openAIOnly(name, "embedding")
	if err != nil {
		return nil, err
	}
	m := openai.NewEmbeddings(key, cmp.Or(id, DefaultOpenAIEmbeddingModel))
	if base := os.Getenv("OPENAI_BASE_URL"); base != "" {
		// As openai.NewCompatible: OpenAI's account headers are not sent to
		// another server.
		m.BaseURL, m.Options = base, nil
	}
	m.HTTPClient, m.MaxRetries = newHTTPClient(ResultTimeout), c.maxRetries
	if c.editInfo != nil {
		return editEmbeddingInfo(m, c.editInfo), nil
	}
	return m, nil
}

// openAIOnly returns the OpenAI key for a kind of model that only OpenAI
// serves, or why name cannot serve it.
func openAIOnly(name, kind string) (string, error) {
	switch name {
	case "", OpenAI:
		return requireEnv("OPENAI_API_KEY")
	case Anthropic, OpenRouter, Azure, Bedrock, TypeSafe, Google:
		return "", fmt.Errorf("%w: only %s does", servesNo(name, kind), OpenAI)
	}
	return "", unknownProvider(name)
}

func servesNo(name, kind string) error {
	return fmt.Errorf("provider %s serves no %s models", name, kind)
}

func unknownProvider(name string) error {
	return fmt.Errorf("unknown provider %q: want %s, %s, %s, %s, %s, %s or %s",
		name, Anthropic, OpenAI, OpenRouter, Azure, Bedrock, Google, TypeSafe)
}

// An Option configures the model FromEnv, ClassifierFromEnv, ImageFromEnv
// or EmbeddingFromEnv returns.
type Option func(*config)

type config struct {
	maxRetries *int
	editInfo   func(*ai.ModelInfo)
}

func newConfig(opts []Option) config {
	var c config
	for _, o := range opts {
		o(&c)
	}
	return c
}

// WithMaxRetries sets how many times the SDK repeats a request that fails
// before the reply starts. Without it the SDK's default applies. Set 0
// when wrapping the model in ai/retry: the two would multiply. Models
// without an SDK (System One) never repeat a request.
func WithMaxRetries(n int) Option {
	return func(c *config) { c.maxRetries = &n }
}

// WithInfo edits the model's ModelInfo after the catalog filled it in
// (package catalog), for models it does not know (Azure deployments,
// compatible servers) or knows wrong. Provider, ID and Type cannot be
// edited. The model reports the edited info and uses the limits, prices
// and settings the adapter has (OpenAI's reasoning, image input); edited
// capabilities without one only change what it reports. The model returned
// wraps the adapter.
func WithInfo(edit func(*ai.ModelInfo)) Option {
	return func(c *config) { c.editInfo = edit }
}

func providerWithKey() (string, error) {
	for _, p := range []struct{ name, env string }{
		{Anthropic, "ANTHROPIC_API_KEY"},
		{OpenAI, "OPENAI_API_KEY"},
		{OpenRouter, "OPENROUTER_API_KEY"},
		{Azure, "AZURE_OPENAI_API_KEY"},
		{Bedrock, "AWS_BEARER_TOKEN_BEDROCK"},
		{Google, "GEMINI_API_KEY"},
		{Google, "GOOGLE_API_KEY"},
	} {
		if os.Getenv(p.env) != "" {
			return p.name, nil
		}
	}
	return "", errors.New("set ANTHROPIC_API_KEY, OPENAI_API_KEY, OPENROUTER_API_KEY, AZURE_OPENAI_API_KEY, " +
		"AWS_BEARER_TOKEN_BEDROCK or GEMINI_API_KEY, or name the bedrock provider to use AWS credentials")
}

// googleKey returns GEMINI_API_KEY, else GOOGLE_API_KEY, as google.New
// reads them.
func googleKey() (string, error) {
	if key := cmp.Or(os.Getenv("GEMINI_API_KEY"), os.Getenv("GOOGLE_API_KEY")); key != "" {
		return key, nil
	}
	return "", errors.New("GEMINI_API_KEY or GOOGLE_API_KEY is not set")
}

func requireEnv(env string) (string, error) {
	if v := os.Getenv(env); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("%s is not set", env)
}

// newHTTPClient returns a client whose responses must start within
// headerTimeout.
func newHTTPClient(headerTimeout time.Duration) *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = headerTimeout
	return &http.Client{Transport: t}
}
