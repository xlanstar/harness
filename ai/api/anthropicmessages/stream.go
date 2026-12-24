package anthropicmessages

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/ssestream"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/cache"
	"github.com/xlanstar/harness/ai/internal/overflow"
	"github.com/xlanstar/harness/ai/internal/transient"
	"github.com/xlanstar/harness/ai/internal/usage"
)

// readStream converts SDK stream events to chunks, ending with the final
// chunk or an error, unless the consumer stops first. Tool calls are
// reported under the names the request's tools have (names).
func (m *Model) readStream(
	stream *ssestream.Stream[sdk.MessageStreamEventUnion], names toolNames, yield func(ai.Chunk, error) bool,
) {
	r := &streamReader{m: m, model: m.ID}
	for stream.Next() {
		event := stream.Current()
		var chunk *ai.Chunk
		switch event.Type {
		case "message_start":
			r.startMessage(event.Message)
		case "content_block_start":
			chunk = blockStartChunk(int(event.Index), event.ContentBlock, names)
		case "content_block_delta":
			chunk = blockDeltaChunk(int(event.Index), event.Delta)
		case "message_delta":
			r.updateMessage(event)
		case "message_stop":
			r.finish(yield)
			return
		}
		if chunk != nil && !yield(*chunk, nil) {
			return
		}
	}
	if err := stream.Err(); err != nil {
		yield(ai.Chunk{}, m.wrapError(err))
		return
	}
	yield(ai.Chunk{}, ai.ErrIncomplete)
}

// streamReader collects what the events of a streamed message report about
// it as a whole, for the final chunk.
type streamReader struct {
	m           *Model
	usage       ai.Usage
	model       string
	stop        sdk.StopReason
	stopDetails sdk.RefusalStopDetails
	cost        float64
	hasCost     bool
	// isWriteSplit reports that the usage splits cache writes by
	// retention; proxies may leave it out.
	isWriteSplit bool
}

func (r *streamReader) startMessage(msg sdk.Message) {
	if msg.Model != "" {
		r.model = msg.Model
	}
	r.usage = startUsage(msg.Usage)
	r.isWriteSplit = msg.Usage.JSON.CacheCreation.Valid()
}

func (r *streamReader) updateMessage(event sdk.MessageStreamEventUnion) {
	if event.Delta.StopReason != "" {
		r.stop, r.stopDetails = event.Delta.StopReason, event.Delta.StopDetails
	}
	applyDeltaUsage(&r.usage, event.Usage)
	if !r.m.Compat.ReportsCost {
		return
	}
	if cost, ok := usage.Cost(event.Usage.RawJSON()); ok {
		r.cost, r.hasCost = cost, true
	}
}

// finish yields the final chunk, or the error the stop reason stands for.
func (r *streamReader) finish(yield func(ai.Chunk, error) bool) {
	reason, err := r.m.stopReason(r.stop, r.stopDetails)
	if err != nil {
		// The provider answered: who did is reported with the error.
		if yield(ai.Chunk{Provider: r.m.Provider, Model: r.model}, nil) {
			yield(ai.Chunk{}, err)
		}
		return
	}
	if !r.isWriteSplit && r.m.Cache == cache.Long {
		r.usage.CacheWriteLong = r.usage.CacheWrite
	}
	r.usage.CostUSD = r.m.Pricing.Cost(r.usage)
	if r.hasCost {
		r.usage.CostUSD = r.cost
	}
	yield(ai.Chunk{StopReason: reason, Usage: &r.usage, Provider: r.m.Provider, Model: r.model}, nil)
}

// blockStartChunk returns the first chunk of content block index, or nil
// for blocks that are not part of the message.
func blockStartChunk(index int, block sdk.ContentBlockStartEventContentBlockUnion, names toolNames) *ai.Chunk {
	switch block.Type {
	case "text":
		return &ai.Chunk{Index: index, Type: ai.PartText, Text: block.Text}
	case "thinking":
		return &ai.Chunk{Index: index, Type: ai.PartThinking}
	case "redacted_thinking":
		return &ai.Chunk{Index: index, Type: ai.PartThinking, Redacted: true, Text: block.Data}
	case "tool_use":
		return &ai.Chunk{Index: index, Type: ai.PartToolCall, ToolCallID: block.ID, ToolName: names.local(block.Name)}
	}
	return nil
}

