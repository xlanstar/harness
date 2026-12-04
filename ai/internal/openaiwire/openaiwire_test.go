package openaiwire

import "testing"

func TestSanitizeID(t *testing.T) {
	tests := []struct {
		name     string
		id       string
		expected string
	}{
		{name: "empty", id: "", expected: ""},
		{name: "allowed characters", id: "call_AZaz09-x", expected: "call_AZaz09-x"},
		{name: "punctuation", id: "toolu_01.x:y|z", expected: "toolu_01_x_y_z"},
		{name: "one rune per character", id: "call_é", expected: "call__"},
		{name: "invalid utf-8", id: "call_\xff\xfe", expected: "call___"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SanitizeID(tt.id); got != tt.expected {
				t.Errorf("SanitizeID(%q) = %q, expected %q", tt.id, got, tt.expected)
			}
		})
	}
}
