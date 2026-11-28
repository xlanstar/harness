package aitest

import (
	"context"
	"fmt"
	"sync"

	"github.com/futurenestit/harness/ai"
)

// ClassifierResponse produces the result of a classifier request. With an
// error, the result is returned with it, as for a call that was billed
// although its answers failed.
type ClassifierResponse func(req ai.ClassifierRequest) (ai.ClassifierResult, error)

// ClassifierReply answers with answers.
func ClassifierReply(answers map[string]ai.ClassifierAnswer) ClassifierResponse {
	return func(ai.ClassifierRequest) (ai.ClassifierResult, error) {
		return ai.ClassifierResult{Answers: answers}, nil
	}
}

// ClassifierFail fails with err.
func ClassifierFail(err error) ClassifierResponse {
	return func(ai.ClassifierRequest) (ai.ClassifierResult, error) { return ai.ClassifierResult{}, err }
}

// ClassifierModel is a scripted ai.ClassifierModel: the nth call gets the
// nth response. Like the adapters, it fails a request that does not
// validate without answering it, and a call whose ctx is done.
type ClassifierModel struct {
	Responses []ClassifierResponse
	ModelInfo ai.ModelInfo
	Usage     ai.Usage // reported on results that carry no Usage of their own

	mu       sync.Mutex
	requests []ai.ClassifierRequest
}

// ScriptClassifier returns a classifier answering with responses in order.
func ScriptClassifier(responses ...ClassifierResponse) *ClassifierModel {
	return &ClassifierModel{
		Responses: responses,
		ModelInfo: ai.ModelInfo{Provider: "fake", ID: "fake-classifier-1", Type: ai.ModelTypeClassifier},
	}
}

// Info implements ai.ClassifierModel.
func (m *ClassifierModel) Info() ai.ModelInfo { return m.ModelInfo }

// Requests returns the requests received so far, invalid ones included.
func (m *ClassifierModel) Requests() []ai.ClassifierRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]ai.ClassifierRequest(nil), m.requests...)
}

// Classify implements ai.ClassifierModel. A successful result reports the
// model's provider and ID unless the response set its own.
func (m *ClassifierModel) Classify(ctx context.Context, req ai.ClassifierRequest) (ai.ClassifierResult, error) {
	m.mu.Lock()
	m.requests = append(m.requests, req)
	position := len(m.requests) - 1
	m.mu.Unlock()
	if err := req.Validate(); err != nil {
		return ai.ClassifierResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return ai.ClassifierResult{}, err
	}
	if position >= len(m.Responses) {
		return ai.ClassifierResult{}, fmt.Errorf("aitest: no scripted classifier response #%d", position)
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
