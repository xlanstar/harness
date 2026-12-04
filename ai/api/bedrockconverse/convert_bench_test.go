package bedrockconverse

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/xlanstar/harness/ai"
)

// benchToolSchema is a tool input schema of the size agents declare.
const benchToolSchema = `{"type":"object","properties":{` +
	`"path":{"type":"string","description":"The path of the file, relative to the workspace root."},` +
	`"offset":{"type":"integer","minimum":1,"description":"The line to start reading from."},` +
	`"limit":{"type":"integer","minimum":1,"maximum":2000,"description":"The number of lines to read."},` +
	`"encoding":{"type":"string","enum":["utf-8","latin-1","utf-16"]}},` +
	`"required":["path"],"additionalProperties":false}`

// BenchmarkConvert converts a 50-turn history in which every answer calls
// a tool, sent with 20 tools, as an agent's requests are.
func BenchmarkConvert(b *testing.B) {
	req := ai.ChatRequest{Messages: []ai.Message{ai.SystemText("You are a coding agent.")}}
	for i := range 20 {
		req.Tools = append(req.Tools, ai.ToolDecl{
			Name: fmt.Sprintf("tool_%02d", i), Description: "Reads a file.", Schema: json.RawMessage(benchToolSchema),
		})
	}
	for i := range 50 {
		call := ai.ToolCall{
			ID: fmt.Sprintf("tooluse_kZJMlvQmRJ6eAyJE5GIl%04d", i), Name: "tool_00",
			Args: json.RawMessage(`{"path":"src/main.go","offset":1,"limit":200}`),
		}
		req.Messages = append(req.Messages,
			ai.UserText("Look at the code."),
			ai.Message{
				Role: ai.RoleAssistant, Provider: testProvider, StopReason: ai.StopToolUse,
				Content: []ai.Part{ai.TextPart("Let me read it."), {Type: ai.PartToolCall, ToolCall: &call}},
			},
			ai.Message{
				Role: ai.RoleTool, ToolCallID: call.ID, ToolName: call.Name,
				Content: []ai.Part{ai.TextPart("package main")},
			},
		)
	}
	m := &Model{Provider: testProvider, ID: claudeID}
	b.ReportAllocs()
	for b.Loop() {
		_ = m.convert(req)
	}
}
