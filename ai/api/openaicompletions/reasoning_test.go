package openaicompletions

import "testing"

func TestReplayDetails(t *testing.T) {
	const (
		detail       = `{"type":"reasoning.text","text":"t"}`
		replayedText = `{"text":"t","type":"reasoning.text"}`
	)
	tests := []struct {
		name       string
		signatures []string
		expected   string
	}{
		{name: "reasoning field name", signatures: []string{"reasoning_content"}, expected: ""},
		{name: "null", signatures: []string{"null"}, expected: ""},
		{name: "empty array", signatures: []string{"[]"}, expected: ""},
		{name: "unknown detail type", signatures: []string{`[{"type":"other"}]`}, expected: ""},
		{name: "not json", signatures: []string{"[x"}, expected: ""},
		{name: "array after whitespace", signatures: []string{" \n\t[" + detail + "]"}, expected: "[" + replayedText + "]"},
		{
			name:       "arrays concatenated in order",
			signatures: []string{"[" + detail + "]", "reasoning", `[{"type":"reasoning.encrypted","data":"d"}]`},
			expected:   `[` + replayedText + `,{"data":"d","type":"reasoning.encrypted"}]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := string(replayDetails(tt.signatures)); got != tt.expected {
				t.Errorf("replayDetails(%q) = %s, expected %s", tt.signatures, got, tt.expected)
			}
		})
	}
}
