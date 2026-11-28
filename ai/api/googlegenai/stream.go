package googlegenai

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strings"

	"google.golang.org/genai"

	"github.com/futurenestit/harness/ai"
	"github.com/futurenestit/harness/ai/internal/overflow"
	"github.com/futurenestit/harness/ai/internal/transient"
)

// streamReader converts the SDK's stream of responses to chunks.
//
// Gemini streams a part in pieces; text pieces of the same kind continue
// the open part. A thought signature ends its part: parts that carry one
// are replayed as they came, not merged with the next.
type streamReader struct {
	m     *Model
	rec   *replyRecorder
	yield func(ai.Chunk, error) bool

	next     int         // index of the next part
	open     ai.PartType // type of the open text or thinking part, "" for none
	openAt   int         // index of the open part
	hasCalls bool

	model    string
	usage    *genai.GenerateContentResponseUsageMetadata
	finish   genai.FinishReason
	feedback *genai.GenerateContentResponsePromptFeedback
}

// read reads the stream to its end, then yields the final chunk or an
// error, unless the consumer stops first.
func (r *streamReader) read(stream iter.Seq2[*genai.GenerateContentResponse, error]) {
	for resp, err := range stream {
		if err != nil {
			r.yield(ai.Chunk{}, r.m.apiError(err, r.rec))
			return
		}
		if !r.response(resp) {
			return
		}
	}
	if r.finish == "" && r.feedback == nil {
		r.yield(ai.Chunk{}, ai.ErrIncomplete)
		return
	}
	reason, err := r.stopReason()
	if err != nil {
		// The provider answered: who did is reported with the error.
		if r.yield(ai.Chunk{Provider: r.m.Provider, Model: r.model}, nil) {
			r.yield(ai.Chunk{}, err)
		}
		return
	}
	u := r.totalUsage()
	r.yield(ai.Chunk{StopReason: reason, Usage: &u, Provider: r.m.Provider, Model: r.model}, nil)
}

// response yields the chunks of one response and records its metadata. It
// returns false when the consumer stops.
func (r *streamReader) response(resp *genai.GenerateContentResponse) bool {
	if resp.ModelVersion != "" {
		r.model = resp.ModelVersion
	}
	if resp.UsageMetadata != nil {
		r.usage = resp.UsageMetadata
	}
	if resp.PromptFeedback != nil && resp.PromptFeedback.BlockReason != "" {
		r.feedback = resp.PromptFeedback
	}
	if len(resp.Candidates) == 0 || resp.Candidates[0] == nil {
		return true
	}
	c := resp.Candidates[0]
	if c.FinishReason != "" {
		r.finish = c.FinishReason
	}
	if c.Content == nil {
		return true
	}
	for _, p := range c.Content.Parts {
		if p != nil && !r.part(p) {
			return false
		}
	}
	return true
}

// part yields the chunk of one part, if it is part of the message.
func (r *streamReader) part(p *genai.Part) bool {
	sig := formatSignature(p.ThoughtSignature)
	if call := p.FunctionCall; call != nil {
		r.open = ""
		r.hasCalls = true
		args, err := json.Marshal(call.Args)
		if err != nil || call.Args == nil {
			args = []byte("{}")
		}
		chunk := ai.Chunk{
			Index: r.next, Type: ai.PartToolCall, ToolCallID: cmp.Or(call.ID, newToolCallID()), ToolName: call.Name,
			Args: string(args), Signature: sig,
		}
		r.next++
		return r.yield(chunk, nil)
	}
	if p.Text == "" && sig == "" {
		return true
	}
	typ := ai.PartText
	if p.Thought {
		typ = ai.PartThinking
	}
	chunk := ai.Chunk{Index: r.openAt, Text: p.Text, Signature: sig}
	if r.open != typ {
		r.open, r.openAt = typ, r.next
		r.next++
		chunk.Index, chunk.Type = r.openAt, typ
	}
	if sig != "" {
		r.open = ""
	}
	return r.yield(chunk, nil)
}

// newToolCallID returns an ID for a function call the API sent without one
// (Gemini before 3): calls must have IDs unique in the conversation.
func newToolCallID() string { return "call_" + rand.Text() }

// stopReason maps the finish reason. Safety, recitation and blocklist
// stops, and blocked prompts, are refusals (ai.ErrRefused); other stops
// that are not an answer (a malformed call, an unknown reason) are errors.
func (r *streamReader) stopReason() (ai.StopReason, error) {
	if f := r.feedback; f != nil {
		msg := cmp.Or(f.BlockReasonMessage, "the prompt was blocked")
		return "", fmt.Errorf("%w: %s: %s: %s", ai.ErrRefused, r.m.Provider, f.BlockReason, msg)
	}
	switch r.finish {
	case genai.FinishReasonStop:
		if r.hasCalls {
			return ai.StopToolUse, nil
		}
		return ai.StopEnd, nil
	case genai.FinishReasonMaxTokens:
		return ai.StopLength, nil
	case genai.FinishReasonSafety, genai.FinishReasonRecitation, genai.FinishReasonBlocklist,
		genai.FinishReasonProhibitedContent, genai.FinishReasonSPII, genai.FinishReasonImageSafety,
		genai.FinishReasonImageProhibitedContent, genai.FinishReasonImageRecitation, genai.FinishReasonModelArmor:
		return "", fmt.Errorf("%w: %s: stopped by the safety filter (%s)", ai.ErrRefused, r.m.Provider, r.finish)
	}
	return "", fmt.Errorf("%s: stopped with %s: the reply is not an answer", r.m.Provider, r.finish)
}

// totalUsage returns the usage of the reply with its cost. Gemini counts
// cached tokens within the prompt and thoughts apart from the candidates.
func (r *streamReader) totalUsage() ai.Usage {
	var u ai.Usage
	if m := r.usage; m != nil {
		u = ai.Usage{
			Input: int(m.PromptTokenCount - m.CachedContentTokenCount), CacheRead: int(m.CachedContentTokenCount),
			Output: int(m.CandidatesTokenCount + m.ThoughtsTokenCount), Reasoning: int(m.ThoughtsTokenCount),
		}
	}
	u.CostUSD = r.m.Pricing.Cost(u)
	return u
}

// apiError wraps a request or stream error, marking context overflows and
// transient failures. An error the API reported is an ai.APIError: an
// error reply has the reply's status and Retry-After (rec); an error event
// in a stream arrives in a 2xx reply, which is not the error's.
func (m *Model) apiError(err error, rec *replyRecorder) error {
	msg := err.Error()
	sdkErr, ok := errors.AsType[genai.APIError](err)
	if !ok {
		wrapped := overflow.Wrap(fmt.Errorf("%s: %w", m.Provider, err), 0, msg)
		return transient.Wrap(wrapped, 0, msg)
	}
	apiErr := &ai.APIError{Provider: m.Provider, Code: sdkErr.Status, Message: sdkErr.Message, Err: err}
	if strings.Contains(sdkErr.Status, " ") {
		apiErr.Code = "" // a reply that is not the API's JSON: the HTTP status line
	}
	if rec.status >= 300 {
		apiErr.Status = rec.status
		apiErr.RetryAfter = transient.RetryAfter(rec.header)
	}
	return transient.Wrap(overflow.Wrap(apiErr, apiErr.Status, msg), apiErr.Status, msg)
}
