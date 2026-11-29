// Package openrouter is the OpenRouter provider: every model OpenRouter
// routes to, through the API that suits it, as pi does.
//
// Anthropic models (anthropic/…) use OpenRouter's Anthropic Messages
// endpoint (package anthropicmessages), which keeps Claude's thinking
// signatures and cache breakpoints exact. Every other model uses Chat
// Completions (package openaicompletions), with reasoning set through
// OpenRouter's "reasoning" field and replayed through its
// reasoning_details. Usage carries the cost OpenRouter charged.
//
// NewClassifier serves decision models (typesafe/jev-1.14…) through
// OpenRouter's System One endpoint (package systemone), as pi does.
package openrouter

import (
	"cmp"
	"context"
	"iter"
	"net/http"
	"os"
	"regexp"
	"strings"

	anthropicoption "github.com/anthropics/anthropic-sdk-go/v2/option"
	openaioption "github.com/openai/openai-go/v3/option"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/anthropicmessages"
	"github.com/xlanstar/harness/ai/api/cache"
	"github.com/xlanstar/harness/ai/api/openaicompletions"
	"github.com/xlanstar/harness/ai/api/systemone"
	"github.com/xlanstar/harness/ai/catalog"
	"github.com/xlanstar/harness/ai/internal/httpclient"
)

// Provider is the provider name reported on messages.
const Provider = "openrouter"

// BaseURL is OpenRouter's API. Its Anthropic Messages endpoint is the
// parent: https://openrouter.ai/api/v1/messages.
const BaseURL = "https://openrouter.ai/api/v1"

// Model is a model served by OpenRouter.
type Model struct {
	APIKey  string // default: OPENROUTER_API_KEY
	ID      string // OpenRouter model id, e.g. "anthropic/claude-sonnet-4.6"
	BaseURL string // default BaseURL, for a regional endpoint or a proxy
	// ContextWindow and MaxOutput default to those of the API adapter
	// (Anthropic's or Chat Completions'); New fills them, Pricing and
	// TextOnly in from the catalog for the models it knows.
	ContextWindow int
	MaxOutput     int
	// TextOnly replaces images with a note, for models without vision.
	TextOnly bool
	// Pricing estimates the cost when OpenRouter does not report it.
	Pricing ai.Pricing
	// Cache is the prompt cache retention (default cache.Short), for the
	// models that take cache breakpoints (Anthropic's).
	Cache cache.Retention
	// Routing is OpenRouter's provider routing preferences, sent as the
	// "provider" field (https://openrouter.ai/docs/guides/routing/provider-selection).
	Routing    map[string]any
	HTTPClient *http.Client
	// MaxRetries is passed to the API adapter; nil keeps the SDK's default.
	MaxRetries *int
}

// New returns model id with defaults. The context window, output limit,
// prices and image input of a model the catalog knows come from it
// (package catalog). The HTTPClient fails a response that has not started
// within two minutes.
func New(apiKey, id string) *Model {
	m := &Model{APIKey: apiKey, ID: id, HTTPClient: httpclient.New(httpclient.ResponseHeaderTimeout)}
	if info, ok := catalog.Lookup(Provider, ai.ModelTypeChat, id); ok {
		m.ContextWindow, m.MaxOutput, m.Pricing, m.TextOnly = info.ContextWindow, info.MaxOutput, info.Pricing, !info.Images
	}
	return m
}

// NewClassifier returns decision model id (e.g. "typesafe/jev-1.14")
// served by OpenRouter through the System One protocol.
//
// An empty apiKey defaults to OPENROUTER_API_KEY, read once, here. Images
// go as image_url parts in the state, the only way OpenRouter takes them;
// set the model's ImageInput to systemone.ImageInputNone for models without
// image input. Pricing is left to the caller. The HTTPClient fails a
// response that has not started within ten minutes: a result is sent only
// once it is ready.
func NewClassifier(apiKey, id string) *systemone.Model {
	return &systemone.Model{
		Provider: Provider, BaseURL: BaseURL, APIKey: cmp.Or(apiKey, os.Getenv("OPENROUTER_API_KEY")), ID: id,
		ImageInput: systemone.ImageInputStateURLs, HTTPClient: httpclient.New(httpclient.ResultTimeout),
	}
}

