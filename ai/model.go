package ai

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"iter"
)

// ErrContextOverflow reports that the request does not fit in the model's
// context window. Models wrap it so that errors.Is(err, ErrContextOverflow)
// holds; the kernel compacts and retries once.
var ErrContextOverflow = errors.New("ai: context overflow")

// ErrTransient reports a failure that the same request may not meet again:
// rate limits, overloaded or unavailable servers, dropped connections.
// Models wrap it so that errors.Is(err, ErrTransient) holds, for a retry
// policy to act on; the kernel does not retry. Quota, billing and
// authentication errors are not transient, and a context overflow is
// reported as ErrContextOverflow only.
var ErrTransient = errors.New("ai: transient error")

// ErrRefused reports that the model declined to answer, or that a content
// filter or guardrail stopped it, so that callers can tell a refusal from a
// failure. Models of every kind wrap it so that errors.Is(err, ErrRefused)
// holds. It is not transient: the same request gets the same refusal.
var ErrRefused = errors.New("ai: refused")

// ErrIncomplete reports a stream that ended without a final chunk.
var ErrIncomplete = errors.New("ai: stream ended without stop reason")

// ChatModel streams a response for a request.
//
// Contract: the last Chunk carries StopReason, Usage and the provider and
// model that actually answered (routing or proxy models must report them
// truthfully). Failures are errors: context overflows wrap
// ErrContextOverflow, transient failures ErrTransient, and refusals
// (including content filter and guardrail stops) ErrRefused; a refusal's
// text, if any, streams first as the reply's text. A failure the service
// reported is an *APIError, read with errors.As. A request that fails
// ChatRequest.Validate fails without being sent. A ChatModel must never
// panic.
type ChatModel interface {
	Info() ModelInfo
	Stream(ctx context.Context, req ChatRequest) iter.Seq2[Chunk, error]
}

// ModelInfo describes a model's kind, limits, capabilities and price. Zero
// sizes mean unknown.
type ModelInfo struct {
	Provider      string    `json:"provider,omitempty"`
	ID            string    `json:"id,omitempty"`
	Type          ModelType `json:"type,omitempty"`
	ContextWindow int       `json:"contextWindow,omitempty"`
	MaxOutput     int       `json:"maxOutput,omitempty"`

	// Capabilities.
	Thinking bool `json:"thinking,omitempty"`
	Images   bool `json:"images,omitempty"`
	// Documents reports that the model reads document parts (PDF).
	Documents bool `json:"documents,omitempty"`
	Tools     bool `json:"tools,omitempty"`

	Pricing Pricing `json:"pricing,omitzero"`
}

// ModelType is the kind of a model: the interface it implements.
type ModelType string

// Model types.
const (
	// ModelTypeChat is the zero value, against the usual unknown-at-zero
	// rule: infos and catalogs from before the field are all chat models,
	// and stay valid (as in pi).
	ModelTypeChat       ModelType = ""
	ModelTypeClassifier ModelType = "classifier"
	ModelTypeImage      ModelType = "image"
	ModelTypeEmbedding  ModelType = "embedding"
)

// Pricing is the price in USD per million tokens.
type Pricing struct {
	Input      float64 `json:"input,omitempty"`
	Output     float64 `json:"output,omitempty"`
	CacheRead  float64 `json:"cacheRead,omitempty"`
	CacheWrite float64 `json:"cacheWrite,omitempty"`
	// CacheWriteLong prices the cache writes with long retention
	// (Usage.CacheWriteLong; Anthropic bills them at twice the input price
	// instead of 1.25 times). Zero prices them as CacheWrite.
	CacheWriteLong float64 `json:"cacheWriteLong,omitempty"`
	// LongContext, when set, prices the whole request instead of these
	// prices when its input, cached or not, is more than
	// LongContextThreshold tokens (Gemini Pro above 200k, OpenAI above
	// 272k). Its own LongContext is ignored.
	LongContext          *Pricing `json:"longContext,omitempty"`
	LongContextThreshold int      `json:"longContextThreshold,omitempty"`
}

