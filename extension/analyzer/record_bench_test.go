package analyzer_test

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/analyzer"
)

// benchConversation is a conversation of n messages after a system
// message, with tool calls and results, and 20 tool declarations.
func benchConversation(n int) ([]ai.Message, []ai.ToolDecl) {
	msgs := []ai.Message{ai.SystemText(strings.Repeat("You are a careful assistant. ", 80))}
	for i := range n {
		switch i % 3 {
		case 0:
			msgs = append(msgs, ai.UserText(fmt.Sprintf("Question %d: %s", i, strings.Repeat("what about this? ", 20))))
		case 1:
			call := Call(fmt.Sprintf("c%d", i), "read", map[string]any{"path": fmt.Sprintf("file%d.go", i)})
			reading := []ai.Part{ai.TextPart("Reading."), {Type: ai.PartToolCall, ToolCall: &call}}
			msgs = append(msgs, ai.Message{Role: ai.RoleAssistant, Content: reading})
		default:
			msgs = append(msgs, ai.Message{
				Role:       ai.RoleTool,
				ToolCallID: fmt.Sprintf("c%d", i-1),
				ToolName:   "read",
				Content:    []ai.Part{ai.TextPart(strings.Repeat("package main // line\n", 60))},
			})
		}
	}
	tools := make([]ai.ToolDecl, 20)
	for i := range tools {
		tools[i] = ai.ToolDecl{
			Name:        fmt.Sprintf("tool%d", i),
			Description: strings.Repeat("Does something useful. ", 5),
			Schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string","description":"The file."}},` +
				`"required":["path"]}`),
		}
	}
	return msgs, tools
}

// BenchmarkRecorder records the calls of a conversation growing by a
// message per call, from n/2 to n messages and over again, as an agent loop
// makes them: each call hashes the whole request and looks for its cached
// prefix among the kept records, which share their leading messages.
func BenchmarkRecorder(b *testing.B) {
	for _, n := range []int{50, 200} {
		for _, isLogged := range []bool{false, true} {
			b.Run(fmt.Sprintf("messages=%d/log=%t", n, isLogged), func(b *testing.B) {
				msgs, tools := benchConversation(n)
				rec := &analyzer.Recorder{}
				if isLogged {
					rec.Log = io.Discard
				}
				m := auxModel(b, rec, "agent", replyModel{reply: ai.AssistantText("Done.")})
				var call int
				b.ReportAllocs()
				for b.Loop() {
					size := n/2 + call%(n/2) + 1
					call++
					drain(m.Stream(b.Context(), ai.ChatRequest{Model: "fake-1", Messages: msgs[:size], Tools: tools}))
				}
			})
		}
	}
}
