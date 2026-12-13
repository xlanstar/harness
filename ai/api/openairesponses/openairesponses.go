// Package openairesponses implements the OpenAI Responses API (pi's
// "openai-responses") as an ai.ChatModel on the official SDK.
//
// It is the wire format only: the provider, endpoint and key are inputs,
// filled in by the provider packages (openai, azure). Nothing is read from
// the environment.
package openairesponses

import (
	"cmp"
	"context"
	"errors"
	"iter"
	"net/http"

	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/cache"
	"github.com/xlanstar/harness/ai/internal/openaiwire"
)

// Model is a model served by the Responses API.
//
// Nothing is stored on the server (store: false). Reasoning models return
// their reasoning encrypted, kept as the signature of thinking parts and
// replayed on the next request, as the API requires for reasoning to carry
// over between tool calls. Tool call IDs are "call_id|item_id"; text parts
// keep their message ID and phase in their signature.
type Model struct {
	// Provider is the reported provider name (required). Item IDs and
	// reasoning are only replayed to the same provider name.
	Provider string
	// BaseURL is the API's base URL (required), e.g.
	// "https://api.openai.com/v1".
	BaseURL string
	// APIKey is sent as a bearer token; empty sends none (a provider may
	// authenticate through Options instead).
	APIKey        string
	ID            string // e.g. "gpt-6-astra"; for Azure, the deployment name
	ContextWindow int    // default 128k; when set, the output limit is kept within it
	MaxOutput     int
	// Reasoning reports a reasoning model, which takes a reasoning effort
	// and instructions with the developer role.
	Reasoning bool
	// Efforts maps thinking levels to the reasoning effort sent, overriding
	// the defaults: ai.ThinkingOff sends the model's lowest effort, and an
	// OpenAI model gets the nearest effort it takes; other models get the
	// level's name. An empty value sends no effort for that level.
	Efforts map[ai.Thinking]string
	// Cache.Long keeps the cache for 24 hours. The API caches by itself:
	// there are no breakpoints for cache.None to turn off.
	Cache      cache.Retention
	Pricing    ai.Pricing
	Compat     Compat
	HTTPClient *http.Client
	// MaxRetries is how many times the SDK retries a request that fails
	// before the reply starts (connection errors, 408, 409, 429, 5xx); nil
	// keeps the SDK's default of 2. A retrying wrapper multiplies it: each
	// of its attempts makes up to MaxRetries+1 requests.
	MaxRetries *int
	// Options are extra SDK request options (headers, retries, middleware),
	// applied after the fields above.
	Options []option.RequestOption
}

// Compat describes how a server departs from OpenAI's Responses API. The
// zero value is OpenAI's API.
type Compat struct {
	// MaxImages is the most images a request may carry; older ones are
	// replaced with a note. 0 is no limit.
	MaxImages int
	// NoSampling drops temperature and top_p, for servers that reject them
	// (the ChatGPT backend), as for reasoning models.
	NoSampling bool
	// NoCacheRetention ignores Cache.Long, for servers that reject
	// prompt_cache_retention (the ChatGPT backend).
	NoCacheRetention bool
}

const defaultContextWindow = 128_000

// errStopSequences fails a request with stop sequences, which the API does
// not take: dropping them would return text the caller asked to cut.
var errStopSequences = errors.New("openairesponses: the responses api has no stop sequences")

// Info implements ai.ChatModel.
func (m *Model) Info() ai.ModelInfo {
	return ai.ModelInfo{
		Provider: m.Provider, ID: m.ID,
		ContextWindow: cmp.Or(m.ContextWindow, defaultContextWindow), MaxOutput: m.MaxOutput,
		Thinking: m.Reasoning, Images: true, Documents: true, Tools: true, Pricing: m.Pricing,
	}
}

// service returns the SDK's Responses service, built without the SDK's
// environment defaults: a provider never receives another's key.
func (m *Model) service() (responses.ResponseService, error) {
	opts, err := openaiwire.Conn{
		API: "openai-responses", Provider: m.Provider, APIKey: m.APIKey, BaseURL: m.BaseURL, HTTPClient: m.HTTPClient,
		MaxRetries: m.MaxRetries, Options: m.Options,
	}.RequestOptions()
	if err != nil {
		return responses.ResponseService{}, err
	}
	return responses.NewResponseService(opts...), nil
}

// Stream implements ai.ChatModel.
func (m *Model) Stream(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		if err := req.Validate(); err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		if len(req.Stop) > 0 {
			yield(ai.Chunk{}, errStopSequences)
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
