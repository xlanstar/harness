// Package aitest provides scripted models for tests: an ai.ChatModel whose
// same conversation position always gets the same reply, so runs are
// reproducible across crash and recovery, and an ai.ClassifierModel, an
// ai.ImageModel and an ai.EmbeddingModel that answer calls in order. Like
// the adapters, they fail requests that do not validate without answering
// them. Hang and Gate hold a chat reply, for tests that act while it
// streams.
package aitest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"sync"

	"github.com/xlanstar/harness/ai"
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

// Hang answers with a stream that sends nothing and blocks until ctx is
// done, then fails with ctx.Err(): a provider that never replies, for
// tests that abort a call.
func Hang() Response {
	return func(ai.ChatRequest) (ai.Message, error) { return ai.Message{}, &gateError{} }
}

// Gate answers as r does, but holds the stream after its first chunk, a
// partial delta of r's message, until release is closed or receives; then
// it finishes r's message normally, failing with r's error if any. A
// message without content is held before it finishes. When ctx is done
// first, the stream fails with ctx.Err(). Tests use it to act while a reply
// streams (abort, steer, watch live deltas).
func Gate(release <-chan struct{}, r Response) Response {
	return func(req ai.ChatRequest) (ai.Message, error) {
		msg, err := r(req)
		return msg, &gateError{release: release, err: err}
	}
}

// gateError is the error a Hang or Gate response returns to Model.Stream,
// which holds the stream on it instead of failing: Response takes no ctx to
// wait on itself.
type gateError struct {
	release <-chan struct{} // nil holds until ctx is done
	err     error           // the reply's own
}

func (g *gateError) Error() string {
	return "aitest: a Hang or Gate response streams only through Model.Stream"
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
	var g *gateError
	if errors.As(err, &g) {
		err = g.err
	}
	if err != nil {
		return streamReply(ctx, msg, err, g)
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
	return streamReply(ctx, msg, nil, g)
}

// StreamMessage streams a complete message as chunks: text in two deltas,
// tool arguments in two deltas, then the final chunk. It stops with
// ctx.Err() if ctx is cancelled.
func StreamMessage(ctx context.Context, msg ai.Message) iter.Seq2[ai.Chunk, error] {
	return streamReply(ctx, msg, nil, nil)
}

// streamReply streams the content of msg, then the final chunk, or fails
// with err instead. A non-nil g holds the stream after the first chunk.
func streamReply(ctx context.Context, msg ai.Message, err error, g *gateError) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		chunks := contentChunks(msg)
		if g != nil {
			first := min(1, len(chunks))
			if !yieldChunks(ctx, chunks[:first], yield) {
				return
			}
			chunks = chunks[first:]
			select {
			case <-g.release:
			case <-ctx.Done():
				yield(ai.Chunk{}, ctx.Err())
				return
			}
		}
		if !yieldChunks(ctx, chunks, yield) {
			return
		}
		if err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		stop := msg.StopReason
		if stop == "" {
			stop = ai.StopEnd
		}
		yield(ai.Chunk{StopReason: stop, Usage: msg.Usage, Provider: msg.Provider, Model: msg.Model}, nil)
	}
}

// contentChunks splits the parts of msg into chunks, text and tool
// arguments in two deltas to exercise accumulation.
func contentChunks(msg ai.Message) []ai.Chunk {
	var chunks []ai.Chunk
	for i, p := range msg.Content {
		switch p.Type {
		case ai.PartText, ai.PartThinking:
			half := len(p.Text) / 2
			chunks = append(chunks,
				ai.Chunk{Index: i, Type: p.Type, Text: p.Text[:half], Signature: p.Signature},
				ai.Chunk{Index: i, Text: p.Text[half:]},
			)
		case ai.PartToolCall:
			call := p.ToolCall
			args := string(call.Args)
			half := len(args) / 2
			chunks = append(chunks,
				ai.Chunk{Index: i, Type: ai.PartToolCall, ToolCallID: call.ID, ToolName: call.Name, Args: args[:half]},
				ai.Chunk{Index: i, Args: args[half:]},
			)
		default:
			chunks = append(chunks, ai.Chunk{Index: i, Type: p.Type, MediaType: p.MediaType, Data: p.Data})
		}
	}
	return chunks
}

// yieldChunks yields chunks unless ctx is done, which fails the stream. It
// reports whether the stream may go on.
func yieldChunks(ctx context.Context, chunks []ai.Chunk, yield func(ai.Chunk, error) bool) bool {
	for _, c := range chunks {
		if err := ctx.Err(); err != nil {
			yield(ai.Chunk{}, err)
			return false
		}
		if !yield(c, nil) {
			return false
		}
	}
	return true
}
