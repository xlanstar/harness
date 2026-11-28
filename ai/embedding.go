package ai

import (
	"context"
	"errors"
	"fmt"
)

// EmbeddingModel turns texts into vectors, for search and clustering.
//
// Contract: the result has one vector per input, in order, and reports the
// provider and model that actually answered and the Usage. Failures are
// errors: transient ones wrap ErrTransient, refusals ErrRefused, and a
// failure the service reported is an *APIError, read with errors.As. A
// request that fails EmbeddingRequest.Validate fails without being sent.
// An EmbeddingModel must never panic.
//
// Vectors of different models are not comparable: a store of vectors keeps
// the model that made them.
type EmbeddingModel interface {
	Info() ModelInfo
	Embed(ctx context.Context, req EmbeddingRequest) (EmbeddingResult, error)
}

// EmbeddingRequest is texts to embed.
type EmbeddingRequest struct {
	// Model is the model asked for. Adapters send their own ID; it matters
	// to models that route by name, such as a proxy's.
	Model string `json:"model,omitempty"`
	// Input holds the texts, embedded each on its own.
	Input []string `json:"input"`
	// Dimensions asks for vectors of this length, from models that can
	// shorten theirs (OpenAI's text-embedding-3); 0 keeps the model's
	// length. Other models fail on it.
	Dimensions int `json:"dimensions,omitempty"`
}

// EmbeddingResult holds the vectors of an EmbeddingRequest.
type EmbeddingResult struct {
	// Vectors holds one vector per input, in the order of the inputs.
	Vectors  [][]float32 `json:"vectors"`
	Usage    Usage       `json:"usage,omitzero"`
	Provider string      `json:"provider,omitempty"`
	Model    string      `json:"model,omitempty"`
}

// Validate reports a request that no model can answer: no input, an empty
// text (which the APIs reject rather than embed), or negative dimensions.
// Models call it before sending anything.
func (r EmbeddingRequest) Validate() error {
	if len(r.Input) == 0 {
		return errors.New("ai: no text to embed")
	}
	for i, text := range r.Input {
		if text == "" {
			return fmt.Errorf("ai: embedding input %d is empty", i)
		}
	}
	if r.Dimensions < 0 {
		return errors.New("ai: negative embedding dimensions")
	}
	return nil
}
