package ai

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ChatRequest is a provider-neutral model request. The zero value of every
// setting keeps the model's default.
type ChatRequest struct {
	Model      string     `json:"model,omitempty"`
	Messages   []Message  `json:"messages"` // including system messages
	Tools      []ToolDecl `json:"tools,omitempty"`
	Thinking   Thinking   `json:"thinking,omitempty"`
	MaxTokens  int        `json:"maxTokens,omitempty"`
	ToolChoice ToolChoice `json:"toolChoice,omitzero"`
	// Temperature (0 to 2) and TopP (0 to 1) are sampling preferences:
	// adapters drop them for models or settings that reject them (reasoning
	// models while they reason, Claude with thinking or from Opus 4.7 on).
	Temperature *float64 `json:"temperature,omitempty"`
	TopP        *float64 `json:"topP,omitempty"`
	// Stop ends the reply before the first of these sequences. An API
	// without stop sequences (the Responses API) fails the request.
	Stop []string `json:"stop,omitempty"`
	// OutputSchema asks for a reply that is JSON text matching a schema.
	OutputSchema *OutputSchema `json:"outputSchema,omitempty"`
	// CacheKey groups requests that share a prompt prefix, which helps
	// OpenAI route them to the same cache (prompt_cache_key). Other APIs
	// ignore it.
	CacheKey string `json:"cacheKey,omitempty"`
}

// OutputSchema is a structured output format: the reply's text is JSON
// matching Schema.
type OutputSchema struct {
	// Name identifies the format to the model: letters, digits, "_" and
	// "-", at most 64 characters.
	Name string `json:"name"`
	// Schema is a JSON Schema object.
	Schema json.RawMessage `json:"schema"`
	// Strict asks for constrained decoding where it is optional (OpenAI),
	// which supports only a subset of JSON Schema. Anthropic, Bedrock and
	// Gemini always constrain.
	Strict bool `json:"strict,omitempty"`
}

var outputSchemaName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// Validate reports a request that no model can answer: a negative
// MaxTokens, an unknown Thinking effort or tool choice mode, a tool without
// a name or with the name of another, a tool choice that requires a call
// without tools or names a tool that is not among them, a Temperature or
// TopP out of range, an empty stop sequence, or an OutputSchema without a
// valid name or a JSON object schema. Models call it before sending
// anything.
func (r ChatRequest) Validate() error {
	if r.MaxTokens < 0 {
		return fmt.Errorf("ai: negative max tokens %d", r.MaxTokens)
	}
	if err := r.validateSampling(); err != nil {
		return err
	}
	switch r.Thinking {
	case ThinkingDefault, ThinkingOff, ThinkingMinimal, ThinkingLow, ThinkingMedium, ThinkingHigh, ThinkingXHigh,
		ThinkingMax:
	default:
		return fmt.Errorf("ai: unknown thinking effort %q", r.Thinking)
	}
	names := make(map[string]bool, len(r.Tools))
	for i, t := range r.Tools {
		if t.Name == "" {
			return fmt.Errorf("ai: tool %d has no name", i)
		}
		if names[t.Name] {
			return fmt.Errorf("ai: duplicate tool %q", t.Name)
		}
		names[t.Name] = true
	}
	switch r.ToolChoice.Mode {
	case ToolChoiceAuto, ToolChoiceNone:
	case ToolChoiceRequired:
		if len(r.Tools) == 0 {
			return errors.New("ai: tool choice required without tools")
		}
	case ToolChoiceNamed:
		if r.ToolChoice.Name == "" {
			return errors.New("ai: named tool choice without a name")
		}
		if !names[r.ToolChoice.Name] {
			return fmt.Errorf("ai: tool choice names %q, which is not among the tools", r.ToolChoice.Name)
		}
	default:
		return fmt.Errorf("ai: unknown tool choice mode %q", r.ToolChoice.Mode)
	}
	if r.OutputSchema != nil {
		return r.OutputSchema.validate()
	}
	return nil
}

func (r ChatRequest) validateSampling() error {
	if t := r.Temperature; t != nil && !inRange(*t, 2) {
		return fmt.Errorf("ai: temperature %v is not between 0 and 2", *t)
	}
	if p := r.TopP; p != nil && !inRange(*p, 1) {
		return fmt.Errorf("ai: top p %v is not between 0 and 1", *p)
	}
	if slices.Contains(r.Stop, "") {
		return errors.New("ai: empty stop sequence")
	}
	return nil
}

