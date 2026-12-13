// Package openaicompletions implements the OpenAI Chat Completions API
// (pi's "openai-completions") as an ai.ChatModel on the official SDK. It is
// what OpenAI-compatible servers implement (vLLM, llama.cpp, Ollama…), and
// how OpenRouter and Azure serve models other than OpenAI's, and DeepSeek
// its own.
//
// It is the wire format only: the provider, endpoint, key and Compat are
// inputs (filled in by packages openai, azure, openrouter and deepseek),
// and nothing is read from the environment.
package openaicompletions

import (
	"cmp"
	"context"
	"fmt"
	"iter"
	"net/http"

	sdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/cache"
	"github.com/xlanstar/harness/ai/internal/openaiwire"
)

// Model is a model served by the Chat Completions API.
type Model struct {
	// Provider is the reported provider name (required). Reasoning is only
	// replayed to the same provider name.
	Provider string
	// BaseURL is the API's base URL (required), e.g.
	// "https://api.openai.com/v1".
	BaseURL string
	// APIKey is sent as a bearer token; empty sends none (local servers, or
	// a provider authenticating through Options).
	APIKey        string
	ID            string // e.g. "gpt-5.5"
	ContextWindow int    // default 128k; when set, the output limit is kept within it
	MaxOutput     int
	// Reasoning reports that the model takes a reasoning effort.
	Reasoning bool
	// Efforts maps thinking levels to the reasoning effort sent, overriding
	// the defaults: ai.ThinkingOff sends the model's lowest effort, and an
	// OpenAI model gets the nearest effort it takes; other models get the
	// level's name. An empty value sends no effort for that level.
	Efforts map[ai.Thinking]string
	// TextOnly replaces images with a note, for models without vision.
	TextOnly bool
	// Documents sends documents as file content parts, which OpenAI's
	// vision models and OpenRouter take; without it they are replaced with
	// a note, as most compatible servers take no files.
	Documents bool
	Compat    Compat
	// Cache applies only to servers with Compat.CacheControl; others cache
	// by themselves.
	Cache      cache.Retention
	Pricing    ai.Pricing
	HTTPClient *http.Client
	// MaxRetries is how many times the SDK retries a request that fails
	// before the reply starts (connection errors, 408, 409, 429, 5xx); nil
	// keeps the SDK's default of 2. A retrying wrapper multiplies it: each
	// of its attempts makes up to MaxRetries+1 requests.
	MaxRetries *int
	// Options are extra SDK request options (headers, retries, middleware,
	// extra body fields), applied after the fields above.
	Options []option.RequestOption
}

// ThinkingFormat is how a server takes the reasoning effort.
type ThinkingFormat string

// Thinking formats.
const (
	// ThinkingFormatEffort sends reasoning_effort, as OpenAI does. Off sends the
	// model's lowest effort.
	ThinkingFormatEffort ThinkingFormat = ""
	// ThinkingFormatReasoning sends a "reasoning": {"effort"} object, OpenRouter's
	// unified field, which it maps for every model. Off sends "none", and
	// max sends xhigh, its highest effort.
	ThinkingFormatReasoning ThinkingFormat = "reasoning"
)

// Compat describes how a Chat Completions server departs from the standard
// API (pi's OpenAICompletionsCompat). The zero value suits most compatible
// servers; the provider packages set what their servers need.
type Compat struct {
	// DeveloperRole sends system messages to reasoning models with the
	// developer role, which OpenAI's reasoning models expect.
	DeveloperRole bool
	// LegacyMaxTokens sends the output limit as the deprecated max_tokens,
	// which some servers require, instead of max_completion_tokens.
	LegacyMaxTokens bool
	Thinking        ThinkingFormat
	// CacheControl marks prompt cache breakpoints with Anthropic's
	// cache_control (the system prompt, the last tool and the last message),
	// which OpenRouter passes to Anthropic models.
	CacheControl bool
	// NoStreamUsage omits stream_options, for servers that reject it.
	NoStreamUsage bool
	// ToolResultName adds the tool name to tool messages.
	ToolResultName bool
	// AssistantAfterToolResult inserts an assistant message between tool
	// results and a following user message, which some servers require.
	AssistantAfterToolResult bool
	// ThinkingAsText replays reasoning as text content.
	ThinkingAsText bool
	// EmptyReasoningContent adds an empty reasoning_content to replayed
	// assistant messages of reasoning models that have none (DeepSeek).
	EmptyReasoningContent bool
	// ReportsCost reads the cost charged from the usage (usage.cost, as
	// OpenRouter reports it), which overrides the cost from Pricing.
	ReportsCost bool
	// MaxToolIDLength truncates tool call IDs longer than this (OpenAI
	// takes 40 characters); 0 keeps them. Responses API IDs
	// ("call_…|fc_…") are always shortened to 40.
	MaxToolIDLength int
	// MaxImages is the most images a request may carry; older ones are
	// replaced with a note. 0 is no limit.
	MaxImages int
	// PromptCacheKey sends ChatRequest.CacheKey as prompt_cache_key, which
	// OpenAI takes and other servers may reject.
	PromptCacheKey bool
	// NoThinkingWhenToolForced turns thinking off (ai.ThinkingOff) for
	// requests that force a tool call, which DeepSeek rejects in thinking
	// mode: the forced call is the request's contract, thinking is not.
	NoThinkingWhenToolForced bool
	// NoJSONSchema reports that the server takes no json_schema response
	// format (DeepSeek takes json_object only). A request with an
	// OutputSchema then fails before it is sent: unconstrained text would
	// break its contract.
	NoJSONSchema bool
}

const defaultContextWindow = 128_000

// Info implements ai.ChatModel.
func (m *Model) Info() ai.ModelInfo {
	return ai.ModelInfo{
		Provider: m.Provider, ID: m.ID,
		ContextWindow: cmp.Or(m.ContextWindow, defaultContextWindow), MaxOutput: m.MaxOutput,
		Thinking: m.Reasoning, Images: !m.TextOnly, Documents: m.Documents, Tools: true, Pricing: m.Pricing,
	}
}

// service returns the SDK's Chat Completions service, built without the
// SDK's environment defaults: a provider never receives another's key.
func (m *Model) service() (sdk.ChatCompletionService, error) {
	opts, err := openaiwire.Conn{
		API: "openai-completions", Provider: m.Provider, APIKey: m.APIKey, BaseURL: m.BaseURL, HTTPClient: m.HTTPClient,
		MaxRetries: m.MaxRetries, Options: m.Options,
	}.RequestOptions()
	if err != nil {
		return sdk.ChatCompletionService{}, err
	}
	return sdk.NewChatCompletionService(opts...), nil
}

// Stream implements ai.ChatModel.
func (m *Model) Stream(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		if err := req.Validate(); err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		if req.OutputSchema != nil && m.Compat.NoJSONSchema {
			yield(ai.Chunk{}, fmt.Errorf("%s: model %s takes no output schema", m.Provider, m.ID))
			return
		}
		svc, err := m.service()
		if err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		stream := svc.NewStreaming(ctx, m.convert(req))
		defer func() { _ = stream.Close() }()
		m.readStream(stream, yield)
	}
}
