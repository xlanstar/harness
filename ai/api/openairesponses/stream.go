package openairesponses

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/openai/openai-go/v3/packages/ssestream"
	"github.com/openai/openai-go/v3/responses"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/internal/openaiwire"
	"github.com/xlanstar/harness/ai/internal/overflow"
	"github.com/xlanstar/harness/ai/internal/transient"
)

// readStream converts the events of a streamed response to chunks, ending
// with the final chunk or an error, unless the consumer stops first.
func (m *Model) readStream(
	stream *ssestream.Stream[responses.ResponseStreamEventUnion],
	yield func(ai.Chunk, error) bool,
) {
	r := &streamReader{
		yield:            yield,
		started:          map[int64]ai.PartType{},
		args:             map[int64][]byte{},
		openCalls:        map[int64]string{},
		reasoning:        map[int64]string{},
		reasoningIndexes: map[string]int64{},
	}
	var (
		u          ai.Usage
		model      = m.ID
		stop       ai.StopReason
		isFinished bool
	)
	for stream.Next() {
		e := stream.Current()
		i := e.OutputIndex
		ok := true
		switch e.Type {
		case "response.created":
			if e.Response.Model != "" {
				model = e.Response.Model
			}
		case "response.output_item.added":
			ok = r.startItem(i, e.Item)
		case "response.reasoning_summary_part.added":
			if e.SummaryIndex > 0 {
				ok = r.delta(i, ai.PartThinking, "\n\n")
			}
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			ok = r.delta(i, ai.PartThinking, e.Delta)
		case "response.output_text.delta":
			ok = r.delta(i, ai.PartText, e.Delta)
		case "response.refusal.delta":
			r.isRefused = true
			ok = r.delta(i, ai.PartText, e.Delta)
		case "response.function_call_arguments.delta":
			ok = r.delta(i, ai.PartToolCall, e.Delta)
		case "response.function_call_arguments.done":
			ok = r.finishArgs(i, e.Arguments)
		case "response.output_item.done":
			ok = r.endItem(i, e.Item)
		case "response.completed", "response.incomplete":
			isFinished = true
			resp := e.Response
			if resp.Model != "" {
				model = resp.Model
			}
			r.backfill(resp.Output)
			u = responseUsage(resp.Usage)
			var err error
			stop, err = m.stopReason(
				string(resp.Status),
				resp.IncompleteDetails.Reason,
				r.hasCalls,
				r.isRefused,
			)
			if err != nil {
				// The provider answered: who did is reported with the error.
				if yield(ai.Chunk{Provider: m.Provider, Model: model}, nil) {
					yield(ai.Chunk{}, err)
				}
				return
			}
		case "response.failed":
			yield(ai.Chunk{}, m.failure(string(e.Response.Error.Code), e.Response.Error.Message))
			return
		case "error":
			yield(ai.Chunk{}, m.failure(e.Code, e.Message))
			return
		}
		if !ok {
			return
		}
	}
	if err := stream.Err(); err != nil {
		yield(ai.Chunk{}, openaiwire.WrapError(m.Provider, err))
		return
	}
	if !isFinished {
		yield(ai.Chunk{}, ai.ErrIncomplete)
		return
	}
	// The tool calls of the message are run: a call whose item never ended
	// may hold cut-off or mixed-up arguments.
	if stop == ai.StopToolUse {
		for _, id := range r.openCalls {
			yield(ai.Chunk{}, fmt.Errorf("%s: response completed with unfinished tool call %s", m.Provider, id))
			return
		}
	}
	for _, i := range slices.Sorted(maps.Keys(r.reasoning)) {
		if !yield(ai.Chunk{Index: int(i), Signature: r.reasoning[i]}, nil) {
			return
		}
	}
	u.CostUSD = m.Pricing.Cost(u)
	yield(ai.Chunk{StopReason: stop, Usage: &u, Provider: m.Provider, Model: model}, nil)
}

// streamReader converts the events of a streamed response to chunks.
// Chunks address an output item by its output index.
type streamReader struct {
	yield            func(ai.Chunk, error) bool
	started          map[int64]ai.PartType // started items → their part type
	args             map[int64][]byte      // streamed arguments of function calls
	openCalls        map[int64]string      // function calls not done: their ID
	reasoning        map[int64]string      // reasoning items, as signatures
	reasoningIndexes map[string]int64      // reasoning item ID → output index
	hasCalls         bool
	isRefused        bool // a message holds a refusal, streamed as its text
}

// startItem yields the first chunk of item i, once.
func (r *streamReader) startItem(i int64, item responses.ResponseOutputItemUnion) bool {
	if _, ok := r.started[i]; ok {
		return true
	}
	c := ai.Chunk{Index: int(i)}
	switch item.Type {
	case "reasoning":
		c.Type = ai.PartThinking
	case "message":
		c.Type = ai.PartText
	case "function_call":
		c.Type = ai.PartToolCall
		c.ToolCallID, c.ToolName, c.Args = item.CallID+"|"+item.ID, item.Name, item.Arguments.OfString
		r.args[i], r.openCalls[i], r.hasCalls = []byte(c.Args), c.ToolCallID, true
	default:
		return true // server tools and other items are not part of the message
	}
	r.started[i] = c.Type
	return r.yield(c, nil)
}

