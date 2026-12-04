package aitest

import (
	"context"
	"fmt"
	"sync"

	"github.com/xlanstar/harness/ai"
)

// EmbeddingResponse produces the result of an embedding request. With an
// error, the result is returned with it, as for a call that was billed
// although it failed.
type EmbeddingResponse func(req ai.EmbeddingRequest) (ai.EmbeddingResult, error)

// EmbeddingReply answers with vectors, one per input.
func EmbeddingReply(vectors ...[]float32) EmbeddingResponse {
	return func(ai.EmbeddingRequest) (ai.EmbeddingResult, error) {
		return ai.EmbeddingResult{Vectors: vectors}, nil
	}
}

// EmbeddingFail fails with err.
func EmbeddingFail(err error) EmbeddingResponse {
	return func(ai.EmbeddingRequest) (ai.EmbeddingResult, error) { return ai.EmbeddingResult{}, err }
}

// EmbeddingModel is a scripted ai.EmbeddingModel: the nth call gets the
// nth response. Like the adapters, it fails a request that does not
// validate without answering it, and a call whose ctx is done; and like
// the contract asks, a successful response must hold one vector per input.
type EmbeddingModel struct {
	Responses []EmbeddingResponse
	ModelInfo ai.ModelInfo
	Usage     ai.Usage // reported on results that carry no Usage of their own

	mu       sync.Mutex
	requests []ai.EmbeddingRequest
}

// ScriptEmbedding returns an embedding model answering with responses in
// order.
func ScriptEmbedding(responses ...EmbeddingResponse) *EmbeddingModel {
	return &EmbeddingModel{
		Responses: responses,
		ModelInfo: ai.ModelInfo{Provider: "fake", ID: "fake-embedding-1", Type: ai.ModelTypeEmbedding},
	}
}

// Info implements ai.EmbeddingModel.
func (m *EmbeddingModel) Info() ai.ModelInfo { return m.ModelInfo }

// Requests returns the requests received so far, invalid ones included.
func (m *EmbeddingModel) Requests() []ai.EmbeddingRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]ai.EmbeddingRequest(nil), m.requests...)
}

// Embed implements ai.EmbeddingModel. A successful result reports the
// model's provider and ID unless the response set its own.
func (m *EmbeddingModel) Embed(ctx context.Context, req ai.EmbeddingRequest) (ai.EmbeddingResult, error) {
	m.mu.Lock()
	m.requests = append(m.requests, req)
	position := len(m.requests) - 1
	m.mu.Unlock()
	if err := req.Validate(); err != nil {
		return ai.EmbeddingResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return ai.EmbeddingResult{}, err
	}
	if position >= len(m.Responses) {
		return ai.EmbeddingResult{}, fmt.Errorf("aitest: no scripted embedding response #%d", position)
	}
	result, err := m.Responses[position](req)
	if err != nil {
		return result, err
	}
	if len(result.Vectors) != len(req.Input) {
		return ai.EmbeddingResult{}, fmt.Errorf(
			"aitest: embedding response #%d has %d vectors for %d inputs",
			position,
			len(result.Vectors),
			len(req.Input),
		)
	}
	if result.Usage.IsZero() {
		result.Usage = m.Usage
	}
	if result.Provider == "" {
		result.Provider = m.ModelInfo.Provider
	}
	if result.Model == "" {
		result.Model = m.ModelInfo.ID
	}
	return result, nil
}