// Cost returns the cost of u in USD.
func (p Pricing) Cost(u Usage) float64 {
	if p.LongContext != nil && u.Input+u.CacheRead+u.CacheWrite > p.LongContextThreshold {
		p = *p.LongContext
	}
	shortWrites := u.CacheWrite - u.CacheWriteLong
	longWritePrice := cmp.Or(p.CacheWriteLong, p.CacheWrite)
	return (float64(u.Input)*p.Input + float64(u.Output)*p.Output + float64(u.CacheRead)*p.CacheRead +
		float64(shortWrites)*p.CacheWrite + float64(u.CacheWriteLong)*longWritePrice) / 1e6
}

// Thinking is the reasoning effort. Empty means the model's default.
//
// The efforts are ordered: minimal < low < medium < high < xhigh < max.
// Off turns thinking off, or asks for the least the model allows when it
// cannot be turned off. A model without the requested effort gets the
// nearest one below that it has, or its lowest when it has none below: it
// never spends more than asked, unless it cannot think that little.
type Thinking string

// Thinking efforts.
const (
	ThinkingDefault Thinking = ""
	ThinkingOff     Thinking = "off"
	ThinkingMinimal Thinking = "minimal"
	ThinkingLow     Thinking = "low"
	ThinkingMedium  Thinking = "medium"
	ThinkingHigh    Thinking = "high"
	ThinkingXHigh   Thinking = "xhigh"
	ThinkingMax     Thinking = "max"
)

// ToolChoiceMode controls whether and which tool the model must call.
type ToolChoiceMode string

// Tool choice modes.
const (
	ToolChoiceAuto     ToolChoiceMode = "" // model decides
	ToolChoiceNone     ToolChoiceMode = "none"
	ToolChoiceRequired ToolChoiceMode = "required"
	ToolChoiceNamed    ToolChoiceMode = "tool" // must call ToolChoice.Name
)

// ToolChoice selects tool calling behaviour.
type ToolChoice struct {
	Mode ToolChoiceMode `json:"mode,omitempty"`
	Name string         `json:"name,omitempty"`
}

// ToolDecl declares a tool to the model.
type ToolDecl struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Schema      json.RawMessage `json:"schema,omitempty"`
}

// Chunk is one streamed piece of an assistant message.
//
// Content deltas address a part by Index. The first chunk of a part sets Type
// (and ToolCallID/ToolName for tool calls); later chunks append Text,
// Signature or Args. The final chunk sets StopReason, Usage, Provider and
// Model.
type Chunk struct {
	Index int      `json:"index"`
	Type  PartType `json:"type,omitempty"`

	Text      string `json:"text,omitempty"`      // text or thinking delta
	Signature string `json:"signature,omitempty"` // thinking signature delta
	Redacted  bool   `json:"redacted,omitempty"`

	ToolCallID string `json:"toolCallId,omitempty"`
	ToolName   string `json:"toolName,omitempty"`
	Args       string `json:"args,omitempty"` // tool arguments JSON delta

	MediaType string `json:"mediaType,omitempty"` // complete image part
	Data      []byte `json:"data,omitempty"`

	StopReason StopReason `json:"stopReason,omitempty"`
	Usage      *Usage     `json:"usage,omitempty"`
	Provider   string     `json:"provider,omitempty"`
	Model      string     `json:"model,omitempty"`
}

// IsFinal reports whether c is the final chunk.
func (c Chunk) IsFinal() bool { return c.StopReason != "" }

// HasContent reports whether c adds to a part of the message. A chunk
// without content carries only metadata (stop reason, usage, provider,
// model); Accumulator adds no part for it.
func (c Chunk) HasContent() bool {
	return c.Type != "" || c.Text != "" || c.Signature != "" || c.Args != "" ||
		c.ToolCallID != "" || c.ToolName != "" || len(c.Data) > 0 || c.Redacted
}

// Accumulator builds an assistant Message from chunks. The zero value is
// ready to use.
type Accumulator struct {
	parts      []partBuffer
	posByIndex map[int]int // chunk index → position in parts
	msg        Message
	isComplete bool
}

// partBuffer accumulates the deltas of one part in byte slices: appending
// to strings would copy the whole text for every chunk.
type partBuffer struct {
	part            Part
	text, signature []byte
	args            []byte // tool call
}

