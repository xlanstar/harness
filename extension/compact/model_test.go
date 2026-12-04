package compact_test

import (
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/extension/compact"
)

func TestTranscript_toolResultCut(t *testing.T) {
	tests := []struct {
		name         string
		result       string
		maxToolChars int
		expected     string
	}{
		{"shorter", "héllo", 6, "[bash result]: héllo\n"},
		{"exactly the limit", "héllo", 5, "[bash result]: héllo\n"},
		{"cut by runes", "héllo wörld", 5, "[bash result]: héllo …(truncated)\n"},
		{"no limit", "héllo wörld", 0, "[bash result]: héllo wörld\n"},
		{"invalid utf-8 kept when whole", "a\xffb", 3, "[bash result]: a\xffb\n"},
		{"invalid utf-8 replaced when cut", "a\xffbc", 3, "[bash result]: a\uFFFDb …(truncated)\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := ai.Message{Role: ai.RoleTool, ToolName: "bash", Content: []ai.Part{ai.TextPart(tt.result)}}
			if got := compact.Transcript([]ai.Message{msg}, tt.maxToolChars); got != tt.expected {
				t.Errorf("Transcript = %q, want %q", got, tt.expected)
			}
		})
	}
}
