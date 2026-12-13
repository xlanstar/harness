// Package openaicodex is the OpenAI Codex provider: OpenAI's models served
// to ChatGPT subscriptions (Plus, Pro, Business…) through the ChatGPT
// backend's Responses API, as Codex CLI and pi use them. Requests count
// against the subscription's usage limits, not API billing.
//
// It signs in with the OAuth access token of a ChatGPT account, which a
// TokenSource returns before each request: StaticToken for a token the
// program holds, AuthFile for the sign-in Codex CLI keeps (`codex login`),
// refreshed as it nears expiry. Access tokens expire ten days after they
// are issued.
//
// The backend departs from OpenAI's API: it rejects sampling settings and
// prompt_cache_retention, so temperature and top_p are dropped and the
// prompt cache keeps its default retention. The prices the catalog lists
// are the API's: the cost reported is what the usage would cost there,
// not a charge.
package openaicodex

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/openai/openai-go/v3/option"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/openairesponses"
	"github.com/xlanstar/harness/ai/catalog"
	"github.com/xlanstar/harness/ai/internal/gpt"
	"github.com/xlanstar/harness/ai/internal/httpclient"
)

// Provider is the provider name reported on messages.
const Provider = "openai-codex"

// BaseURL is the ChatGPT backend's Codex endpoint, under which the
// Responses API is served.
const BaseURL = "https://chatgpt.com/backend-api/codex"

// originator names the client to the backend, which expects one on every
// request.
const originator = "harness"

// compat is how the ChatGPT backend departs from OpenAI's Responses API.
var compat = openairesponses.Compat{NoSampling: true, NoCacheRetention: true}

// TokenSource returns the OAuth access token of a ChatGPT sign-in. Model
// calls it before each request, possibly from several goroutines at once.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// StaticToken is a TokenSource of a fixed access token. It is not
// refreshed: requests fail once it expires.
type StaticToken string

// Token implements TokenSource.
func (t StaticToken) Token(context.Context) (string, error) {
	if t == "" {
		return "", errors.New("the access token is empty")
	}
	return string(t), nil
}

// Model is a model served to a ChatGPT subscription.
type Model struct {
	// Tokens signs the requests in (required).
	Tokens TokenSource
	ID     string // e.g. "gpt-6-astra"
	// BaseURL defaults to BaseURL.
	BaseURL       string
	ContextWindow int
	MaxOutput     int
	// Reasoning, Efforts, Pricing, HTTPClient, MaxRetries and Options are
	// those of openairesponses.Model.
	Reasoning  bool
	Efforts    map[ai.Thinking]string
	Pricing    ai.Pricing
	HTTPClient *http.Client
	MaxRetries *int
	Options    []option.RequestOption
}

// New returns model id served to the ChatGPT subscription tokens signs in
// to.
//
// A nil tokens defaults to OPENAI_CODEX_TOKEN, an access token, when it is
// set, else to the sign-in of Codex CLI (NewAuthFile("")). The environment
// is read once, here; the file only when a request needs a token. The
// context window, output limit, prices and reasoning of a model the catalog
// knows come from it (package catalog); other models reason when their id
// names an OpenAI reasoning model. The HTTPClient fails a response that has
// not started within two minutes.
func New(tokens TokenSource, id string) *Model {
	if tokens == nil {
		tokens = envTokens()
	}
	m := &Model{
		Tokens: tokens, ID: id, Reasoning: gpt.IsReasoning(id),
		HTTPClient: httpclient.New(httpclient.ResponseHeaderTimeout),
	}
	if info, ok := catalog.Lookup(Provider, ai.ModelTypeChat, id); ok {
		m.ContextWindow, m.MaxOutput, m.Pricing, m.Reasoning = info.ContextWindow, info.MaxOutput, info.Pricing, info.Thinking
	}
	return m
}

func envTokens() TokenSource {
	if token := os.Getenv("OPENAI_CODEX_TOKEN"); token != "" {
		return StaticToken(token)
	}
	return NewAuthFile("")
}

// Info implements ai.ChatModel.
func (m *Model) Info() ai.ModelInfo { return m.responsesModel("", "").Info() }

// Stream implements ai.ChatModel. A request that fails validation fails
// before a token is fetched.
func (m *Model) Stream(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		if err := req.Validate(); err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		signedIn, err := m.signIn(ctx)
		if err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		for c, err := range signedIn.Stream(ctx, req) {
			if !yield(c, err) {
				return
			}
		}
	}
}

// signIn returns m as a Responses API model signed in with a token from
// m.Tokens.
func (m *Model) signIn(ctx context.Context) (*openairesponses.Model, error) {
	if m.Tokens == nil {
		return nil, fmt.Errorf("%s: no token source", Provider)
	}
	token, err := m.Tokens.Token(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", Provider, err)
	}
	c, err := parseClaims(token)
	if err != nil {
		return nil, fmt.Errorf("%s: the access token: %w", Provider, err)
	}
	if c.Auth.AccountID == "" {
		return nil, fmt.Errorf("%s: the access token names no chatgpt account", Provider)
	}
	return m.responsesModel(token, c.Auth.AccountID), nil
}

func (m *Model) responsesModel(token, accountID string) *openairesponses.Model {
	opts := []option.RequestOption{
		option.WithHeader("chatgpt-account-id", accountID),
		option.WithHeader("OpenAI-Beta", "responses=experimental"),
		option.WithHeader("originator", originator),
	}
	return &openairesponses.Model{
		Provider: Provider, BaseURL: cmp.Or(m.BaseURL, BaseURL), APIKey: token, ID: m.ID,
		ContextWindow: m.ContextWindow, MaxOutput: m.MaxOutput, Reasoning: m.Reasoning, Efforts: m.Efforts,
		Pricing: m.Pricing, Compat: compat, HTTPClient: m.HTTPClient, MaxRetries: m.MaxRetries,
		Options: append(opts, m.Options...),
	}
}

// claims are what is read of an access token's payload. The signature is
// not checked: the backend checks it, and the claims only address the
// request and time the refresh.
type claims struct {
	Expiry int64 `json:"exp"`
	Auth   struct {
		AccountID string `json:"chatgpt_account_id"`
	} `json:"https://api.openai.com/auth"`
}

func parseClaims(token string) (claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return claims{}, errors.New("not a jwt")
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return claims{}, fmt.Errorf("jwt payload: %w", err)
	}
	var c claims
	if err := json.Unmarshal(payload, &c); err != nil {
		return claims{}, fmt.Errorf("jwt payload: %w", err)
	}
	return c, nil
}

// expiry returns when token expires, or the zero time when it does not
// say.
func expiry(token string) time.Time {
	c, err := parseClaims(token)
	if err != nil || c.Expiry == 0 {
		return time.Time{}
	}
	return time.Unix(c.Expiry, 0)
}