// Add folds a chunk into the message.
func (a *Accumulator) Add(c Chunk) {
	if c.HasContent() {
		a.addContent(c)
	}
	if c.IsFinal() {
		a.isComplete = true
		a.msg.StopReason = c.StopReason
		if c.Usage != nil {
			u := *c.Usage
			a.msg.Usage = &u
		}
	}
	if c.Provider != "" {
		a.msg.Provider = c.Provider
	}
	if c.Model != "" {
		a.msg.Model = c.Model
	}
}

func (a *Accumulator) addContent(c Chunk) {
	b := a.bufferFor(c)
	b.text = append(b.text, c.Text...)
	b.signature = append(b.signature, c.Signature...)
	p := &b.part
	if c.Redacted {
		p.Redacted = true
	}
	if c.MediaType != "" {
		p.MediaType = c.MediaType
	}
	if len(c.Data) > 0 {
		p.Data = append(p.Data, c.Data...)
	}
	if p.ToolCall != nil {
		if c.ToolCallID != "" {
			p.ToolCall.ID = c.ToolCallID
		}
		if c.ToolName != "" {
			p.ToolCall.Name = c.ToolName
		}
		b.args = append(b.args, c.Args...)
	}
}

// bufferFor returns the buffer of the part c addresses, starting the part on
// its first chunk; a first chunk without Type starts a text part.
func (a *Accumulator) bufferFor(c Chunk) *partBuffer {
	if pos, ok := a.posByIndex[c.Index]; ok {
		return &a.parts[pos]
	}
	if a.posByIndex == nil {
		a.posByIndex = map[int]int{}
	}
	part := Part{Type: cmp.Or(c.Type, PartText)}
	if part.Type == PartToolCall {
		part.ToolCall = &ToolCall{}
	}
	a.parts = append(a.parts, partBuffer{part: part})
	pos := len(a.parts) - 1
	a.posByIndex[c.Index] = pos
	return &a.parts[pos]
}

// TypeAt returns the type of the part addressed by chunk index i.
func (a *Accumulator) TypeAt(i int) PartType {
	if pos, ok := a.posByIndex[i]; ok {
		return a.parts[pos].part.Type
	}
	return ""
}

// IsComplete reports whether the final chunk was seen.
func (a *Accumulator) IsComplete() bool { return a.isComplete }

// Message returns the accumulated assistant message. Tool arguments that are
// not valid JSON are kept as a JSON string so the message stays encodable.
func (a *Accumulator) Message() Message {
	m := a.msg
	m.Role = RoleAssistant
	m.Content = make([]Part, len(a.parts))
	for pos, b := range a.parts {
		p := b.part
		p.Text, p.Signature = string(b.text), string(b.signature)
		if p.ToolCall != nil {
			tc := *p.ToolCall
			tc.Args = NormalizeArgs(b.args)
			p.ToolCall = &tc
		}
		m.Content[pos] = p
	}
	return m
}

// NormalizeArgs returns a copy of raw if it is valid JSON, "{}" if empty, and
// otherwise the raw text encoded as a JSON string.
func NormalizeArgs(raw []byte) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage("{}")
	}
	if json.Valid(raw) {
		return json.RawMessage(bytes.Clone(raw))
	}
	b, _ := json.Marshal(string(raw))
	return b
}

// Collect drains a stream into a message. It returns ErrIncomplete if the
// stream ends without a final chunk.
func Collect(seq iter.Seq2[Chunk, error]) (Message, error) {
	var a Accumulator
	for c, err := range seq {
		if err != nil {
			return a.Message(), err
		}
		a.Add(c)
	}
	if !a.IsComplete() {
		return a.Message(), ErrIncomplete
	}
	return a.Message(), nil
}

// Complete runs a request to completion and returns the text and usage. On
// error they are those received before it.
func Complete(ctx context.Context, m ChatModel, req ChatRequest) (string, Usage, error) {
	msg, err := Collect(m.Stream(ctx, req))
	var u Usage
	if msg.Usage != nil {
		u = *msg.Usage
	}
	return msg.Text(), u, err
}

// ErrorStream returns a stream that yields only err.
func ErrorStream(err error) iter.Seq2[Chunk, error] {
	return func(yield func(Chunk, error) bool) { yield(Chunk{}, err) }
}
