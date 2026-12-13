// Package provider picks an LLM adapter by provider name, for programs
// that let the user or operator choose the provider and model at run time:
// FromEnv for chat models, ClassifierFromEnv for classifier models,
// ImageFromEnv for image models and EmbeddingFromEnv for embedding models,
// with keys from the environment; New for chat models with the keys a
// program holds.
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
//	anthropic    anthropic.New, anthropic.NewSubscription (Anthropic Messages)
//	openai       openai.New (Responses), openai.NewCompletions (Chat Completions);
//	             openai.NewCompatible for compatible servers (Chat Completions)
//	openai-codex openaicodex.New (Responses, on a ChatGPT subscription)
//	azure        azure.New (Responses); azure.NewCompletions for non-OpenAI models
//	openrouter   openrouter.New: Anthropic Messages for anthropic/ models, Chat Completions otherwise
//	bedrock      bedrock.New (Bedrock Converse)
//	google       google.New (Google Generative AI)
//	deepseek     deepseek.New (Chat Completions)
//
// Classifier models are served by OpenAI (openai.NewClassifier, Decisions)
// and by the decision models of TypeSafe (typesafe.New) and OpenRouter
// (openrouter.NewClassifier) through System One. TypeSafe serves no chat
// models. Image and embedding models are served by OpenAI only
// (openai.NewImages, openai.NewEmbeddings).
//
// The constructors fill in the limits, prices and capabilities of the
// models package catalog knows; WithInfo edits them for the models New,
// FromEnv, ClassifierFromEnv, ImageFromEnv and EmbeddingFromEnv return.
//
// The …FromEnv functions are for CLIs and operators: they read keys only
// from the environment, never from flags, which would show them in ps. New
// is for programs that hold keys themselves, e.g. one per tenant: the key
// and endpoint come only from its options, so a tenant without a key gets
// an error, not the operator's key. Programs that need more control
// construct the adapters directly.
//
// Anthropic and OpenAI Codex also sign in with the OAuth access tokens of
// subscriptions (package oauth): New takes an oauth.TokenSource with
// WithTokenSource, and FromEnv uses the sign-in their CLIs keep when no key
// is set.
package provider

import (
	"cmp"
	"errors"
	"fmt"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/openai/openai-go/v3/option"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/anthropicmessages"
	"github.com/xlanstar/harness/ai/api/openaicompletions"
	"github.com/xlanstar/harness/ai/api/openaiembeddings"
	"github.com/xlanstar/harness/ai/api/openaiimages"
	"github.com/xlanstar/harness/ai/internal/httpclient"
	"github.com/xlanstar/harness/ai/oauth"
	"github.com/xlanstar/harness/ai/provider/anthropic"
	"github.com/xlanstar/harness/ai/provider/azure"
	"github.com/xlanstar/harness/ai/provider/bedrock"
	"github.com/xlanstar/harness/ai/provider/deepseek"
	"github.com/xlanstar/harness/ai/provider/google"
	"github.com/xlanstar/harness/ai/provider/openai"
	"github.com/xlanstar/harness/ai/provider/openaicodex"
	"github.com/xlanstar/harness/ai/provider/openrouter"
	"github.com/xlanstar/harness/ai/provider/typesafe"
	"github.com/xlanstar/harness/ai/retry"
)

// Provider names accepted by New, FromEnv, ClassifierFromEnv, ImageFromEnv
// and EmbeddingFromEnv.
const (
	Anthropic   = anthropic.Provider
	OpenAI      = openai.Provider
	OpenAICodex = openaicodex.Provider
	Azure       = azure.Provider
	OpenRouter  = openrouter.Provider
	Bedrock     = bedrock.Provider
	TypeSafe    = typesafe.Provider
	Google      = google.Provider
	DeepSeek    = deepseek.Provider
)