// UsesMessages reports whether id is served through the Anthropic Messages
// endpoint.
func UsesMessages(id string) bool {
	return anthropicModel.MatchString(id) && !strings.HasSuffix(id, ":batch")
}

var anthropicModel = regexp.MustCompile(`^~?anthropic/`)

func (m *Model) apiKey() string { return cmp.Or(m.APIKey, os.Getenv("OPENROUTER_API_KEY")) }

// baseURL returns the Chat Completions base URL, without a trailing slash.
func (m *Model) baseURL() string {
	if m.BaseURL != "" {
		return strings.TrimRight(m.BaseURL, "/")
	}
	return BaseURL
}

func (m *Model) adapter() ai.ChatModel {
	if UsesMessages(m.ID) {
		return m.MessagesModel()
	}
	return m.CompletionsModel()
}

// MessagesModel returns m as an Anthropic MessagesModel model, for settings the
// Model does not carry.
func (m *Model) MessagesModel() *anthropicmessages.Model {
	a := &anthropicmessages.Model{
		APIKey: m.apiKey(), BaseURL: strings.TrimSuffix(m.baseURL(), "/v1"), ID: m.ID, Provider: Provider,
		ContextWindow: m.ContextWindow, MaxOutput: m.MaxOutput, Pricing: m.Pricing, Cache: m.Cache,
		HTTPClient: m.HTTPClient, MaxRetries: m.MaxRetries, Compat: anthropicmessages.Compat{ReportsCost: true},
	}
	if len(m.Routing) > 0 {
		a.Options = append(a.Options, anthropicoption.WithJSONSet("provider", m.Routing))
	}
	return a
}

// CompletionsModel returns m as a Chat CompletionsModel model, for settings the
// Model does not carry.
func (m *Model) CompletionsModel() *openaicompletions.Model {
	c := &openaicompletions.Model{
		APIKey: m.apiKey(), BaseURL: m.baseURL(), ID: m.ID, Provider: Provider,
		ContextWindow: m.ContextWindow, MaxOutput: m.MaxOutput,
		// OpenRouter ignores reasoning settings for models without reasoning.
		Reasoning: true, TextOnly: m.TextOnly, Compat: CompletionsCompat(m.ID), Cache: m.Cache, Pricing: m.Pricing,
		// OpenRouter parses documents for models that cannot read them.
		Documents:  true,
		HTTPClient: m.HTTPClient, MaxRetries: m.MaxRetries,
	}
	if len(m.Routing) > 0 {
		c.Options = append(c.Options, openaioption.WithJSONSet("provider", m.Routing))
	}
	return c
}

// CompletionsCompat returns how OpenRouter's Chat Completions endpoint
// departs from the standard API for model id. Reasoning is set through
// OpenRouter's "reasoning" field, and the cost charged is reported.
// Developer messages and cache_control are passed through to the models
// that take them only: OpenAI's and Anthropic's, and Anthropic's,
// respectively.
func CompletionsCompat(id string) openaicompletions.Compat {
	return openaicompletions.Compat{
		DeveloperRole: strings.HasPrefix(id, "anthropic/") || strings.HasPrefix(id, "openai/"),
		Thinking:      openaicompletions.ThinkingFormatReasoning,
		CacheControl:  anthropicModel.MatchString(id),
		ReportsCost:   true,
	}
}

// Info implements ai.ChatModel.
func (m *Model) Info() ai.ModelInfo { return m.adapter().Info() }

// Stream implements ai.ChatModel.
func (m *Model) Stream(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	return m.adapter().Stream(ctx, req)
}
