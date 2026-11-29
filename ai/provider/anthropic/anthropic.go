// Package anthropic is the Anthropic provider: Claude models served by
// Anthropic's API through the Anthropic Messages API (package
// anthropicmessages).
package anthropic

import (
	"cmp"
	"os"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/anthropicmessages"
	"github.com/xlanstar/harness/ai/catalog"
	"github.com/xlanstar/harness/ai/internal/httpclient"
)

// Provider is the provider name reported on messages.
const Provider = "anthropic"

// BaseURL is Anthropic's API.
const BaseURL = "https://api.anthropic.com"

// maxImages is the most images Anthropic's API takes in a request.
const maxImages = 100

// New returns model id served by Anthropic.
//
// An empty apiKey defaults to ANTHROPIC_API_KEY, then to
// ANTHROPIC_AUTH_TOKEN, sent as a bearer token. The base URL is
// ANTHROPIC_BASE_URL when set, else BaseURL. The environment is read once,
// here. The context window, output limit and prices of a model the catalog
// knows come from it (package catalog). The HTTPClient fails a response
// that has not started within two minutes.
func New(apiKey, id string) *anthropicmessages.Model {
	m := &anthropicmessages.Model{
		Provider:   Provider,
		BaseURL:    cmp.Or(os.Getenv("ANTHROPIC_BASE_URL"), BaseURL),
		APIKey:     cmp.Or(apiKey, os.Getenv("ANTHROPIC_API_KEY")),
		ID:         id,
		Compat:     anthropicmessages.Compat{MaxImages: maxImages},
		HTTPClient: httpclient.New(httpclient.ResponseHeaderTimeout),
	}
	if m.APIKey == "" {
		m.AuthToken = os.Getenv("ANTHROPIC_AUTH_TOKEN")
	}
	if info, ok := catalog.Lookup(Provider, ai.ModelTypeChat, id); ok {
		m.ContextWindow, m.MaxOutput, m.Pricing = info.ContextWindow, info.MaxOutput, info.Pricing
	}
	return m
}
