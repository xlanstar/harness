// Package googlegenai implements Google's Generative AI API, the Gemini
// API (pi's "google-generative-ai"), as an ai.ChatModel on the official
// SDK.
//
// It is the wire format only: the provider, endpoint and key are inputs
// (filled in by package google), and nothing is read from the environment.
package googlegenai

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"net/http"

	"google.golang.org/genai"

	"github.com/futurenestit/harness/ai"
)

// Model is a model served by the Gemini API.
//
// Gemini returns thought signatures on thoughts, text and function calls;
// they are kept as the parts' signatures and replayed to the same provider
// name, as Gemini 3 requires for function calls. The API caches prompts by
// itself (implicit caching), with nothing to set per request.
type Model struct {
	// Provider is the reported provider name (required), e.g. "google".
	// Thought signatures are only replayed to the same provider name.
	Provider string
	// BaseURL is the API's base URL (required), without the API version,
	// e.g. "https://generativelanguage.googleapis.com".
	BaseURL string
	// APIKey is sent as x-goog-api-key (required): the SDK reads
	// GOOGLE_API_KEY or GEMINI_API_KEY in its place when it is empty.
	APIKey        string
	ID            string // e.g. "gemini-3.1-pro-preview"
	ContextWindow int    // default 1M
	// MaxOutput is the default maxOutputTokens; 0 leaves it to the model
	// (Info reports 64k).
	MaxOutput  int
	Pricing    ai.Pricing
	Compat     Compat
	HTTPClient *http.Client
	// MaxRetries is how many times the SDK retries a request that fails
	// before the reply starts (connection errors, 408, 429, 5xx); nil keeps
	// the SDK's default, which is not to retry. The SDK backs off on its
	// own schedule and does not read Retry-After. A retrying wrapper
	// multiplies it: each of its attempts makes up to MaxRetries+1
	// requests.
	MaxRetries *int
}

// Compat describes how a server departs from Google's Gemini API. The zero
// value is Google's API.
type Compat struct {
	// MaxImages is the most images a request may carry; older ones are
	// replaced with a note. 0 is no limit.
	MaxImages int
}

// apiVersion is the API version the requests use. The SDK defaults to v1,
// which lags behind v1beta in features such as thinking levels (as in pi).
const apiVersion = "v1beta"

const (
	defaultContextWindow = 1_048_576
	defaultMaxOutput     = 65_536
)

// Info implements ai.ChatModel.
func (m *Model) Info() ai.ModelInfo {
	_, hasThinking := thinkingRuleFor(m.ID)
	return ai.ModelInfo{
		Provider: m.Provider, ID: m.ID, ContextWindow: m.contextWindow(), MaxOutput: m.maxOutput(),
		Thinking: hasThinking, Images: true, Documents: true, Tools: true, Pricing: m.Pricing,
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

// client returns the SDK's client, built with every setting explicit: the
// SDK fills the ones left empty from the environment, and a provider never
// receives another's key. Its HTTP client records the replies (see
// replyRecorder).
func (m *Model) client(ctx context.Context) (*genai.Client, *replyRecorder, error) {
	switch {
	case m.Provider == "":
		return nil, nil, errors.New("google-generative-ai: the provider name is not set")
	case m.BaseURL == "":
		return nil, nil, fmt.Errorf("%s: BaseURL is not set", m.Provider)
	case m.APIKey == "":
		return nil, nil, fmt.Errorf("%s: APIKey is not set", m.Provider)
	}
	httpClient := &http.Client{}
	if m.HTTPClient != nil {
		c := *m.HTTPClient
		httpClient = &c
	}
	rec := &replyRecorder{base: httpClient.Transport}
	if rec.base == nil {
		rec.base = http.DefaultTransport
	}
	httpClient.Transport = rec
	opts := genai.HTTPOptions{BaseURL: m.BaseURL, APIVersion: apiVersion}
	if m.MaxRetries != nil && *m.MaxRetries > 0 {
		attempts := int32(min(*m.MaxRetries, math.MaxInt32-1) + 1)
		opts.RetryOptions = &genai.HTTPRetryOptions{Attempts: &attempts}
	}
	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey: m.APIKey, Backend: genai.BackendGeminiAPI, HTTPClient: httpClient, HTTPOptions: opts,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", m.Provider, err)
	}
	return client, rec, nil
}

// replyRecorder records the status and header of the last reply, which the
// SDK's APIError leaves out: they tell an error reply from an error event
// in a stream, and carry Retry-After. The SDK sends a stream's requests one
// after another, on the goroutine that reads the stream.
type replyRecorder struct {
	base   http.RoundTripper
	status int
	header http.Header
}

func (r *replyRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.base.RoundTrip(req)
	if resp != nil {
		r.status, r.header = resp.StatusCode, resp.Header
	}
	return resp, err
}

// Stream implements ai.ChatModel.
func (m *Model) Stream(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		if err := req.Validate(); err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		client, rec, err := m.client(ctx)
		if err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		contents, config := m.convert(req)
		r := streamReader{m: m, rec: rec, yield: yield, model: m.ID}
		r.read(client.Models.GenerateContentStream(ctx, m.ID, contents, config))
	}
}
