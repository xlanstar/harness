package googlegenai

import (
	"encoding/json"
	"testing"

	"google.golang.org/genai"

	"github.com/xlanstar/harness/ai"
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
		{id: "gemini-3-flash-preview", thinking: ai.ThinkingDefault, want: &genai.ThinkingConfig{IncludeThoughts: true}},
		{id: "gemini-3-flash-preview", thinking: ai.ThinkingMinimal, want: level(genai.ThinkingLevelMinimal)},
		{id: "gemini-3-flash-preview", thinking: ai.ThinkingMax, want: level(genai.ThinkingLevelHigh)},
		{
			id:       "gemini-3-flash-preview",
			thinking: ai.ThinkingOff,
			want:     off(level(genai.ThinkingLevelMinimal)), // cannot turn off
		},
		// Pro takes low and high: medium gets the level below, minimal the
		// lowest above.
		{id: "gemini-3.1-pro-preview", thinking: ai.ThinkingMedium, want: level(genai.ThinkingLevelLow)},
		{id: "gemini-3.1-pro-preview", thinking: ai.ThinkingMinimal, want: level(genai.ThinkingLevelLow)},
		{id: "gemini-3.1-pro-preview", thinking: ai.ThinkingOff, want: off(level(genai.ThinkingLevelLow))},
		{id: "gemini-3.1-pro-preview", thinking: ai.ThinkingXHigh, want: level(genai.ThinkingLevelHigh)},
		{id: "gemini-flash-latest", thinking: ai.ThinkingMedium, want: level(genai.ThinkingLevelMedium)},
		{id: "gemma-4-31b-it", thinking: ai.ThinkingMedium, want: level(genai.ThinkingLevelMinimal)},
		{id: "gemini-2.5-flash", thinking: ai.ThinkingOff, want: off(budget(0))},
		{id: "gemini-2.5-flash", thinking: ai.ThinkingMinimal, want: budget(128)},
		{id: "gemini-2.5-flash", thinking: ai.ThinkingMax, want: budget(24576)},
		{id: "gemini-2.5-flash-lite", thinking: ai.ThinkingMinimal, want: budget(512)},
		{id: "gemini-2.5-pro", thinking: ai.ThinkingOff, want: off(budget(128))}, // cannot turn off
		{id: "gemini-2.5-pro", thinking: ai.ThinkingHigh, want: budget(32768)},
		{id: "gemini-2.0-flash", thinking: ai.ThinkingHigh},
		{id: "gemma-3-27b-it", thinking: ai.ThinkingDefault},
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
