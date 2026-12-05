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
		{name: "shorter", result: "héllo", maxToolChars: 6, expected: "[bash result]: héllo\n"},
		{name: "exactly the limit", result: "héllo", maxToolChars: 5, expected: "[bash result]: héllo\n"},
		{name: "cut by runes", result: "héllo wörld", maxToolChars: 5, expected: "[bash result]: héllo …(truncated)\n"},
		{name: "no limit", result: "héllo wörld", maxToolChars: 0, expected: "[bash result]: héllo wörld\n"},
		{name: "invalid utf-8 kept when whole", result: "a\xffb", maxToolChars: 3, expected: "[bash result]: a\xffb\n"},
		{
			name:         "invalid utf-8 replaced when cut",
			result:       "a\xffbc",
			maxToolChars: 3,
			expected:     "[bash result]: a\uFFFDb …(truncated)\n",
		},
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
