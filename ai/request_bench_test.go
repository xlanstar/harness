package ai

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

// benchHistory is a coding agent's history: turns of a user message, an
// assistant reply with thinking, text and a tool call, and a large tool
// result. Every request resends it.
func benchHistory(turns int) []Message {
	var msgs []Message
	msgs = append(msgs, SystemText(strings.Repeat("You are a careful coding agent. ", 40)))
	for i := range turns {
		id := "toolu_" + strconv.Itoa(i)
		msgs = append(msgs,
			UserText(strings.Repeat("Please fix the failing test in the parser. ", 5)),
			Message{
				Role: RoleAssistant, Provider: "anthropic", Model: "claude-sonnet-4-6", StopReason: StopToolUse,
				Content: []Part{
					{
						Type:      PartThinking,
						Text:      strings.Repeat("The test fails because the lexer drops a token. ", 8),
						Signature: "sig",
					},
					TextPart("Let me look at the lexer."),
					{Type: PartToolCall, ToolCall: &ToolCall{
						ID:   id,
						Name: "read",
						Args: json.RawMessage(`{"path":"internal/lexer/lexer.go","offset":120,"limit":80}`),
					}},
				},
			},
			Message{
				Role: RoleTool, ToolCallID: id, ToolName: "read",
				Content: []Part{TextPart(strings.Repeat("func (l *Lexer) next() token { return l.scan() } // 字句解析\n", 40))},
			},
		)
	}
	return msgs
}

func BenchmarkEstimateTextTokens(b *testing.B) {
	texts := map[string]string{
		"ascii": strings.Repeat("func (l *Lexer) next() token { return l.scan() }\n", 80),
		"cjk":   strings.Repeat("字句解析器が次のトークンを返す。어휘 분석기", 80),
		"mixed": strings.Repeat("The lexer — 字句解析 — returns the next token, café.\n", 80),
	}
	for _, name := range []string{"ascii", "cjk", "mixed"} {
		b.Run(name, func(b *testing.B) {
			s := texts[name]
			b.ReportAllocs()
			for b.Loop() {
				_ = EstimateTextTokens(s)
			}
		})
	}
}

func BenchmarkEstimateTokens(b *testing.B) {
	req := ChatRequest{Messages: benchHistory(50)}
	b.ReportAllocs()
	for b.Loop() {
		_ = EstimateTokens(req)
	}
}

func BenchmarkNormalize(b *testing.B) {
	msgs := benchHistory(50)
	for _, provider := range []string{"anthropic", "openai"} {
		b.Run(provider, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = Normalize(msgs, provider)
			}
		})
	}
}