// inRange reports whether v is in [0, highest]; NaN is not.
func inRange(v, highest float64) bool {
	return !math.IsNaN(v) && v >= 0 && v <= highest
}

func (s OutputSchema) validate() error {
	if !outputSchemaName.MatchString(s.Name) {
		return fmt.Errorf("ai: output schema name %q is not 1 to 64 letters, digits, _ or -", s.Name)
	}
	trimmed := bytes.TrimSpace(s.Schema)
	opensObject := len(trimmed) > 0 && trimmed[0] == '{'
	if !opensObject || !json.Valid(trimmed) {
		return fmt.Errorf("ai: output schema %q is not a json object", s.Name)
	}
	return nil
}

// Clone returns a copy whose Messages, their Content, Tools, sampling
// settings, Stop and OutputSchema can be modified independently; tool
// calls, image data and schema bytes are shared.
func (r ChatRequest) Clone() ChatRequest {
	// slices.Clone keeps nil and empty apart, so the copy marshals the same.
	out := r
	out.Messages = slices.Clone(r.Messages)
	for i := range out.Messages {
		out.Messages[i].Content = slices.Clone(out.Messages[i].Content)
	}
	out.Tools = slices.Clone(r.Tools)
	out.Temperature = clonePointer(r.Temperature)
	out.TopP = clonePointer(r.TopP)
	out.Stop = slices.Clone(r.Stop)
	out.OutputSchema = clonePointer(r.OutputSchema)
	return out
}

func clonePointer[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// MapText returns a copy of r with fn applied to every text part
// (system, user, assistant and tool results).
func (r ChatRequest) MapText(fn func(string) string) ChatRequest {
	out := r.Clone()
	for i := range out.Messages {
		for j := range out.Messages[i].Content {
			p := &out.Messages[i].Content[j]
			if p.Type == PartText {
				p.Text = fn(p.Text)
			}
		}
	}
	return out
}

// AppendContext returns a copy of r with a user message holding text
// appended at the end. It is meant for transient context (RAG, memory).
func (r ChatRequest) AppendContext(text string) ChatRequest {
	out := r.Clone()
	out.Messages = append(out.Messages, UserText(text))
	return out
}

// LastUserText returns the text of the last user message.
func (r ChatRequest) LastUserText() string {
	for _, v := range slices.Backward(r.Messages) {
		if v.Role == RoleUser {
			return v.Text()
		}
	}
	return ""
}

// Rough token estimates.
const (
	messageOverheadTokens = 4
	imageTokens           = 1200
	// documentPageTokens is the high end of Anthropic's 1500 to 3000 tokens
	// per PDF page: models read a page as its text and its image.
	documentPageTokens = 3000
	// documentPageBytes guesses the pages of a PDF whose page objects are
	// compressed out of sight.
	documentPageBytes = 64 << 10
)

// EstimateTextTokens estimates the tokens of s by script: about four ASCII
// characters per token, one token per CJK character (Han, kana, Hangul),
// and about two characters per token for everything else (accented
// letters, Cyrillic, punctuation, emoji). Counting every character as a
// quarter token underestimates Chinese text about threefold.
func EstimateTextTokens(s string) int {
	var counts scriptCounts
	for _, r := range s {
		counts.add(r)
	}
	return counts.tokens()
}

// estimateBytesTokens is EstimateTextTokens for text held in bytes (JSON,
// text documents), so that non-ASCII text counts by script too. It decodes
// b in place: a string conversion would copy it on every estimate.
func estimateBytesTokens(b []byte) int {
	var counts scriptCounts
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		counts.add(r)
		b = b[size:]
	}
	return counts.tokens()
}

// scriptCounts counts the characters of a text by the scripts that
// EstimateTextTokens tells apart.
type scriptCounts struct{ ascii, cjk, other int }

func (c *scriptCounts) add(r rune) {
	switch {
	case r < 0x80:
		c.ascii++
	case isCJK(r):
		c.cjk++
	default:
		c.other++
	}
}

func (c scriptCounts) tokens() int { return c.cjk + (c.ascii+3)/4 + (c.other+1)/2 }

