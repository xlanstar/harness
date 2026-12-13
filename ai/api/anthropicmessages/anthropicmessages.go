// Package anthropicmessages implements the Anthropic Messages API (pi's
// "anthropic-messages") as an ai.ChatModel on the official SDK.
//
// It is the wire format only: the provider, endpoint and key are inputs
// (filled in by packages anthropic and openrouter), and nothing is read
// from the environment.
package anthropicmessages

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/cache"
	"github.com/xlanstar/harness/ai/internal/claude"
	"github.com/xlanstar/harness/ai/oauth"
)

// Model is a model served by the Anthropic Messages API.
type Model struct {
	// Provider is the reported provider name (required), for example
	// "anthropic" or "openrouter". Thinking signatures are only replayed to
	// the same provider name.
	Provider string
	// BaseURL is the API's base URL (required), without "/v1", e.g.
	// "https://api.anthropic.com".
	BaseURL string
	// APIKey is sent as x-api-key; empty sends none.
	APIKey string
	// Tokens returns the bearer token (Authorization) before each request,
	// for gateways and tokens that take it instead of an API key:
	// oauth.StaticToken for a fixed one, an oauth.Source for OAuth tokens
	// that expire and are refreshed. A token it fails to return fails the
	// request before it is sent; nil sends none. With APIKey both are sent,
	// e.g. a gateway's token and the API's key.
	Tokens        oauth.TokenSource
	ID            string // e.g. "claude-sonnet-5-5"
	ContextWindow int    // default 200k; when set, max_tokens is kept within it
	MaxOutput     int    // default max_tokens (default 32000; set it for older models with a lower limit)
	Pricing       ai.Pricing
	Cache         cache.Retention
	Compat        Compat
	HTTPClient    *http.Client
	// MaxRetries is how many times the SDK retries a request that fails
	// before the reply starts (connection errors, 408, 409, 429, 5xx); nil
	// keeps the SDK's default of 2. A retrying wrapper multiplies it: each
	// of its attempts makes up to MaxRetries+1 requests.
	MaxRetries *int
	// Options are extra SDK request options (headers, retries, middleware,
	// extra body fields), applied after the fields above.
	Options []option.RequestOption
}

// Compat describes how a server departs from Anthropic's Messages API. The
// zero value is Anthropic's API.
type Compat struct {
	// ReportsCost reads the cost charged from the usage (usage.cost, as
	// OpenRouter reports it), which overrides the cost from Pricing.
	ReportsCost bool
	// MaxImages is the most images a request may carry; older ones are
	// replaced with a note. 0 is no limit.
	MaxImages int
	// SystemPreamble is sent as the first block of the system prompt, on
	// its own, before the request's: Anthropic serves the OAuth tokens of
	// Claude subscriptions only to requests that open with Claude Code's
	// identity.
	SystemPreamble string
	// ToolNames are spellings to send tool names in: a tool whose name
	// matches one but for case is sent under it, and its calls are
	// reported under the tool's own name. Anthropic checks that requests
	// signed in with a Claude subscription look like Claude Code's, tool
	// names included. A spelling that two tools match is not used.
	ToolNames []string
}

const (
	defaultContextWindow = 200_000
	// defaultMaxOutput is high because max_tokens is a ceiling, not a
	// reservation: only generated tokens are billed. A low default cuts off
	// tool calls whose arguments carry whole documents, and the retry is
	// cut off at the same place.
	defaultMaxOutput = 32000
)

// Info implements ai.ChatModel.
func (m *Model) Info() ai.ModelInfo {
	return ai.ModelInfo{
		Provider: m.Provider, ID: m.ID, ContextWindow: m.contextWindow(), MaxOutput: m.maxOutput(),
		Thinking: claude.HasThinking(m.ID), Images: claude.HasImages(m.ID), Documents: claude.HasDocuments(m.ID),
		Tools: true, Pricing: m.Pricing,
	}
}

func (m *Model) contextWindow() int {
	if m.ContextWindow > 0 {
		return m.ContextWindow
	}
	return defaultContextWindow
}

func (m *Model) maxOutput() int {
	if m.MaxOutput > 0 {
		return m.MaxOutput
	}
	return defaultMaxOutput
}

// service returns the SDK's Messages service, built without the SDK's
// environment defaults: a provider never receives another's key.
func (m *Model) service(authToken string) (sdk.MessageService, error) {
	switch {
	case m.Provider == "":
		return sdk.MessageService{}, errors.New("anthropic-messages: the provider name is not set")
	case m.BaseURL == "":
		return sdk.MessageService{}, fmt.Errorf("%s: BaseURL is not set", m.Provider)
	}
	opts := []option.RequestOption{option.WithBaseURL(m.BaseURL)}
	if m.APIKey != "" {
		// Not option.WithAPIKey: it sends the key as a bearer token, which
		// would collide with Tokens' and which servers and gateways that
		// read only x-api-key reject. Anthropic takes either header.
		opts = append(opts, option.WithHeader("X-Api-Key", m.APIKey))
	}
	if authToken != "" {
		opts = append(opts, option.WithAuthToken(authToken))
	}
	if m.HTTPClient != nil {
		opts = append(opts, option.WithHTTPClient(m.HTTPClient))
	}
	if m.MaxRetries != nil {
		opts = append(opts, option.WithMaxRetries(max(*m.MaxRetries, 0)))
	}
	return sdk.NewMessageService(append(opts, m.Options...)...), nil
}

// Stream implements ai.ChatModel.
func (m *Model) Stream(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		if err := req.Validate(); err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		authToken, err := m.authToken(ctx)
		if err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		svc, err := m.service(authToken)
		if err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		names := newToolNames(m.Compat.ToolNames, req.Tools)
		params, betas := m.convert(req, names)
		var opts []option.RequestOption
		for _, beta := range betas {
			opts = append(opts, option.WithHeaderAdd("anthropic-beta", beta))
		}
		stream := svc.NewStreaming(ctx, params, opts...)
		defer func() { _ = stream.Close() }()
		m.readStream(stream, names, yield)
	}
}

// authToken returns the bearer token of a request, or "" for none. It is
// not fetched in an SDK middleware, whose errors the SDK retries as
// connection errors.
func (m *Model) authToken(ctx context.Context) (string, error) {
	if m.Tokens == nil {
		return "", nil
	}
	token, err := m.Tokens.Token(ctx)
	if err != nil {
		return "", fmt.Errorf("%s: %w", m.Provider, err)
	}
	return token, nil
}