// delta yields text, or arguments, for started item i of type t.
func (r *streamReader) delta(i int64, t ai.PartType, s string) bool {
	if r.started[i] != t || s == "" {
		return true
	}
	if t == ai.PartToolCall {
		r.args[i] = append(r.args[i], s...)
		return r.yield(ai.Chunk{Index: int(i), Args: s}, nil)
	}
	return r.yield(ai.Chunk{Index: int(i), Text: s}, nil)
}

// finishArgs yields what the final arguments of call i add to the
// streamed ones: servers may send them only when the call is done.
func (r *streamReader) finishArgs(i int64, final string) bool {
	if rest, ok := strings.CutPrefix(final, string(r.args[i])); ok {
		return r.delta(i, ai.PartToolCall, rest)
	}
	return true
}

// endItem handles the end of output item i. Items the server announces only
// now are started with their whole content.
func (r *streamReader) endItem(i int64, item responses.ResponseOutputItemUnion) bool {
	_, wasStarted := r.started[i]
	if !r.startItem(i, item) {
		return false
	}
	switch item.Type {
	case "reasoning":
		// Yielded with the final chunk: Azure may send the encrypted
		// content only in the completed response.
		r.reasoning[i], r.reasoningIndexes[item.ID] = item.RawJSON(), i
		if !wasStarted {
			var parts []string
			for _, s := range item.Summary {
				parts = append(parts, s.Text)
			}
			return r.delta(i, ai.PartThinking, strings.Join(parts, "\n\n"))
		}
	case "message":
		for _, c := range item.Content {
			if c.Type == "refusal" {
				r.isRefused = true
			}
		}
		if !wasStarted {
			var text strings.Builder
			for _, c := range item.Content {
				text.WriteString(c.Text)
				text.WriteString(c.Refusal)
			}
			if !r.delta(i, ai.PartText, text.String()) {
				return false
			}
		}
		sig, err := json.Marshal(textSignature{V: 1, ID: item.ID, Phase: string(item.Phase)})
		if err != nil || item.ID == "" {
			return true
		}
		return r.yield(ai.Chunk{Index: int(i), Signature: string(sig)}, nil)
	case "function_call":
		delete(r.openCalls, i)
		return r.finishArgs(i, item.Arguments.OfString)
	}
	return true
}

// backfill completes reasoning items with the encrypted content that only
// the completed response carries (Azure OpenAI).
func (r *streamReader) backfill(output []responses.ResponseOutputItemUnion) {
	for _, item := range output {
		i, isStreamed := r.reasoningIndexes[item.ID]
		isEncryptedReasoning := item.Type == "reasoning" && item.EncryptedContent != ""
		if !isEncryptedReasoning || !isStreamed {
			continue
		}
		if !strings.Contains(r.reasoning[i], `"encrypted_content":"`) {
			r.reasoning[i] = item.RawJSON()
		}
	}
}

// responseUsage returns the usage of a completed response. input_tokens
// includes cache reads and writes.
func responseUsage(usage responses.ResponseUsage) ai.Usage {
	cached, written := int(usage.InputTokensDetails.CachedTokens), int(usage.InputTokensDetails.CacheWriteTokens)
	return ai.Usage{
		Input: max(int(usage.InputTokens)-cached-written, 0), CacheRead: cached, CacheWrite: written,
		Output: int(usage.OutputTokens), Reasoning: int(usage.OutputTokensDetails.ReasoningTokens),
	}
}

// stopReason maps the final status of a response, and the reason it is
// incomplete. A refusal, whether the model's or the content filter's, is
// an error wrapping ai.ErrRefused; another incomplete response is an error
// unless the output limit cut it.
func (m *Model) stopReason(status, incomplete string, hasCalls, isRefused bool) (ai.StopReason, error) {
	switch {
	case isRefused:
		return "", fmt.Errorf("%w: %s: the model refused to answer", ai.ErrRefused, m.Provider)
	case status == "incomplete" && incomplete == "content_filter":
		return "", fmt.Errorf("%w: %s: response stopped by the content filter", ai.ErrRefused, m.Provider)
	case status == "incomplete" && incomplete == "max_output_tokens":
		return ai.StopLength, nil
	case status == "incomplete":
		return "", fmt.Errorf("%s: response incomplete: %s", m.Provider, cmp.Or(incomplete, "no reason given"))
	case hasCalls:
		return ai.StopToolUse, nil
	}
	return ai.StopEnd, nil
}

// failure is the error of a failed response or an error event.
func (m *Model) failure(code, msg string) error {
	err := &ai.APIError{
		Provider: m.Provider, Code: code, Message: msg,
		Err: fmt.Errorf("%s: %s", cmp.Or(code, "error"), cmp.Or(msg, "no message")),
	}
	detail := code + " " + msg
	return transient.Wrap(overflow.Wrap(err, 0, detail), 0, detail)
}
