package googlegenai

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
// a tool with a thought signature, sent with 20 tools, as an agent's
// requests to Gemini 3 are.
func BenchmarkConvert(b *testing.B) {
	sig := formatSignature(make([]byte, 256))
	req := ai.ChatRequest{Messages: []ai.Message{ai.SystemText("You are a coding agent.")}}
	for i := range 20 {
		req.Tools = append(req.Tools, ai.ToolDecl{
			Name: fmt.Sprintf("tool_%02d", i), Description: "Reads a file.", Schema: json.RawMessage(benchToolSchema),
		})
	}
	for i := range 50 {
		call := ai.ToolCall{
			ID: fmt.Sprintf("call_8KmZ2c4XoQe7Vh1Rk0pL%04d", i), Name: "tool_00",
			Args: json.RawMessage(`{"path":"src/main.go","offset":1,"limit":200}`),
		}
		req.Messages = append(req.Messages,
			ai.UserText("Look at the code."),
			ai.Message{
				Role: ai.RoleAssistant, Provider: testProvider, StopReason: ai.StopToolUse,
				Content: []ai.Part{
					ai.TextPart("Let me read it."),
					{Type: ai.PartToolCall, ToolCall: &call, Signature: sig},
				},
			},
			ai.Message{
				Role: ai.RoleTool, ToolCallID: call.ID, ToolName: call.Name,
				Content: []ai.Part{ai.TextPart("package main")},
			},
		)
	}
	m := &Model{Provider: testProvider, ID: "gemini-3-pro-preview"}
	b.ReportAllocs()
	for b.Loop() {
		_, _ = m.convert(req)
	}
}