// isCJK checks the blocks most CJK text uses before the script tables,
// whose lookups are several times slower. TestIsCJK keeps the shortcuts
// within the tables.
func isCJK(r rune) bool {
	switch {
	case r < 0x1100: // below Hangul Jamo, the first CJK character
		return false
	case r >= 0x4E00 && r <= 0x9FFF, // CJK Unified Ideographs
		r >= 0x3041 && r <= 0x3096, // Hiragana letters
		r >= 0x30A1 && r <= 0x30FA, // Katakana letters
		r >= 0xAC00 && r <= 0xD7A3: // Hangul syllables
		return true
	}
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

// EstimateMessageTokens estimates the tokens of one message.
func EstimateMessageTokens(m Message) int {
	n := messageOverheadTokens
	for _, p := range m.Content {
		switch p.Type {
		case PartText, PartThinking:
			n += EstimateTextTokens(p.Text)
		case PartImage:
			n += imageTokens
		case PartDocument:
			n += estimateDocumentTokens(p)
		case PartToolCall:
			if p.ToolCall != nil {
				n += EstimateTextTokens(p.ToolCall.Name) + estimateBytesTokens(p.ToolCall.Args)
			}
		}
	}
	return n
}

// estimateDocumentTokens counts inline text documents as text, and other
// documents (PDF) by page; a document behind a URL counts as one page.
func estimateDocumentTokens(p Part) int {
	if strings.HasPrefix(p.MediaType, "text/") && len(p.Data) > 0 {
		return estimateBytesTokens(p.Data)
	}
	return countPDFPages(p.Data) * documentPageTokens
}

// countPDFPages counts the page objects ("/Type /Page") of a PDF, at least
// one. PDFs that compress their objects hide them; their size stands in.
func countPDFPages(data []byte) int {
	var pages int
	for rest := data; ; {
		i := bytes.Index(rest, []byte("/Type"))
		if i < 0 {
			break
		}
		rest = bytes.TrimLeft(rest[i+len("/Type"):], " \t\r\n")
		name, isPage := bytes.CutPrefix(rest, []byte("/Page"))
		endsName := len(name) == 0 || !isPDFNameByte(name[0])
		if isPage && endsName {
			pages++
		}
	}
	if pages == 0 {
		pages = len(data) / documentPageBytes
	}
	return max(pages, 1)
}

// isPDFNameByte reports whether b continues a PDF name: "/Pages" is not
// "/Page".
func isPDFNameByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
}

// EstimateTokens estimates the input tokens of a request.
func EstimateTokens(r ChatRequest) int {
	var n int
	for _, m := range r.Messages {
		n += EstimateMessageTokens(m)
	}
	for _, t := range r.Tools {
		n += EstimateTextTokens(t.Name) + EstimateTextTokens(t.Description) + estimateBytesTokens(t.Schema)
	}
	return n
}

// Normalize prepares a history that may mix providers for sending to
// provider. Provider-specific data produced by another provider (thinking
// signatures, redacted thinking) cannot be replayed: thinking from other
// providers is dropped. Messages without a recorded provider are kept as is.
// The result shares msgs when nothing is dropped: Clone a request built from
// it before changing its messages in place.
func Normalize(msgs []Message, provider string) []Message {
	// Copied only from the first message to change: in a history from one
	// provider nothing changes, and every model call normalizes it all.
	var out []Message
	for i, m := range msgs {
		isReplayable := m.Role != RoleAssistant || m.Provider == "" || provider == "" || m.Provider == provider
		firstThinking := -1
		if !isReplayable {
			firstThinking = slices.IndexFunc(m.Content, isThinking)
		}
		if firstThinking < 0 {
			if out != nil {
				out = append(out, m)
			}
			continue
		}
		if out == nil {
			out = make([]Message, i, len(msgs))
			copy(out, msgs)
		}
		parts := append(make([]Part, 0, len(m.Content)-1), m.Content[:firstThinking]...)
		for _, p := range m.Content[firstThinking+1:] {
			if !isThinking(p) {
				parts = append(parts, p)
			}
		}
		m.Content = parts
		out = append(out, m)
	}
	if out == nil {
		return msgs
	}
	return out
}

func isThinking(p Part) bool { return p.Type == PartThinking }