// blockDeltaChunk returns the chunk of a delta of content block index, or
// nil for deltas that are not part of the message.
func blockDeltaChunk(index int, delta sdk.MessageStreamEventUnionDelta) *ai.Chunk {
	switch delta.Type {
	case "text_delta":
		return &ai.Chunk{Index: index, Text: delta.Text}
	case "thinking_delta":
		return &ai.Chunk{Index: index, Text: delta.Thinking}
	case "signature_delta":
		return &ai.Chunk{Index: index, Signature: delta.Signature}
	case "input_json_delta":
		return &ai.Chunk{Index: index, Args: delta.PartialJSON}
	}
	return nil
}

func startUsage(s sdk.Usage) ai.Usage {
	return ai.Usage{
		Input: int(s.InputTokens), Output: int(s.OutputTokens),
		CacheRead: int(s.CacheReadInputTokens), CacheWrite: int(s.CacheCreationInputTokens),
		Reasoning: int(s.OutputTokensDetails.ThinkingTokens), CacheWriteLong: int(s.CacheCreation.Ephemeral1hInputTokens),
	}
}

// applyDeltaUsage updates u with the usage of a message_delta event. Input
// and cache counts are cumulative and may be updated there (server tools);
// proxies may omit them.
func applyDeltaUsage(u *ai.Usage, d sdk.MessageDeltaUsage) {
	if !d.JSON.OutputTokens.Valid() {
		return
	}
	u.Output = int(d.OutputTokens)
	if d.JSON.OutputTokensDetails.Valid() {
		u.Reasoning = int(d.OutputTokensDetails.ThinkingTokens)
	}
	if d.InputTokens > 0 {
		u.Input = int(d.InputTokens)
	}
	if d.CacheReadInputTokens > 0 {
		u.CacheRead = int(d.CacheReadInputTokens)
	}
	if d.CacheCreationInputTokens > 0 {
		u.CacheWrite = int(d.CacheCreationInputTokens)
	}
}

// stopReason maps the API's stop reason. Refusals, safety stops, paused
// turns and unknown reasons are errors: the reply is not an answer, or may
// be cut short; refusals and safety stops wrap ai.ErrRefused. A missing
// reason, which proxies may omit, ends the turn.
func (m *Model) stopReason(s sdk.StopReason, details sdk.RefusalStopDetails) (ai.StopReason, error) {
	switch s {
	case sdk.StopReasonMaxTokens, sdk.StopReasonModelContextWindowExceeded:
		return ai.StopLength, nil
	case sdk.StopReasonToolUse:
		return ai.StopToolUse, nil
	case sdk.StopReasonRefusal:
		msg := cmp.Or(details.Explanation, "the model refused to complete the request")
		return "", fmt.Errorf("%w: %s: refusal: %s", ai.ErrRefused, m.Provider, msg)
	case "sensitive":
		return "", fmt.Errorf("%w: %s: stopped by the safety filter", ai.ErrRefused, m.Provider)
	case sdk.StopReasonPauseTurn:
		// A server-side loop paused mid-reply; it continues only when the
		// partial reply is sent back, so it is not an answer.
		return "", fmt.Errorf("%s: paused turn: the reply is incomplete", m.Provider)
	case sdk.StopReasonEndTurn, sdk.StopReasonStopSequence, "":
		return ai.StopEnd, nil
	}
	return "", fmt.Errorf("%s: unknown stop reason %q", m.Provider, s)
}

// wrapError wraps a request or stream error, marking context overflows and
// transient failures. An error the API reported is an ai.APIError; an
// error event in a stream arrives with the stream's 2xx status, which is
// not the error's.
func (m *Model) wrapError(err error) error {
	sdkErr, ok := errors.AsType[*sdk.Error](err)
	if !ok {
		msg := err.Error()
		wrapped := overflow.Wrap(fmt.Errorf("%s: %w", m.Provider, err), 0, msg)
		return transient.Wrap(wrapped, 0, msg)
	}
	apiErr := &ai.APIError{Provider: m.Provider, Code: string(sdkErr.Type()), Message: errorMessage(sdkErr), Err: err}
	if sdkErr.StatusCode >= 300 {
		apiErr.Status = sdkErr.StatusCode
		if sdkErr.Response != nil {
			apiErr.RetryAfter = transient.RetryAfter(sdkErr.Response.Header)
		}
	}
	msg := err.Error()
	return transient.Wrap(overflow.Wrap(apiErr, apiErr.Status, msg), apiErr.Status, msg)
}

// errorMessage reads the message of the API's {"error": {"message": …}}.
func errorMessage(err *sdk.Error) string {
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(err.RawJSON()), &body) != nil {
		return ""
	}
	return body.Error.Message
}
