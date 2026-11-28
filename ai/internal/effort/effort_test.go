package effort

import (
	"testing"

	"github.com/futurenestit/harness/ai"
)

func TestClamp(t *testing.T) {
	lowToHigh := []ai.Thinking{ai.ThinkingLow, ai.ThinkingMedium, ai.ThinkingHigh}
	tests := []struct {
		name      string
		level     ai.Thinking
		supported []ai.Thinking
		expected  ai.Thinking
	}{
		{name: "supported level", level: ai.ThinkingMedium, supported: lowToHigh, expected: ai.ThinkingMedium},
		{name: "above the highest goes down", level: ai.ThinkingMax, supported: lowToHigh, expected: ai.ThinkingHigh},
		{name: "below the lowest goes up", level: ai.ThinkingMinimal, supported: lowToHigh, expected: ai.ThinkingLow},
		{
			name:      "missing level goes to the nearest below",
			level:     ai.ThinkingXHigh,
			supported: []ai.Thinking{ai.ThinkingLow, ai.ThinkingHigh, ai.ThinkingMax},
			expected:  ai.ThinkingHigh,
		},
		{name: "off is kept", level: ai.ThinkingOff, supported: lowToHigh, expected: ai.ThinkingOff},
		{name: "default is kept", level: ai.ThinkingDefault, supported: lowToHigh, expected: ai.ThinkingDefault},
		{name: "nothing supported keeps the level", level: ai.ThinkingMax, expected: ai.ThinkingMax},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Clamp(tt.level, tt.supported...); got != tt.expected {
				t.Errorf("Clamp(%q, %q) = %q, want %q", tt.level, tt.supported, got, tt.expected)
			}
		})
	}
}
