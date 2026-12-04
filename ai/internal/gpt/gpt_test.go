package gpt

import (
	"testing"

	"github.com/xlanstar/harness/ai"
)

func TestIsReasoning(t *testing.T) {
	for id, want := range map[string]bool{
		"gpt-5.5": true, "openai/gpt-5.5": true, "o4-mini": true, "gpt-oss-120b": true, "codex-mini": true,
		"gpt-4.1": false, "google/gemini-3-pro": false,
	} {
		if got := IsReasoning(id); got != want {
			t.Errorf("IsReasoning(%q) = %v", id, got)
		}
	}
}

func TestOffEffort(t *testing.T) {
	for id, want := range map[string]string{
		"gpt-5.5": EffortNone, "gpt-5-mini": EffortMinimal, "openai/gpt-5": EffortMinimal,
		"o4-mini": EffortLow, "gpt-6-astra": EffortLow, "gpt-oss-20b": EffortLow,
	} {
		if got := OffEffort(id); got != want {
			t.Errorf("OffEffort(%q) = %q, want %q", id, got, want)
		}
	}
}

func TestEffort(t *testing.T) {
	tests := []struct {
		name     string
		id       string
		efforts  map[ai.Thinking]string
		off      string
		level    ai.Thinking
		expected string
		isSent   bool
	}{
		{name: "off", id: "gpt-5.5", off: EffortNone, level: ai.ThinkingOff, expected: EffortNone, isSent: true},
		{name: "default", id: "gpt-5.5", level: ai.ThinkingDefault},
		{
			name:    "overridden to none",
			id:      "gpt-5.5",
			efforts: map[ai.Thinking]string{ai.ThinkingLow: ""},
			level:   ai.ThinkingLow,
		},
		{
			name:     "override wins over clamping",
			id:       "o3",
			efforts:  map[ai.Thinking]string{ai.ThinkingMax: "x"},
			level:    ai.ThinkingMax,
			expected: "x",
			isSent:   true,
		},
		{name: "minimal on gpt-5", id: "gpt-5-mini", level: ai.ThinkingMinimal, expected: "minimal", isSent: true},
		{name: "minimal without it goes up", id: "gpt-5.1", level: ai.ThinkingMinimal, expected: "low", isSent: true},
		{name: "minimal on gpt-6", id: "gpt-6-astra", level: ai.ThinkingMinimal, expected: "low", isSent: true},
		{name: "xhigh on o-series", id: "o4-mini", level: ai.ThinkingXHigh, expected: "high", isSent: true},
		{name: "xhigh on gpt-5.1", id: "openai/gpt-5.1", level: ai.ThinkingXHigh, expected: "high", isSent: true},
		{name: "xhigh on gpt-5.2", id: "gpt-5.2", level: ai.ThinkingXHigh, expected: "xhigh", isSent: true},
		{name: "max on gpt-5.5", id: "gpt-5.5", level: ai.ThinkingMax, expected: "xhigh", isSent: true},
		{name: "max on gpt-5.6", id: "gpt-5.6-sol", level: ai.ThinkingMax, expected: "max", isSent: true},
		{name: "max on gpt-6", id: "gpt-6.1-sol", level: ai.ThinkingMax, expected: "max", isSent: true},
		{
			name:     "max on bedrock gpt-oss",
			id:       "openai.gpt-oss-120b-1:0",
			level:    ai.ThinkingMax,
			expected: "high",
			isSent:   true,
		},
		{name: "max on bedrock gpt", id: "us.openai.gpt-5.5", level: ai.ThinkingMax, expected: "xhigh", isSent: true},
		{name: "other models get the name", id: "deepseek-v4", level: ai.ThinkingMax, expected: "max", isSent: true},
		{
			name:     "azure deployment gets the name",
			id:       "my-deployment",
			level:    ai.ThinkingMinimal,
			expected: "minimal",
			isSent:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, isSent := Effort(tt.id, tt.efforts, tt.off, tt.level)
			if got != tt.expected || isSent != tt.isSent {
				t.Errorf("Effort(%q, %q) = %q, %v, want %q, %v", tt.id, tt.level, got, isSent, tt.expected, tt.isSent)
			}
		})
	}
}
