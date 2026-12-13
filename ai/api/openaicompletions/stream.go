package openaicompletions

import (
	"encoding/json"
	"fmt"

	sdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/ssestream"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/internal/openaiwire"
	"github.com/xlanstar/harness/ai/internal/transient"
	"github.com/xlanstar/harness/ai/internal/usage"
)

// readStream converts the chunks of a streamed completion to ai chunks,
// ending with the final chunk or an error, unless the consumer stops first.
func (m *Model) readStream(stream *ssestream.Stream[sdk.ChatCompletionChunk], yield func(ai.Chunk, error) bool) {
	r := &streamReader{
		yield:        yield,
		partIndexes:  map[string]int{},
		toolCallIDs:  map[int64]string{},
		toolCallGens: map[int64]int{},
	}
	var (
		u       ai.Usage
		finish  string
		model   = m.ID
		cost    float64
		hasCost bool
	)
	for stream.Next() {
		chunk := stream.Current()
		if chunk.Model != "" {
			model = chunk.Model
		}
		if chunk.JSON.Usage.Valid() {
			raw := chunk.Usage.RawJSON()
			u = parseUsage(raw)
			if m.Compat.ReportsCost {
				cost, hasCost = usage.Cost(raw)
			}
		}
		for _, choice := range chunk.Choices {
			if choice.FinishReason != "" {
				finish = choice.FinishReason
			}
			if !r.readDelta(choice.Delta) {
				return
			}
		}
	}
	if err := stream.Err(); err != nil {
		yield(ai.Chunk{}, openaiwire.WrapError(m.Provider, err))
		return
	}
	if finish == "" {
		yield(ai.Chunk{}, ai.ErrIncomplete)
		return
	}
	stop, err := m.stopReason(finish, r.hasCalls, r.isRefused)
	if err != nil {
		// The provider answered: who did is reported with the error.
		if yield(ai.Chunk{Provider: m.Provider, Model: model}, nil) {
			yield(ai.Chunk{}, err)
		}
		return
	}
	if signature := r.signature(); signature != "" {
		c := r.partChunk(reasoningKey, ai.PartThinking)
		c.Signature = signature
		if !yield(c, nil) {
			return
		}
	}
	u.CostUSD = m.Pricing.Cost(u)
	if hasCost {
		u.CostUSD = cost
	}
	yield(ai.Chunk{StopReason: stop, Usage: &u, Provider: m.Provider, Model: model}, nil)
}

// streamReader converts streamed deltas to chunks. The reasoning, the text
// and each tool call are parts of their own, indexed in the order they
// first appear.
type streamReader struct {
	yield       func(ai.Chunk, error) bool
	partIndexes map[string]int // reasoningKey, textKey or toolCallKey → part index
	// Some compatible servers send parallel calls with the same index; a
	// new call ID at a used index starts a new call.
	toolCallIDs    map[int64]string
	toolCallGens   map[int64]int
	details        reasoningDetails
	reasoningField string // the field the reasoning text came in
	hasCalls       bool
	isRefused      bool // the model refused; the refusal is streamed as text
}

// readDelta yields the chunks of a choice delta. It reports false when the
// consumer stopped.
func (r *streamReader) readDelta(delta sdk.ChatCompletionChunkChoiceDelta) bool {
	var rawDetails []map[string]any
	if decodeExtraField(delta.JSON.ExtraFields, "reasoning_details", &rawDetails) {
		r.details.add(rawDetails)
	}
	if text, field, ok := reasoningText(delta); ok {
		if r.reasoningField == "" {
			r.reasoningField = field
		}
		c := r.partChunk(reasoningKey, ai.PartThinking)
		c.Text = text
		if !r.yield(c, nil) {
			return false
		}
	}
	for _, text := range []string{delta.Content, delta.Refusal} {
		if text == "" {
			continue
		}
		c := r.partChunk(textKey, ai.PartText)
		c.Text = text
		if !r.yield(c, nil) {
			return false
		}
	}
	if delta.Refusal != "" {
		r.isRefused = true
	}
	for _, tc := range delta.ToolCalls {
		r.hasCalls = true
		c := r.partChunk(r.toolCallKey(tc), ai.PartToolCall)
		c.ToolCallID, c.ToolName, c.Args = tc.ID, tc.Function.Name, tc.Function.Arguments
		if !r.yield(c, nil) {
			return false
		}
	}
	return true
}