// Default model IDs, used when New, FromEnv, ClassifierFromEnv,
// ImageFromEnv or EmbeddingFromEnv is given no ID. Azure has none: its
// models are deployments, named by the resource's owner.
const (
	DefaultAnthropicModel            = "claude-sonnet-5-5"
	DefaultOpenAIModel               = "gpt-6-astra"
	DefaultOpenAICodexModel          = "gpt-6-astra"
	DefaultOpenAIClassifierModel     = "gpt-6-luna"
	DefaultOpenAIImageModel          = "gpt-image-1"
	DefaultOpenAIEmbeddingModel      = "text-embedding-3-small"
	DefaultOpenRouterModel           = "anthropic/claude-sonnet-5.5"
	DefaultOpenRouterClassifierModel = "typesafe/jev-1.14"
	DefaultTypeSafeClassifierModel   = "jev-latest"
	DefaultBedrockModel              = "global.anthropic.claude-sonnet-4-6"
	DefaultGoogleModel               = "gemini-3.1-pro-preview"
	DefaultDeepSeekModel             = "deepseek-v4-pro"
)

// ResponseHeaderTimeout bounds the wait for a chat model's response to
// start, in the HTTPClient the provider constructors give their models.
// There is no overall timeout: a streamed reply may legitimately take
// minutes.
const ResponseHeaderTimeout = httpclient.ResponseHeaderTimeout

// ResultTimeout bounds the wait for a classifier, image or embedding
// model's response to start, in the HTTPClient the provider constructors
// give their models. Their responses are not streamed: they start only
// once the whole result is ready, and generating images may take minutes.
const ResultTimeout = httpclient.ResultTimeout

// New returns model id of provider name, built from the key, endpoint and
// region the options give; nothing is read from the environment, so a
// missing key is an error rather than the operator's key. name is
// required.
//
// Every provider needs WithAPIKey but OpenAI with WithBaseURL: a compatible
// server, over Chat Completions, may take no key. For Anthropic the key may
// be a Claude subscription's OAuth token. For OpenAI Codex it is the OAuth
// access token of a ChatGPT sign-in. Neither is refreshed: long-lived
// programs sign Anthropic and OpenAI Codex in with WithTokenSource instead,
// e.g. an oauth.Source. Azure
// needs WithBaseURL, its resource, and id is the deployment name. Bedrock
// takes a Bedrock API key, sent as a bearer token, and needs WithRegion; for
// the AWS credential chain (AWS_PROFILE, an IAM role…), which is read from
// the environment, use FromEnv or bedrock.New. An empty id selects the
// provider's Default…Model.
//
// New does no I/O.
func New(name, id string, opts ...Option) (ai.ChatModel, error) {
	c := newConfig(opts)
	e, err := optionEndpoint(name, c)
	if err != nil {
		return nil, err
	}
	m, err := chatModel(name, id, e, c)
	if err != nil {
		return nil, err
	}
	return c.wrapChat(m), nil
}

// FromEnv returns model id of provider name.
//
// An empty name picks the first provider whose key is set:
// ANTHROPIC_API_KEY (or ANTHROPIC_AUTH_TOKEN, CLAUDE_CODE_OAUTH_TOKEN),
// OPENAI_API_KEY, OPENROUTER_API_KEY, AZURE_OPENAI_API_KEY,
// AWS_BEARER_TOKEN_BEDROCK, GEMINI_API_KEY or GOOGLE_API_KEY, then
// DEEPSEEK_API_KEY. Bedrock may also be named explicitly to use the AWS
// credential chain (AWS_PROFILE, an IAM role…); its region comes from
// AWS_REGION or the AWS configuration.
//
// Anthropic takes the OAuth token of a Claude subscription
// (`claude setup-token`) in CLAUDE_CODE_OAUTH_TOKEN, or in any of its key
// variables (anthropic.New). Named without any of them set, it signs in
// with the sign-in Claude Code keeps in .credentials.json under
// CLAUDE_CONFIG_DIR (default ~/.claude), read when a request needs a token
// and refreshed as it nears expiry (anthropic.NewTokenSource); an empty name
// does not pick it so.
//
// OpenAI Codex, which serves ChatGPT subscriptions, signs in with
// OPENAI_CODEX_TOKEN, an OAuth access token, else with the sign-in Codex
// CLI keeps (`codex login`) in auth.json under CODEX_HOME (default
// ~/.codex), read when a request needs a token and refreshed as it nears
// expiry (openaicodex.NewTokenSource). An empty name picks it only for
// OPENAI_CODEX_TOKEN, after the providers above.
//
// OpenAI uses the Responses API, or Chat Completions at OPENAI_BASE_URL
// when it is set, for compatible servers. Azure needs AZURE_OPENAI_BASE_URL
// or AZURE_OPENAI_RESOURCE_NAME, and id is the deployment name. An empty id
// selects the provider's Default…Model.
//
// FromEnv does no I/O beyond reading the environment.
func FromEnv(name, id string, opts ...Option) (ai.ChatModel, error) {
	c := newConfig(opts)
	if err := c.checkEnvOnly("FromEnv"); err != nil {
		return nil, err
	}
	if name == "" {
		var err error
		if name, err = providerWithKey(); err != nil {
			return nil, err
		}
	}
	e, err := envEndpoint(name)
	if err != nil {
		return nil, err
	}
	m, err := chatModel(name, id, e, c)
	if err != nil {
		return nil, err
	}
	return c.wrapChat(m), nil
}

