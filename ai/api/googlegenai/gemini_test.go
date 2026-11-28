package googlegenai

import (
	"encoding/json"
	"testing"

	"google.golang.org/genai"

	"github.com/futurenestit/harness/ai"
)

func TestThinkingConfig(t *testing.T) {
	budget := func(n int32) *genai.ThinkingConfig {
		return &genai.ThinkingConfig{IncludeThoughts: true, ThinkingBudget: &n}
	}
	level := func(l genai.ThinkingLevel) *genai.ThinkingConfig {
		return &genai.ThinkingConfig{IncludeThoughts: true, ThinkingLevel: l}
	}
	off := func(c *genai.ThinkingConfig) *genai.ThinkingConfig {
		c.IncludeThoughts = false
		return c
	}
	for _, tc := range []struct {
		id       string
		thinking ai.Thinking
		want     *genai.ThinkingConfig
	}{
		{"gemini-3-flash-preview", ai.ThinkingDefault, &genai.ThinkingConfig{IncludeThoughts: true}},
		{"gemini-3-flash-preview", ai.ThinkingMinimal, level(genai.ThinkingLevelMinimal)},
		{"gemini-3-flash-preview", ai.ThinkingMax, level(genai.ThinkingLevelHigh)},
		{"gemini-3-flash-preview", ai.ThinkingOff, off(level(genai.ThinkingLevelMinimal))}, // cannot turn off
		// Pro takes low and high: medium gets the level below, minimal the
		// lowest above.
		{"gemini-3.1-pro-preview", ai.ThinkingMedium, level(genai.ThinkingLevelLow)},
		{"gemini-3.1-pro-preview", ai.ThinkingMinimal, level(genai.ThinkingLevelLow)},
		{"gemini-3.1-pro-preview", ai.ThinkingOff, off(level(genai.ThinkingLevelLow))},
		{"gemini-3.1-pro-preview", ai.ThinkingXHigh, level(genai.ThinkingLevelHigh)},
		{"gemini-flash-latest", ai.ThinkingMedium, level(genai.ThinkingLevelMedium)},
		{"gemma-4-31b-it", ai.ThinkingMedium, level(genai.ThinkingLevelMinimal)},
		{"gemini-2.5-flash", ai.ThinkingOff, off(budget(0))},
		{"gemini-2.5-flash", ai.ThinkingMinimal, budget(128)},
		{"gemini-2.5-flash", ai.ThinkingMax, budget(24576)},
		{"gemini-2.5-flash-lite", ai.ThinkingMinimal, budget(512)},
		{"gemini-2.5-pro", ai.ThinkingOff, off(budget(128))}, // cannot turn off
		{"gemini-2.5-pro", ai.ThinkingHigh, budget(32768)},
		{"gemini-2.0-flash", ai.ThinkingHigh, nil},
		{"gemma-3-27b-it", ai.ThinkingDefault, nil},
	} {
		got := thinkingConfig(tc.id, tc.thinking)
		if !sameThinkingConfig(got, tc.want) {
			t.Errorf("thinkingConfig(%s, %q) = %s, want %s", tc.id, tc.thinking, formatConfig(got), formatConfig(tc.want))
		}
	}
}

func sameThinkingConfig(a, b *genai.ThinkingConfig) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.IncludeThoughts == b.IncludeThoughts && a.ThinkingLevel == b.ThinkingLevel &&
		(a.ThinkingBudget == nil) == (b.ThinkingBudget == nil) &&
		(a.ThinkingBudget == nil || *a.ThinkingBudget == *b.ThinkingBudget)
}

func formatConfig(c *genai.ThinkingConfig) string {
	if c == nil {
		return "nil"
	}
	b, _ := json.Marshal(c)
	return string(b)
}

func TestIsGemini3(t *testing.T) {
	for id, want := range map[string]bool{
		"gemini-3-pro-preview":    true,
		"gemini-3.6-flash":        true,
		"gemini-flash-latest":     true, // an alias of a current model
		"gemini-2.5-flash":        false,
		"models/gemini-2.0-flash": false,
		"gemini-live-2.5-flash":   false,
	} {
		if got := isGemini3(id); got != want {
			t.Errorf("isGemini3(%q) = %v, want %v", id, got, want)
		}
	}
}