// Part keys of the reasoning and the text; see also toolCallKey.
const (
	reasoningKey = "reasoning"
	textKey      = "text"
)

// partChunk returns a chunk of the part key, typed t when it is the part's
// first.
func (r *streamReader) partChunk(key string, t ai.PartType) ai.Chunk {
	i, ok := r.partIndexes[key]
	if !ok {
		i = len(r.partIndexes)
		r.partIndexes[key] = i
	}
	c := ai.Chunk{Index: i}
	if !ok {
		c.Type = t
	}
	return c
}

// toolCallKey returns the part key of a streamed tool call: "tool:index:n",
// where n counts the calls seen at that index.
func (r *streamReader) toolCallKey(tc sdk.ChatCompletionChunkChoiceDeltaToolCall) string {
	if tc.ID != "" {
		if prev, ok := r.toolCallIDs[tc.Index]; ok && prev != tc.ID {
			r.toolCallGens[tc.Index]++
		}
		r.toolCallIDs[tc.Index] = tc.ID
	}
	return fmt.Sprintf("tool:%d:%d", tc.Index, r.toolCallGens[tc.Index])
}

// signature returns the signature of the thinking part, opaque to
// everything but this adapter: the reasoning details to send back, or else
// the field the reasoning came in.
func (r *streamReader) signature() string {
	if len(r.details) > 0 {
		if b, err := json.Marshal(r.details); err == nil {
			return string(b)
		}
	}
	return r.reasoningField
}

// chunkUsage is a streamed usage object. prompt_tokens includes cache reads
// and writes; servers report reads in different places (OpenAI and
// OpenRouter in prompt_tokens_details, DeepSeek as prompt_cache_hit_tokens,
// Kimi at the top level).
type chunkUsage struct {
	PromptTokens         int  `json:"prompt_tokens"`
	CompletionTokens     int  `json:"completion_tokens"`
	CachedTokens         *int `json:"cached_tokens"`
	PromptCacheHitTokens *int `json:"prompt_cache_hit_tokens"`
	Details              struct {
		CachedTokens     *int `json:"cached_tokens"`
		CacheWriteTokens int  `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

// parseUsage reads a raw usage object; fields it cannot read count as zero.
func parseUsage(raw string) ai.Usage {
	var u chunkUsage
	_ = json.Unmarshal([]byte(raw), &u)
	var read int
	for _, cached := range []*int{u.Details.CachedTokens, u.PromptCacheHitTokens, u.CachedTokens} {
		if cached != nil {
			read = *cached
			break
		}
	}
	written := u.Details.CacheWriteTokens
	return ai.Usage{
		Input: max(u.PromptTokens-read-written, 0), CacheRead: read, CacheWrite: written, Output: u.CompletionTokens,
		Reasoning: u.CompletionDetails.ReasoningTokens,
	}
}

// stopReason maps a finish_reason. Refusals, content filter and error stops
// are errors: the reply is not an answer. Refusals and the content filter
// wrap ai.ErrRefused, which sending the request again does not change;
// error stops are transient. Other unknown reasons of compatible servers
// end the turn.
func (m *Model) stopReason(finish string, hasCalls, isRefused bool) (ai.StopReason, error) {
	switch {
	case isRefused:
		return "", fmt.Errorf("%w: %s: the model refused to answer", ai.ErrRefused, m.Provider)
	case finish == "content_filter":
		return "", fmt.Errorf("%w: %s: finish_reason %s", ai.ErrRefused, m.Provider, finish)
	case finish == "length":
		return ai.StopLength, nil
	case finish == "tool_calls", finish == "function_call":
		return ai.StopToolUse, nil
	case finish == "network_error", finish == "error":
		return "", transient.Wrap(fmt.Errorf("%s: finish_reason %s", m.Provider, finish), 0, finish)
	case finish == "insufficient_system_resource", finish == "aborted": // DeepSeek's interruptions
		return "", fmt.Errorf("%w: %s: finish_reason %s", ai.ErrTransient, m.Provider, finish)
	}
	if hasCalls {
		return ai.StopToolUse, nil
	}
	return ai.StopEnd, nil
}