// chatEndpoint is where a chat model sends its requests and the key they
// carry.
type chatEndpoint struct {
	apiKey string
	// tokens signs Anthropic and OpenAI Codex in with OAuth, in place of
	// apiKey.
	tokens oauth.TokenSource
	// baseURL replaces the provider's default endpoint; for OpenAI it is a
	// compatible server, for Azure the resource (required).
	baseURL string
	region  string // Bedrock's; "" is the AWS configuration's
	// isExplicit keeps out what the provider packages and SDKs take from
	// the environment on their own: OpenAI's account headers, Azure's API
	// version and the AWS configuration.
	isExplicit bool
}

// optionEndpoint returns the endpoint of provider name the options give, or
// what New is missing to build it.
func optionEndpoint(name string, c config) (chatEndpoint, error) {
	e := chatEndpoint{apiKey: c.apiKey, tokens: c.tokens, baseURL: c.baseURL, region: c.region, isExplicit: true}
	if c.tokens != nil {
		switch {
		case name != Anthropic && name != OpenAICodex:
			return e, fmt.Errorf("%s does not sign in with oauth: WithTokenSource is for %s and %s", name, Anthropic, OpenAICodex)
		case c.apiKey != "":
			return e, errors.New("WithAPIKey and WithTokenSource both sign the requests in: set one")
		}
		return e, nil
	}
	switch name {
	case "":
		return e, errors.New("New needs the provider name")
	case OpenAI:
		if e.baseURL != "" {
			return e, nil
		}
	case Azure:
		if e.baseURL == "" {
			return e, errors.New("azure needs WithBaseURL: the resource's endpoint or name")
		}
	case Bedrock:
		if e.apiKey == "" || e.region == "" {
			return e, errors.New("bedrock needs WithAPIKey and WithRegion; " +
				"use FromEnv or bedrock.New for the AWS credential chain")
		}
	case Anthropic, OpenRouter, Google, OpenAICodex, DeepSeek:
	case TypeSafe:
		return e, servesNo(name, "chat")
	default:
		return e, unknownProvider(name)
	}
	if e.apiKey == "" {
		return e, fmt.Errorf("%s needs WithAPIKey: New does not read the environment", name)
	}
	return e, nil
}

// envEndpoint returns the endpoint of provider name from the environment,
// or which variable is missing. Names that serve no chat models get no
// error here: chatModel reports them.
func envEndpoint(name string) (chatEndpoint, error) {
	var (
		e   chatEndpoint
		err error
	)
	switch name {
	case Anthropic:
		// Without a key, anthropic.New reads the bearer tokens itself.
		e.apiKey = os.Getenv("ANTHROPIC_API_KEY")
		if e.apiKey == "" && os.Getenv("ANTHROPIC_AUTH_TOKEN") == "" && os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") == "" {
			e.tokens = anthropic.NewTokenSource("")
		}
		e.baseURL = os.Getenv("ANTHROPIC_BASE_URL")
	case OpenAI:
		e.apiKey, err = requireEnv("OPENAI_API_KEY")
		e.baseURL = os.Getenv("OPENAI_BASE_URL")
	case OpenAICodex:
		e.apiKey = os.Getenv("OPENAI_CODEX_TOKEN")
		if e.apiKey == "" {
			e.tokens = openaicodex.NewTokenSource("")
		}
	case OpenRouter:
		e.apiKey, err = requireEnv("OPENROUTER_API_KEY")
	case Azure:
		if e.apiKey, err = requireEnv("AZURE_OPENAI_API_KEY"); err != nil {
			return e, err
		}
		if e.baseURL = azure.BaseURL(""); e.baseURL == "" {
			err = errors.New("AZURE_OPENAI_BASE_URL or AZURE_OPENAI_RESOURCE_NAME is not set")
		}
	case Bedrock:
		e.region = os.Getenv("AWS_REGION")
	case Google:
		e.apiKey, err = googleKey()
		e.baseURL = os.Getenv("GOOGLE_GEMINI_BASE_URL")
	case DeepSeek:
		e.apiKey, err = requireEnv("DEEPSEEK_API_KEY")
	}
	return e, err
}

