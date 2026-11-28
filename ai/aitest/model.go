// Package aitest provides scripted models for tests: an ai.ChatModel whose
// same conversation position always gets the same reply, so runs are
// reproducible across crash and recovery, and an ai.ClassifierModel, an
// ai.ImageModel and an ai.EmbeddingModel that answer calls in order. Like
// the adapters, they fail requests that do not validate without answering
// them.
package aitest

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"sync"

	"github.com/futurenestit/harness/ai"
)

// Response produces the assistant message for a request. With an error,
// the content of the message (if any) is streamed before the stream fails,
// as when a provider fails mid-reply.
type Response func(req ai.ChatRequest) (ai.Message, error)

// Reply answers with text.
func Reply(text string) Response {
	return func(ai.ChatRequest) (ai.Message, error) { return ai.AssistantText(text), nil }
}

// Calls answers with tool calls (and optional leading text).
func Calls(text string, calls ...ai.ToolCall) Response {
	return func(ai.ChatRequest) (ai.Message, error) {
		m := ai.Message{Role: ai.RoleAssistant, StopReason: ai.StopToolUse}
		if text != "" {
			m.Content = append(m.Content, ai.TextPart(text))
		}
		for _, c := range calls {
			m.Content = append(m.Content, ai.Part{Type: ai.PartToolCall, ToolCall: &c})
		}
		return m, nil
	}
}

// Call builds a tool call. args is raw JSON when it is a json.RawMessage or
// a string, and any other value is encoded as JSON.
func Call(id, name string, args any) ai.ToolCall {
	var raw json.RawMessage
	switch a := args.(type) {
	case json.RawMessage:
		raw = a
	case string:
		raw = json.RawMessage(a)
	default:
		raw, _ = json.Marshal(args)
	}
	return ai.ToolCall{ID: id, Name: name, Args: raw}
}

// Fail answers with an error.
func Fail(err error) Response {
	return func(ai.ChatRequest) (ai.Message, error) { return ai.Message{}, err }
}

// FailAfter streams the content of msg, then fails with err instead of
// finishing the reply.
func FailAfter(msg ai.Message, err error) Response {
	return func(ai.ChatRequest) (ai.Message, error) { return msg, err }
}

// Model is a scripted model. By default the response is chosen by the
// number of assistant messages already in the request, so the same
// conversation position always gets the same answer (which makes runs
// reproducible across crash and recovery). Set ByCall to pick by call count
// instead. A request that does not validate is recorded and fails.
type Model struct {
	Responses []Response
	ModelInfo ai.ModelInfo
	Usage     ai.Usage // reported on responses that carry no Usage of their own
	ByCall    bool

	mu       sync.Mutex
	requests []ai.ChatRequest
}

// Script returns a model answering with responses in order.
func Script(responses ...Response) *Model {
	return &Model{
		Responses: responses,
		ModelInfo: ai.ModelInfo{Provider: "fake", ID: "fake-1", ContextWindow: 100_000},
	}
}

// Info implements ai.ChatModel.
func (m *Model) Info() ai.ModelInfo { return m.ModelInfo }

// Requests returns the requests received so far.
func (m *Model) Requests() []ai.ChatRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]ai.ChatRequest(nil), m.requests...)
}

// Stream implements ai.ChatModel.
func (m *Model) Stream(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	m.mu.Lock()
	m.requests = append(m.requests, req.Clone())
	position := len(m.requests) - 1
	m.mu.Unlock()
	// As the adapters do, so that tests catch requests no model would send.
	if err := req.Validate(); err != nil {
		return ai.ErrorStream(err)
	}
	if !m.ByCall {
		position = 0
		for _, msg := range req.Messages {
			if msg.Role == ai.RoleAssistant {
				position++
			}
		}
	}
	if position >= len(m.Responses) {
		return ai.ErrorStream(fmt.Errorf("aitest: no scripted response #%d", position))
	}
	msg, err := m.Responses[position](req)
	if err != nil {
		return failStream(ctx, msg, err)
	}
	if msg.Usage == nil && !m.Usage.IsZero() {
		msg.Usage = new(m.Usage)
	}
	if msg.Provider == "" {
		msg.Provider = m.ModelInfo.Provider
	}
	if msg.Model == "" {
		msg.Model = m.ModelInfo.ID
	}
	return StreamMessage(ctx, msg)
}

// StreamMessage streams a complete message as chunks: text in two deltas,
// tool arguments in two deltas, then the final chunk. It stops with
// ctx.Err() if ctx is cancelled.
func StreamMessage(ctx context.Context, msg ai.Message) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		if !streamContent(ctx, msg, yield) {
			return
		}
		stop := msg.StopReason
		if stop == "" {
			stop = ai.StopEnd
		}
		yield(ai.Chunk{StopReason: stop, Usage: msg.Usage, Provider: msg.Provider, Model: msg.Model}, nil)
	}
}

// failStream streams the content of msg, then fails with err.
func failStream(ctx context.Context, msg ai.Message, err error) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		if streamContent(ctx, msg, yield) {
			yield(ai.Chunk{}, err)
		}
	}
}

// streamContent streams the parts of msg, splitting text and tool arguments
// in two deltas to exercise accumulation. It reports whether the stream may
// go on.
func streamContent(ctx context.Context, msg ai.Message, yield func(ai.Chunk, error) bool) bool {
	for i, p := range msg.Content {
		var chunks []ai.Chunk
		switch p.Type {
		case ai.PartText, ai.PartThinking:
			half := len(p.Text) / 2
			chunks = []ai.Chunk{
				{Index: i, Type: p.Type, Text: p.Text[:half], Signature: p.Signature},
				{Index: i, Text: p.Text[half:]},
			}
		case ai.PartToolCall:
			call := p.ToolCall
			args := string(call.Args)
			half := len(args) / 2
			chunks = []ai.Chunk{
				{Index: i, Type: ai.PartToolCall, ToolCallID: call.ID, ToolName: call.Name, Args: args[:half]},
				{Index: i, Args: args[half:]},
			}
		default:
			chunks = []ai.Chunk{{Index: i, Type: p.Type, MediaType: p.MediaType, Data: p.Data}}
		}
		for _, c := range chunks {
			if err := ctx.Err(); err != nil {
				yield(ai.Chunk{}, err)
				return false
			}
			if !yield(c, nil) {
				return false
			}
		}
	}
	return true
}
