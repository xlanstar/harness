package openairesponses

import "testing"

func TestReasoningItem(t *testing.T) {
	tests := []struct {
		name     string
		sig      string
		expected string // empty when the signature holds no reasoning item
	}{
		{name: "another api's data", sig: `[{"type":"reasoning.text","text":"t"}]`},
		{name: "not json", sig: "reasoning_content"},
		{name: "another item type", sig: `{"type":"message","id":"msg_1"}`},
		{name: "no id", sig: `{"type":"reasoning","summary":[]}`},
		{name: "id of another case", sig: `{"type":"reasoning","ID":"rs_1"}`},
		{
			name:     "only the input fields",
			sig:      `{"type":"reasoning","id":"rs_1","status":null,"summary":"x","encrypted_content":5,"content":[]}`,
			expected: `{"id":"rs_1","summary":[],"type":"reasoning"}`,
		},
		{
			name: "all input fields, encoded again",
			sig: `{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"a<b"}],` +
				`"encrypted_content":"A\/B","content":[{"type":"reasoning_text","text":"t"}]}`,
			expected: `{"content":[{"text":"t","type":"reasoning_text"}],"encrypted_content":"A/B","id":"rs_1",` +
				`"summary":[{"text":"a\u003cb","type":"summary_text"}],"type":"reasoning"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := reasoningItem(tt.sig)
			if ok != (tt.expected != "") || string(got) != tt.expected {
				t.Errorf("reasoningItem(%s) = %s, %v; expected %s", tt.sig, got, ok, tt.expected)
			}
		})
	}
}
