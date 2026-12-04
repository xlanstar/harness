package openairesponses

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/xlanstar/harness/ai"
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

// BenchmarkConvertToolCalls converts a 50-turn history in which every
// answer calls a tool, as agents do: each call ID is mapped on every
// request.
func BenchmarkConvertToolCalls(b *testing.B) {
	var req ai.ChatRequest
	for i := range 50 {
		id := fmt.Sprintf("call_8KmZ2c4XoQe7Vh1Rk0pL%04d|fc_68a1f0c2e4b08190a3d5c7e9f1b3d5%04d", i, i)
		call := ai.ToolCall{ID: id, Name: "read_file", Args: json.RawMessage(`{"path":"src/main.go"}`)}
		req.Messages = append(req.Messages,
			ai.UserText("Look at the code."),
			ai.Message{
				Role: ai.RoleAssistant, Provider: testProvider, StopReason: ai.StopToolUse,
				Content: []ai.Part{ai.TextPart("Let me read it."), {Type: ai.PartToolCall, ToolCall: &call}},
			},
			ai.Message{Role: ai.RoleTool, ToolCallID: id, Content: []ai.Part{ai.TextPart("package main")}},
		)
	}
	m := newModel("gpt-5")
	b.ReportAllocs()
	for b.Loop() {
		_ = m.convert(req)
	}
}
