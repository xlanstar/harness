package compact_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/extension/compact"
)

// BenchmarkTranscript renders a conversation of 100 tool calls whose
// results are 8 KiB of output, as compact.Model does for every summary.
func BenchmarkTranscript(b *testing.B) {
	output := strings.Repeat("ok  \tgithub.com/example/pkg\t0.012s\n", 8<<10/36)
	var msgs []ai.Message
	for i := range 100 {
		call := ai.ToolCall{ID: fmt.Sprintf("c%d", i), Name: "bash", Args: []byte(`{"command":"go test ./..."}`)}
		msgs = append(msgs,
			ai.Message{
				Role:    ai.RoleAssistant,
				Content: []ai.Part{ai.TextPart("Running the tests."), {Type: ai.PartToolCall, ToolCall: &call}},
			},
			ai.Message{Role: ai.RoleTool, ToolCallID: call.ID, ToolName: call.Name, Content: []ai.Part{ai.TextPart(output)}},
		)
	}
	for _, maxToolChars := range []int{0, 2000} {
		b.Run(fmt.Sprintf("maxToolChars=%d", maxToolChars), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				compact.Transcript(msgs, maxToolChars)
			}
		})
	}
}
