// Package ai defines the provider-neutral model interfaces (ChatModel,
// ClassifierModel, ImageModel and EmbeddingModel) and their message,
// request and streaming types. It must not import any other package of
// this repository: it is meant to become a separate module usable on its
// own (for example by an LLM proxy).
package ai

import (
	"encoding/json"
	"strings"
)

// Role is the author of a Message.
type Role string

// Roles.
const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool" // tool result
)

// PartType is the kind of a content Part.
type PartType string

// Part types.
const (
	PartText     PartType = "text"
	PartImage    PartType = "image"
	PartDocument PartType = "document" // a file the model reads, such as a PDF
	PartThinking PartType = "thinking"
	PartToolCall PartType = "tool_call"
)

// Part is one content block of a Message.
type Part struct {
	Type PartType `json:"type"`

	// Text holds text for PartText and PartThinking. For redacted thinking it
	// holds the provider's opaque data.
	Text string `json:"text,omitempty"`

	// Signature and Redacted are provider-specific replay data: thinking
	// signatures, and for text the message IDs some APIs need back. They
	// are only meaningful to the provider that produced them (see
	// Normalize).
	Signature string `json:"signature,omitempty"`
	Redacted  bool   `json:"redacted,omitempty"`

	// Image and document data: either inline Data with MediaType, or a
	// URL. MediaType names the document's format, e.g. "application/pdf".
	MediaType string `json:"mediaType,omitempty"`
	Data      []byte `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
	// Name is a document's file name (e.g. "report.pdf"), which some APIs
	// require and show to the model; empty gets a generic one.
	Name string `json:"name,omitempty"`

	ToolCall *ToolCall `json:"toolCall,omitempty"`
}

// ToolCall is a request from the model to run a tool.
type ToolCall struct {
	ID   string          `json:"id"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

// StopReason tells why the model stopped.
type StopReason string

// Stop reasons.
const (
	StopEnd     StopReason = "stop"
	StopLength  StopReason = "length"
	StopToolUse StopReason = "tool_use"
	StopAborted StopReason = "aborted"
	StopError   StopReason = "error" // partial reply kept after an error; never sent by providers
)

// Message is one message of a conversation.
type Message struct {
	Role    Role   `json:"role"`
	Content []Part `json:"content"`

	// Tool result fields (RoleTool).
	ToolCallID string `json:"toolCallId,omitempty"`
	ToolName   string `json:"toolName,omitempty"`
	IsError    bool   `json:"isError,omitempty"`

	// Assistant fields: what actually answered and how.
	Provider   string     `json:"provider,omitempty"`
	Model      string     `json:"model,omitempty"`
	StopReason StopReason `json:"stopReason,omitempty"`
	Usage      *Usage     `json:"usage,omitempty"`
}

// Text concatenates the text parts of the message.
func (m Message) Text() string { return PartsText(m.Content) }

// ToolCalls returns the tool calls of the message in order.
func (m Message) ToolCalls() []ToolCall {
	var out []ToolCall
	for _, p := range m.Content {
		if p.Type == PartToolCall && p.ToolCall != nil {
			out = append(out, *p.ToolCall)
		}
	}
	return out
}

// PartsText concatenates the text parts.
func PartsText(parts []Part) string {
	var b strings.Builder
	for _, p := range parts {
		if p.Type == PartText {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// TextPart returns a text Part.
func TextPart(s string) Part { return Part{Type: PartText, Text: s} }

// UserText returns a user message with a single text part.
func UserText(s string) Message { return Message{Role: RoleUser, Content: []Part{TextPart(s)}} }

// SystemText returns a system message with a single text part.
func SystemText(s string) Message { return Message{Role: RoleSystem, Content: []Part{TextPart(s)}} }

// AssistantText returns a finished (StopEnd) assistant message with a single
// text part.
func AssistantText(s string) Message {
	return Message{Role: RoleAssistant, Content: []Part{TextPart(s)}, StopReason: StopEnd}
}

// Usage is token usage and cost.
//
// Reasoning and CacheWriteLong are parts of Output and CacheWrite, not
// additions to them: totals such as ContextTokens leave them out.
type Usage struct {
	Input      int `json:"input,omitempty"` // uncached input tokens
	Output     int `json:"output,omitempty"`
	CacheRead  int `json:"cacheRead,omitempty"`
	CacheWrite int `json:"cacheWrite,omitempty"`
	// Reasoning is the part of Output the model spent thinking, where the
	// API reports it.
	Reasoning int `json:"reasoning,omitempty"`
	// CacheWriteLong is the part of CacheWrite written with long retention
	// (cache.Long), which Anthropic bills higher (Pricing.CacheWriteLong).
	CacheWriteLong int     `json:"cacheWriteLong,omitempty"`
	CostUSD        float64 `json:"costUSD,omitempty"`
}

// Add returns u + v.
func (u Usage) Add(v Usage) Usage {
	return Usage{
		Input:          u.Input + v.Input,
		Output:         u.Output + v.Output,
		CacheRead:      u.CacheRead + v.CacheRead,
		CacheWrite:     u.CacheWrite + v.CacheWrite,
		Reasoning:      u.Reasoning + v.Reasoning,
		CacheWriteLong: u.CacheWriteLong + v.CacheWriteLong,
		CostUSD:        u.CostUSD + v.CostUSD,
	}
}

// ContextTokens is the size of the context the usage describes: all input
// (cached or not) plus output.
func (u Usage) ContextTokens() int { return u.Input + u.CacheRead + u.CacheWrite + u.Output }

// IsZero reports whether u is empty.
func (u Usage) IsZero() bool { return u == Usage{} }
