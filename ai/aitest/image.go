package aitest

import (
	"context"
	"fmt"
	"sync"

	"github.com/futurenestit/harness/ai"
)

// ImageResponse produces the result of an image request. With an error,
// the result is returned with it, as for a call that was billed although it
// failed.
type ImageResponse func(req ai.ImageRequest) (ai.ImageResult, error)

// ImageReply answers with output: image parts, and text parts for models
// that also return text.
func ImageReply(output ...ai.Part) ImageResponse {
	return func(ai.ImageRequest) (ai.ImageResult, error) { return ai.ImageResult{Output: output}, nil }
}

// ImageFail fails with err.
func ImageFail(err error) ImageResponse {
	return func(ai.ImageRequest) (ai.ImageResult, error) { return ai.ImageResult{}, err }
}

// ImageModel is a scripted ai.ImageModel: the nth call gets the nth
// response. Like the adapters, it fails a request that does not validate
// without answering it, and a call whose ctx is done.
type ImageModel struct {
	Responses []ImageResponse
	ModelInfo ai.ModelInfo
	Usage     ai.Usage // reported on results that carry no Usage of their own

	mu       sync.Mutex
	requests []ai.ImageRequest
}

// ScriptImage returns an image model answering with responses in order.
func ScriptImage(responses ...ImageResponse) *ImageModel {
	return &ImageModel{
		Responses: responses,
		ModelInfo: ai.ModelInfo{Provider: "fake", ID: "fake-image-1", Type: ai.ModelTypeImage},
	}
}

// Info implements ai.ImageModel.
func (m *ImageModel) Info() ai.ModelInfo { return m.ModelInfo }

// Requests returns the requests received so far, invalid ones included.
func (m *ImageModel) Requests() []ai.ImageRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]ai.ImageRequest(nil), m.requests...)
}

// Generate implements ai.ImageModel. A successful result reports the
// model's provider and ID unless the response set its own.
func (m *ImageModel) Generate(ctx context.Context, req ai.ImageRequest) (ai.ImageResult, error) {
	m.mu.Lock()
	m.requests = append(m.requests, req)
	position := len(m.requests) - 1
	m.mu.Unlock()
	if err := req.Validate(); err != nil {
		return ai.ImageResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return ai.ImageResult{}, err
	}
	if position >= len(m.Responses) {
		return ai.ImageResult{}, fmt.Errorf("aitest: no scripted image response #%d", position)
	}
	result, err := m.Responses[position](req)
	if err != nil {
		return result, err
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
