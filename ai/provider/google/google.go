// Package google is the Google provider: Gemini models served by Google's
// Gemini API through the Google Generative AI API (package googlegenai).
// Vertex AI is not served.
package google

import (
	"cmp"
	"os"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/googlegenai"
	"github.com/xlanstar/harness/ai/catalog"
	"github.com/xlanstar/harness/ai/internal/httpclient"
)

// Provider is the provider name reported on messages.
const Provider = "google"

// BaseURL is Google's Gemini API.
const BaseURL = "https://generativelanguage.googleapis.com"

// maxImages is the most images the Gemini API takes in a request (pi's
// limit).
const maxImages = 3600

// New returns model id served by Google.
//
// An empty apiKey defaults to GEMINI_API_KEY, then to GOOGLE_API_KEY. The
// base URL is GOOGLE_GEMINI_BASE_URL when set (the SDK's variable), else
// BaseURL. The environment is read once, here. The context window, output
// limit and prices of a model the catalog knows come from it (package
// catalog). The HTTPClient fails a response that has not started within
// two minutes.
func New(apiKey, id string) *googlegenai.Model {
	m := &googlegenai.Model{
		Provider:   Provider,
		BaseURL:    cmp.Or(os.Getenv("GOOGLE_GEMINI_BASE_URL"), BaseURL),
		APIKey:     cmp.Or(apiKey, os.Getenv("GEMINI_API_KEY"), os.Getenv("GOOGLE_API_KEY")),
		ID:         id,
		Compat:     googlegenai.Compat{MaxImages: maxImages},
		HTTPClient: httpclient.New(httpclient.ResponseHeaderTimeout),
	}
	if info, ok := catalog.Lookup(Provider, ai.ModelTypeChat, id); ok {
		m.ContextWindow, m.MaxOutput, m.Pricing = info.ContextWindow, info.MaxOutput, info.Pricing
	}
	return m
}
