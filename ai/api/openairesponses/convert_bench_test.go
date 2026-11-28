package openairesponses

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/futurenestit/harness/ai"
)

// BenchmarkConvert converts a 50-turn history whose answers carry 8 KB
// encrypted reasoning, as every request resends it. reasoningItem decodes
// and re-encodes each one, about a quarter of the request building time.
func BenchmarkConvert(b *testing.B) {
	sig, err := json.Marshal(map[string]any{
		"type": "reasoning", "id": "rs_1",
		"summary":           []any{map[string]any{"type": "summary_text", "text": "s"}},
		"encrypted_content": strings.Repeat("A", 8192),
	})
	if err != nil {
		b.Fatal(err)
	}
	var req ai.ChatRequest
	for range 50 {
		req.Messages = append(req.Messages, ai.UserText("hi"), ai.Message{
			Role: ai.RoleAssistant, Provider: testProvider, StopReason: ai.StopEnd,
			Content: []ai.Part{{Type: ai.PartThinking, Text: "think", Signature: string(sig)}, ai.TextPart("answer")},
		})
	}
	m := newModel("gpt-5")
	b.ReportAllocs()
	for b.Loop() {
		_ = m.convert(req)
	}
}
