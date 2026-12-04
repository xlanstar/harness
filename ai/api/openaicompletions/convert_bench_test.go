package openaicompletions

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/xlanstar/harness/ai"
)

// benchRequest is a 50-turn history in which every answer reasons, calls a
// tool and reads its result, offered 20 tools: every request resends it.
func benchRequest() ai.ChatRequest {
	req := ai.ChatRequest{Messages: []ai.Message{ai.SystemText("You are a helpful agent.")}}
	for i := range 50 {
		id := fmt.Sprintf("call_%d", i)
		call := ai.ToolCall{ID: id, Name: "read_file", Args: json.RawMessage(`{"path":"src/main.go","limit":200}`)}
		req.Messages = append(req.Messages,
			ai.UserText("Look at the code and tell me what it does."),
			ai.Message{
				Role: ai.RoleAssistant, Provider: testProvider, StopReason: ai.StopToolUse,
				Content: []ai.Part{
					{Type: ai.PartThinking, Text: "I should read the file first.", Signature: "reasoning_content"},
					ai.TextPart("Let me read it."),
					{Type: ai.PartToolCall, ToolCall: &call},
				},
			},
			ai.Message{
				Role: ai.RoleTool, ToolCallID: id, ToolName: "read_file",
				Content: []ai.Part{ai.TextPart("package main\n\nfunc main() {}\n")},
			},
		)
	}
	for i := range 20 {
		req.Tools = append(req.Tools, ai.ToolDecl{
			Name: fmt.Sprintf("tool_%d", i), Description: "Reads a file of the workspace.",
			Schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string","description":"The file."},` +
				`"limit":{"type":"integer","minimum":1}},"required":["path"]}`),
		})
	}
	return req
}

// BenchmarkConvert builds the request of benchRequest.
func BenchmarkConvert(b *testing.B) {
	req := benchRequest()
	m := &Model{
		Provider:  testProvider,
		ID:        "deepseek-reasoner",
		Reasoning: true,
		Compat:    Compat{EmptyReasoningContent: true},
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = m.convert(req)
	}
}
