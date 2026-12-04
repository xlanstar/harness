// Package openaiembeddings implements the OpenAI Embeddings API as an
// ai.EmbeddingModel on the official SDK.
//
// It is the wire format only: the provider, endpoint and key are inputs
// (filled in by package openai), and nothing is read from the environment.
package openaiembeddings

import (
	"context"
	"fmt"
	"net/http"

	sdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/param"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/internal/openaiwire"
)

var _ ai.EmbeddingModel = (*Model)(nil)

// Model is a model served by the Embeddings API.
type Model struct {
	// Provider is the reported provider name (required).
	Provider string
	// BaseURL is the API's base URL (required), e.g.
	// "https://api.openai.com/v1".
	BaseURL string
	// APIKey is sent as a bearer token; empty sends none.
	APIKey string
	ID     string // e.g. "text-embedding-3-small"
	// ContextWindow is the most tokens a single input may have; 0 is
	// unknown. The service rejects longer inputs.
	ContextWindow int
	// Pricing prices input tokens with Input; embeddings have no output
	// tokens.
	Pricing    ai.Pricing
	HTTPClient *http.Client
	// MaxRetries is how many times the SDK retries a failed request
	// (connection errors, 408, 409, 429, 5xx); nil keeps the SDK's default
	// of 2.
	MaxRetries *int
	// Options are extra SDK request options, applied after the fields
	// above.
	Options []option.RequestOption
}

// Info implements ai.EmbeddingModel.
func (m *Model) Info() ai.ModelInfo {
	return ai.ModelInfo{
		Provider: m.Provider, ID: m.ID, Type: ai.ModelTypeEmbedding, ContextWindow: m.ContextWindow, Pricing: m.Pricing,
	}
}

// Embed implements ai.EmbeddingModel.
func (m *Model) Embed(ctx context.Context, req ai.EmbeddingRequest) (ai.EmbeddingResult, error) {
	if err := req.Validate(); err != nil {
		return ai.EmbeddingResult{}, err
	}
	svc, err := m.service()
	if err != nil {
		return ai.EmbeddingResult{}, err
	}
	params := sdk.EmbeddingNewParams{
		Model:          m.ID,
		Input:          sdk.EmbeddingNewParamsInputUnion{OfArrayOfStrings: req.Input},
		EncodingFormat: sdk.EmbeddingNewParamsEncodingFormatFloat,
	}
	if req.Dimensions > 0 {
		params.Dimensions = param.NewOpt(int64(req.Dimensions))
	}
	res, err := svc.New(ctx, params)
	if err != nil {
		return ai.EmbeddingResult{}, openaiwire.WrapError(m.Provider, err)
	}
	return m.result(res, len(req.Input))
}

func (m *Model) service() (sdk.EmbeddingService, error) {
	opts, err := openaiwire.Conn{
		API: "openai-embeddings", Provider: m.Provider, APIKey: m.APIKey, BaseURL: m.BaseURL, HTTPClient: m.HTTPClient,
		MaxRetries: m.MaxRetries, Options: m.Options,
	}.RequestOptions()
	if err != nil {
		return sdk.EmbeddingService{}, err
	}
	return sdk.NewEmbeddingService(opts...), nil
}

// result converts a reply, placing each vector by its index: the API does
// not promise the order of the inputs. A reply that misses an input fails,
// with the Usage it was billed.
func (m *Model) result(res *sdk.CreateEmbeddingResponse, inputs int) (ai.EmbeddingResult, error) {
	usage := ai.Usage{Input: int(res.Usage.PromptTokens)}
	usage.CostUSD = m.Pricing.Cost(usage)
	out := ai.EmbeddingResult{Vectors: make([][]float32, inputs), Usage: usage, Provider: m.Provider, Model: res.Model}
	if out.Model == "" {
		out.Model = m.ID
	}
	for _, e := range res.Data {
		isInput := e.Index >= 0 && e.Index < int64(inputs)
		if !isInput || out.Vectors[e.Index] != nil {
			return ai.EmbeddingResult{Usage: usage, Provider: out.Provider, Model: out.Model},
				fmt.Errorf("%s: the reply has an embedding for input %d of %d", m.Provider, e.Index, inputs)
		}
		vector := make([]float32, len(e.Embedding))
		for i, v := range e.Embedding {
			vector[i] = float32(v)
		}
		out.Vectors[e.Index] = vector
	}
	for i, v := range out.Vectors {
		if v == nil {
			return ai.EmbeddingResult{Usage: usage, Provider: out.Provider, Model: out.Model},
				fmt.Errorf("%s: the reply has no embedding for input %d", m.Provider, i)
		}
	}
	return out, nil
}
