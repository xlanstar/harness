package bedrockconverse

import (
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/internal/claude"
	"github.com/xlanstar/harness/ai/internal/overflow"
	"github.com/xlanstar/harness/ai/internal/transient"
)

// readStream converts stream events to chunks, ending with the final chunk
// or an error, unless the consumer stops first.
func (m *Model) readStream(stream *bedrockruntime.ConverseStreamEventStream, yield func(ai.Chunk, error) bool) {
	var (
		u         ai.Usage
		stop      types.StopReason
		isStopped bool
		blocks    = startedBlocks{}
	)
	for event := range stream.Events() {
		var (
			c      ai.Chunk
			isPart bool
		)
		switch e := event.(type) {
		case *types.ConverseStreamOutputMemberContentBlockStart:
			c, isPart = blocks.startChunk(e.Value)
		case *types.ConverseStreamOutputMemberContentBlockDelta:
			c, isPart = blocks.deltaChunk(e.Value)
		case *types.ConverseStreamOutputMemberMessageStop:
			stop, isStopped = e.Value.StopReason, true
		case *types.ConverseStreamOutputMemberMetadata:
			if e.Value.Usage != nil {
				u = m.tokenUsage(e.Value.Usage)
			}
		}
		if isPart && !yield(c, nil) {
			return
		}
	}
	if err := stream.Err(); err != nil {
		yield(ai.Chunk{}, m.wrapError(err))
		return
	}
	if !isStopped {
		yield(ai.Chunk{}, ai.ErrIncomplete)
		return
	}
	reason, err := m.stopReason(stop)
	if err != nil {
		// The provider answered: who did is reported with the error.
		if yield(ai.Chunk{Provider: m.Provider, Model: m.ID}, nil) {
			yield(ai.Chunk{}, err)
		}
		return
	}
	u.CostUSD = m.Pricing.Cost(u)
	yield(ai.Chunk{StopReason: reason, Usage: &u, Provider: m.Provider, Model: m.ID}, nil)
}

// startedBlocks records the content blocks that have had a chunk. Converse
// announces only tool use blocks with a start event, so the first chunk of
// any block, start or delta, carries its type.
type startedBlocks map[int]bool

func (s startedBlocks) chunk(i int, t ai.PartType) ai.Chunk {
	c := ai.Chunk{Index: i}
	if !s[i] {
		s[i] = true
		c.Type = t
	}
	return c
}

// startChunk returns the first chunk of a tool use block, or false for
// other blocks. Chunks are returned by value: a pointer would allocate one
// per streamed token.
func (s startedBlocks) startChunk(e types.ContentBlockStartEvent) (ai.Chunk, bool) {
	start, ok := e.Start.(*types.ContentBlockStartMemberToolUse)
	if !ok {
		return ai.Chunk{}, false
	}
	c := s.chunk(int(aws.ToInt32(e.ContentBlockIndex)), ai.PartToolCall)
	c.ToolCallID, c.ToolName = aws.ToString(start.Value.ToolUseId), aws.ToString(start.Value.Name)
	return c, true
}

// deltaChunk returns the chunk of a delta, or false for deltas that are not
// part of the message.
func (s startedBlocks) deltaChunk(e types.ContentBlockDeltaEvent) (ai.Chunk, bool) {
	i := int(aws.ToInt32(e.ContentBlockIndex))
	var c ai.Chunk
	switch d := e.Delta.(type) {
	case *types.ContentBlockDeltaMemberText:
		c = s.chunk(i, ai.PartText)
		c.Text = d.Value
	case *types.ContentBlockDeltaMemberToolUse:
		c = s.chunk(i, ai.PartToolCall)
		c.Args = aws.ToString(d.Value.Input)
	case *types.ContentBlockDeltaMemberReasoningContent:
		c = s.chunk(i, ai.PartThinking)
		switch r := d.Value.(type) {
		case *types.ReasoningContentBlockDeltaMemberText:
			c.Text = r.Value
		case *types.ReasoningContentBlockDeltaMemberSignature:
			c.Signature = r.Value
		case *types.ReasoningContentBlockDeltaMemberRedactedContent:
			c.Text, c.Redacted = base64.StdEncoding.EncodeToString(r.Value), true
		}
	default:
		return ai.Chunk{}, false
	}
	return c, true
}

// tokenUsage returns the usage of the metadata event. Cache writes with a
// one hour TTL are the long ones; without the TTL breakdown, every write
// has the TTL the cache points asked for (cachePoint).
func (m *Model) tokenUsage(t *types.TokenUsage) ai.Usage {
	u := ai.Usage{
		Input:      int(aws.ToInt32(t.InputTokens)),
		Output:     int(aws.ToInt32(t.OutputTokens)),
		CacheRead:  int(aws.ToInt32(t.CacheReadInputTokens)),
		CacheWrite: int(aws.ToInt32(t.CacheWriteInputTokens)),
	}
	for _, d := range t.CacheDetails {
		if d.Ttl == types.CacheTTLOneHour {
			u.CacheWriteLong += int(aws.ToInt32(d.InputTokens))
		}
	}
	if len(t.CacheDetails) == 0 && m.cachePoint(claude.IsModel(m.ID)).Ttl == types.CacheTTLOneHour {
		u.CacheWriteLong = u.CacheWrite
	}
	return u
}

// stopReason maps the API's stop reason. Other stops are errors: the reply
// is not an answer. Guardrail and content filter stops wrap ai.ErrRefused.
func (m *Model) stopReason(s types.StopReason) (ai.StopReason, error) {
	switch s {
	case types.StopReasonMaxTokens, types.StopReasonModelContextWindowExceeded:
		return ai.StopLength, nil
	case types.StopReasonToolUse:
		return ai.StopToolUse, nil
	case types.StopReasonEndTurn, types.StopReasonStopSequence:
		return ai.StopEnd, nil
	case types.StopReasonGuardrailIntervened, types.StopReasonContentFiltered:
		return "", fmt.Errorf("%w: %s: model stopped with %s", ai.ErrRefused, m.Provider, s)
	}
	// Malformed output, and reasons added later that may cut the reply
	// short.
	return "", fmt.Errorf("%s: model stopped with %s", m.Provider, s)
}

// wrapError wraps a request or stream error, marking context overflows and
// transient failures. An error the service reported is an ai.APIError;
// exceptions in the stream have no HTTP status.
func (m *Model) wrapError(err error) error {
	status, msg := 0, err.Error()
	var resp interface{ HTTPResponse() *smithyhttp.Response }
	hasResponse := errors.As(err, &resp) && resp.HTTPResponse() != nil && resp.HTTPResponse().Response != nil
	if hasResponse {
		status = resp.HTTPResponse().StatusCode
	}
	wrapped := fmt.Errorf("%s: %w", m.Provider, err)
	if serviceErr, ok := errors.AsType[smithy.APIError](err); ok {
		apiErr := &ai.APIError{
			Provider: m.Provider, Status: status, Code: serviceErr.ErrorCode(), Message: serviceErr.ErrorMessage(), Err: err,
		}
		if hasResponse {
			apiErr.RetryAfter = transient.RetryAfter(resp.HTTPResponse().Header)
		}
		wrapped = apiErr
	}
	return transient.Wrap(overflow.Wrap(wrapped, status, msg), status, msg)
}