func anthropicModel(e chatEndpoint, id string) *anthropicmessages.Model {
	if e.tokens != nil {
		return anthropic.NewSubscription(e.tokens, id)
	}
	return anthropic.New(e.apiKey, id)
}

// chatModel returns model id of provider name at e, for New and FromEnv
// alike.
func chatModel(name, id string, e chatEndpoint, c config) (ai.ChatModel, error) {
	switch name {
	case Anthropic:
		m := anthropicModel(e, cmp.Or(id, DefaultAnthropicModel))
		m.BaseURL, m.MaxRetries = cmp.Or(e.baseURL, anthropic.BaseURL), c.maxRetries
		return m, nil
	case OpenAI:
		id = cmp.Or(id, DefaultOpenAIModel)
		if e.baseURL != "" {
			m := openai.NewCompatible(e.baseURL, e.apiKey, id)
			m.MaxRetries = c.maxRetries
			return m, nil
		}
		m := openai.New(e.apiKey, id)
		if e.isExplicit {
			m.Options = nil
		}
		m.MaxRetries = c.maxRetries
		return m, nil
	case OpenAICodex:
		tokens := e.tokens
		if tokens == nil {
			tokens = oauth.StaticToken(e.apiKey)
		}
		m := openaicodex.New(tokens, cmp.Or(id, DefaultOpenAICodexModel))
		m.BaseURL, m.MaxRetries = e.baseURL, c.maxRetries
		return m, nil
	case OpenRouter:
		m := openrouter.New(e.apiKey, cmp.Or(id, DefaultOpenRouterModel))
		m.BaseURL, m.MaxRetries = e.baseURL, c.maxRetries
		return m, nil
	case Azure:
		if id == "" {
			return nil, errors.New("azure needs the deployment name as the model id")
		}
		m := azure.New(e.apiKey, e.baseURL, id)
		if e.isExplicit {
			// Only the key: azure.New also sends AZURE_OPENAI_API_VERSION,
			// which the v1 API does not need.
			m.Options = []option.RequestOption{option.WithHeader("api-key", e.apiKey)}
		}
		m.MaxRetries = c.maxRetries
		return m, nil
	case Bedrock:
		m := bedrock.New(e.region, cmp.Or(id, DefaultBedrockModel))
		m.APIKey, m.BaseURL, m.MaxRetries = e.apiKey, e.baseURL, c.maxRetries
		if e.isExplicit {
			m.Config = &aws.Config{}
		}
		return m, nil
	case Google:
		m := google.New(e.apiKey, cmp.Or(id, DefaultGoogleModel))
		m.BaseURL, m.MaxRetries = cmp.Or(e.baseURL, google.BaseURL), c.maxRetries
		return m, nil
	case DeepSeek:
		m := deepseek.New(e.apiKey, cmp.Or(id, DefaultDeepSeekModel))
		m.BaseURL, m.MaxRetries = cmp.Or(e.baseURL, deepseek.BaseURL), c.maxRetries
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
// apply to them, WithRetry does. An empty id selects the provider's
// Default…ClassifierModel.
//
// ClassifierFromEnv does no I/O beyond reading the environment.
func ClassifierFromEnv(name, id string, opts ...Option) (ai.ClassifierModel, error) {
	c := newConfig(opts)
	if err := c.checkEnvOnly("ClassifierFromEnv"); err != nil {
		return nil, err
	}
	m, err := classifierFromEnv(name, id, c)
	if err != nil {
		return nil, err
	}
	return c.wrapClassifier(m), nil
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
			// A chat constructor, but a classifier's reply starts only once
			// the whole result is ready.
			m.HTTPClient, m.MaxRetries = httpclient.New(ResultTimeout), c.maxRetries
			return &openaicompletions.Classifier{Model: m}, nil
		}
		m := openai.NewClassifier(key, id)
		m.MaxRetries = c.maxRetries
		return m, nil
	case TypeSafe:
		key, err := requireEnv("TYPESAFE_API_KEY")
		if err != nil {
			return nil, err
		}
		m := typesafe.New(key, cmp.Or(id, DefaultTypeSafeClassifierModel))
		return m, nil
	case OpenRouter:
		key, err := requireEnv("OPENROUTER_API_KEY")
		if err != nil {
			return nil, err
		}
		m := openrouter.NewClassifier(key, cmp.Or(id, DefaultOpenRouterClassifierModel))
		return m, nil
	case Anthropic, OpenAICodex, Azure, Bedrock, Google, DeepSeek:
		return nil, servesNo(name, "classifier")
	}
	return nil, unknownProvider(name)
}

