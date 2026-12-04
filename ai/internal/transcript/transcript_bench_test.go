package transcript

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/internal/claude"
)

// benchHistory is a coding agent's history of turns with a tool call and
// its result each, which every request resends.
func benchHistory(turns int) []ai.Message {
	msgs := []ai.Message{ai.SystemText("You are a coding agent.")}
	for i := range turns {
		id := "toolu_" + strconv.Itoa(i)
		msgs = append(msgs,
			ai.UserText("Fix the parser."),
			ai.Message{
				Role: ai.RoleAssistant, Provider: "anthropic", StopReason: ai.StopToolUse,
				Content: []ai.Part{
					{Type: ai.PartThinking, Text: "The lexer drops a token.", Signature: "sig"},
					ai.TextPart("Let me look."),
					{
						Type:     ai.PartToolCall,
						ToolCall: &ai.ToolCall{ID: id, Name: "read", Args: json.RawMessage(`{"path":"lexer.go"}`)},
					},
				},
			},
			ai.Message{
				Role:       ai.RoleTool,
				ToolCallID: id,
				ToolName:   "read",
				Content:    []ai.Part{ai.TextPart(strings.Repeat("x", 512))},
			},
		)
	}
	return msgs
}

func BenchmarkPrepare(b *testing.B) {
	msgs := benchHistory(100)
	opts := map[string]Options{
		"same provider":  {Provider: "anthropic", ToolID: claude.ToolID},
		"other provider": {Provider: "openai"},
	}
	for _, name := range []string{"same provider", "other provider"} {
		b.Run(name, func(b *testing.B) {
			o := opts[name]
			b.ReportAllocs()
			for b.Loop() {
				_ = Prepare(msgs, o)
			}
		})
	}
}

func BenchmarkClampMaxTokens(b *testing.B) {
	req := ai.ChatRequest{Messages: benchHistory(100)}
	b.ReportAllocs()
	for b.Loop() {
		_ = ClampMaxTokens(req, 200_000, 32_000)
	}
}