func classifierProviderWithKey() (string, error) {
	for _, p := range []struct{ name, env string }{
		{name: OpenAI, env: "OPENAI_API_KEY"},
		{name: TypeSafe, env: "TYPESAFE_API_KEY"},
		{name: OpenRouter, env: "OPENROUTER_API_KEY"},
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
	if err := c.checkEnvOnly("ImageFromEnv"); err != nil {
		return nil, err
	}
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
	m.MaxRetries = c.maxRetries
	return c.wrapImage(m), nil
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
	if err := c.checkEnvOnly("EmbeddingFromEnv"); err != nil {
		return nil, err
	}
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
	m.MaxRetries = c.maxRetries
	return c.wrapEmbedding(m), nil
}

// openAIOnly returns the OpenAI key for a kind of model that only OpenAI
// serves, or why name cannot serve it.
func openAIOnly(name, kind string) (string, error) {
	switch name {
	case "", OpenAI:
		return requireEnv("OPENAI_API_KEY")
	case Anthropic, OpenAICodex, OpenRouter, Azure, Bedrock, TypeSafe, Google, DeepSeek:
		return "", fmt.Errorf("%w: only %s does", servesNo(name, kind), OpenAI)
	}
	return "", unknownProvider(name)
}

func servesNo(name, kind string) error {
	return fmt.Errorf("provider %s serves no %s models", name, kind)
}

func unknownProvider(name string) error {
	return fmt.Errorf("unknown provider %q: want %s, %s, %s, %s, %s, %s, %s, %s or %s",
		name, Anthropic, OpenAI, OpenAICodex, OpenRouter, Azure, Bedrock, Google, DeepSeek, TypeSafe)
}

// An Option configures the model New, FromEnv, ClassifierFromEnv,
// ImageFromEnv or EmbeddingFromEnv returns. WithAPIKey, WithTokenSource,
// WithBaseURL and WithRegion are for New: the …FromEnv functions fail with
// them rather than mix a key the program holds with the environment's.
type Option func(*config)

type config struct {
	maxRetries *int
	editInfo   func(*ai.ModelInfo)
	retry      *retry.Policy

	apiKey, baseURL, region string
	tokens                  oauth.TokenSource
	// hasNewOnlyOption reports WithAPIKey, WithTokenSource, WithBaseURL or
	// WithRegion.
	hasNewOnlyOption bool
}

func newConfig(opts []Option) config {
	var c config
	for _, o := range opts {
		o(&c)
	}
	if c.retry != nil {
		c.maxRetries = new(0)
	}
	return c
}

// checkEnvOnly reports options that fn, a …FromEnv function, does not take.
func (c config) checkEnvOnly(fn string) error {
	if c.hasNewOnlyOption {
		return fmt.Errorf("%s reads keys and endpoints from the environment: "+
			"WithAPIKey, WithTokenSource, WithBaseURL and WithRegion are for New", fn)
	}
	return nil
}

func (c config) wrapChat(m ai.ChatModel) ai.ChatModel {
	if c.editInfo != nil {
		m = editChatInfo(m, c.editInfo)
	}
	if c.retry != nil {
		m = retry.Wrap(m, *c.retry)
	}
	return m
}

func (c config) wrapClassifier(m ai.ClassifierModel) ai.ClassifierModel {
	if c.editInfo != nil {
		m = editClassifierInfo(m, c.editInfo)
	}
	if c.retry != nil {
		m = retry.WrapClassifier(m, *c.retry)
	}
	return m
}

func (c config) wrapImage(a *openaiimages.Model) ai.ImageModel {
	var m ai.ImageModel = a
	if c.editInfo != nil {
		m = editImageInfo(a, c.editInfo)
	}
	if c.retry != nil {
		m = retry.WrapImage(m, *c.retry)
	}
	return m
}

func (c config) wrapEmbedding(a *openaiembeddings.Model) ai.EmbeddingModel {
	var m ai.EmbeddingModel = a
	if c.editInfo != nil {
		m = editEmbeddingInfo(a, c.editInfo)
	}
	if c.retry != nil {
		m = retry.WrapEmbedding(m, *c.retry)
	}
	return m
}

// WithAPIKey sets the key New sends; for Bedrock, a Bedrock API key sent as
// a bearer token. New fails without one, but for OpenAI with WithBaseURL.
func WithAPIKey(key string) Option {
	return func(c *config) { c.apiKey, c.hasNewOnlyOption = key, true }
}

// WithTokenSource signs the requests of New's Anthropic and OpenAI Codex
// models in with the OAuth access tokens of a subscription, fetched before
// each request (an oauth.Source refreshes them), in place of WithAPIKey.
func WithTokenSource(tokens oauth.TokenSource) Option {
	return func(c *config) { c.tokens, c.hasNewOnlyOption = tokens, true }
}

// WithBaseURL sets the server New sends requests to. For OpenAI it is a
// compatible server, served over Chat Completions as FromEnv does at
// OPENAI_BASE_URL. For Azure it is the resource's endpoint or name
// (azure.BaseURL), which New requires. For the other providers it replaces
// the default endpoint (a proxy, a regional or VPC endpoint).
func WithBaseURL(url string) Option {
	return func(c *config) { c.baseURL, c.hasNewOnlyOption = url, true }
}

// WithRegion sets Bedrock's AWS region, which New requires for it. Other
// providers have no region.
func WithRegion(region string) Option {
	return func(c *config) { c.region, c.hasNewOnlyOption = region, true }
}

// WithRetry repeats the model's failed calls under p (package retry) and
// sets the SDK's MaxRetries to 0, as the two would multiply: it overrides
// WithMaxRetries. It wraps every model, System One's too, after WithInfo,
// so the model reports the edited info.
func WithRetry(p retry.Policy) Option {
	return func(c *config) { c.retry = &p }
}

// WithMaxRetries sets how many times the SDK repeats a request that fails
// before the reply starts. Without it the SDK's default applies. WithRetry
// overrides it. Models without an SDK (System One) never repeat a request.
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
		{name: Anthropic, env: "ANTHROPIC_API_KEY"},
		{name: Anthropic, env: "ANTHROPIC_AUTH_TOKEN"},
		{name: Anthropic, env: "CLAUDE_CODE_OAUTH_TOKEN"},
		{name: OpenAI, env: "OPENAI_API_KEY"},
		{name: OpenRouter, env: "OPENROUTER_API_KEY"},
		{name: Azure, env: "AZURE_OPENAI_API_KEY"},
		{name: Bedrock, env: "AWS_BEARER_TOKEN_BEDROCK"},
		{name: Google, env: "GEMINI_API_KEY"},
		{name: Google, env: "GOOGLE_API_KEY"},
		{name: DeepSeek, env: "DEEPSEEK_API_KEY"},
		{name: OpenAICodex, env: "OPENAI_CODEX_TOKEN"},
	} {
		if os.Getenv(p.env) != "" {
			return p.name, nil
		}
	}
	return "", errors.New("set ANTHROPIC_API_KEY, CLAUDE_CODE_OAUTH_TOKEN, OPENAI_API_KEY, OPENROUTER_API_KEY, AZURE_OPENAI_API_KEY, " +
		"AWS_BEARER_TOKEN_BEDROCK, GEMINI_API_KEY, DEEPSEEK_API_KEY or OPENAI_CODEX_TOKEN, or name the bedrock provider " +
		"to use AWS credentials or the openai-codex provider to use Codex CLI's sign-in")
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
