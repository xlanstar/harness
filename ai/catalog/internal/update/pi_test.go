package main

import (
	"crypto/sha512"
	"encoding/base64"
	"strings"
	"testing"
)

func TestSourceModels(t *testing.T) {
	src := source{files: map[string][]byte{
		"anthropic.json": []byte(`{"anthropic-messages": {
			"chat:claude-haiku-5-5": {"id": "claude-haiku-5-5", "type": "chat", "reasoning": true, "input": ["text", "image"],
				"contextWindow": 1000000, "maxTokens": 128000,
				"cost": {"input": 0.1, "output": 0.5, "cacheRead": 0.01, "cacheWrite": 0.125,
					"tiers": [{"inputTokensAbove": 100000, "input": 0.5, "output": 2.5, "cacheRead": 0.05, "cacheWrite": 0.625}]}},
			"chat:claude-sonnet-4-5": {"id": "claude-sonnet-4-5", "type": "chat", "input": ["text"],
				"contextWindow": 1000000, "maxTokens": 64000, "cost": {"input": 3, "output": 15}}}}`),
		"openai.json": []byte(`{
			"openai-decisions": {"classifier:gpt-6-luna": {"id": "gpt-6-luna", "type": "classifier", "input": ["text"],
				"contextWindow": 922000, "maxTokens": null,
				"cost": {"input": 0.1, "output": 0, "cacheRead": 0.1, "cacheWrite": 0.1,
					"tiers": [{"inputTokensAbove": 272000, "input": 0.2, "cacheRead": 0.2, "cacheWrite": 0.2}]}}},
			"openai-responses": {
				"chat:gpt-tiers": {"id": "gpt-tiers", "type": "chat", "contextWindow": 400000, "maxTokens": 128000,
					"cost": {"input": 1, "tiers": [{"inputTokensAbove": 1, "input": 2}, {"inputTokensAbove": 2, "input": 3}]}},
				"chat:gpt-free": {"id": "gpt-free", "type": "chat", "contextWindow": 400000, "maxTokens": 128000, "cost": {"input": 0}},
				"chat:gpt-huge-output": {"id": "gpt-huge-output", "type": "chat", "contextWindow": 1000, "maxTokens": 2000,
					"cost": {"input": 1}}}}`),
		"openai-codex.json": []byte(`{"openai-codex-responses": {
			"chat:gpt-6-astra": {"id": "gpt-6-astra", "type": "chat", "reasoning": true, "input": ["text", "image"],
				"contextWindow": 272000, "maxTokens": 128000, "cost": {"input": 10, "output": 50}}}}`),
		"openrouter.json": []byte(`{"openai-completions": {
			"chat:openai/gpt-5": {"id": "openai/gpt-5", "type": "chat", "contextWindow": 400000, "maxTokens": 128000, "cost": {"input": 1.25}},
			"chat:openai/gpt-5:batch": {"id": "openai/gpt-5:batch", "type": "chat", "contextWindow": 400000, "maxTokens": 128000, "cost": {"input": 0.6}},
			"chat:deepseek/deepseek-v4": {"id": "deepseek/deepseek-v4", "type": "chat", "contextWindow": 400000, "maxTokens": 128000, "cost": {"input": 1}}},
			"openrouter-images": {"image:openai/gpt-image-1": {"id": "openai/gpt-image-1", "type": "image", "cost": {"input": 5}}}}`),
		"amazon-bedrock.json": []byte(`{"bedrock-converse-stream": {
			"chat:us-gov.anthropic.claude-sonnet-5": {"id": "us-gov.anthropic.claude-sonnet-5", "type": "chat", "contextWindow": 1000000, "maxTokens": 128000, "cost": {"input": 2}},
			"chat:meta.llama4": {"id": "meta.llama4", "type": "chat", "contextWindow": 1000000, "maxTokens": 128000, "cost": {"input": 1}}}}`),
		"google.json": []byte(`{}`),
		"deepseek.json": []byte(`{"openai-completions": {
			"chat:deepseek-flash": {"id": "deepseek-flash", "type": "chat", "reasoning": true, "input": ["text", "image"],
				"contextWindow": 1000000, "maxTokens": 384000, "cost": {"input": 0.3, "output": 1.2, "cacheRead": 0.006}}}}`),
	}}

	entries, skipped, err := src.models()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, m := range entries {
		got[keyOf(m).String()] = entryLiteral(m)
	}
	want := map[string]string{
		// Claude: one-hour cache writes at twice the input price, in every tier.
		"anthropic claude-haiku-5-5":               `{Provider: "anthropic", ID: "claude-haiku-5-5", ContextWindow: 1_000_000, MaxOutput: 128_000, Thinking: true, Images: true, Tools: true, Pricing: ai.Pricing{Input: 0.1, Output: 0.5, CacheRead: 0.01, CacheWrite: 0.125, CacheWriteLong: 0.2, LongContext: &ai.Pricing{Input: 0.5, Output: 2.5, CacheRead: 0.05, CacheWrite: 0.625, CacheWriteLong: 1}, LongContextThreshold: 100_000}}`,
		"anthropic claude-sonnet-4-5":              `{Provider: "anthropic", ID: "claude-sonnet-4-5", ContextWindow: 200_000, MaxOutput: 64_000, Tools: true, Pricing: ai.Pricing{Input: 3, Output: 15, CacheWriteLong: 6}}`,
		"openai gpt-6-luna (classifier)":           `{Provider: "openai", ID: "gpt-6-luna", Type: ai.ModelTypeClassifier, ContextWindow: 922_000, Pricing: ai.Pricing{Input: 0.1, LongContext: &ai.Pricing{Input: 0.2}, LongContextThreshold: 272_000}}`,
		"openai-codex gpt-6-astra":                 `{Provider: "openai-codex", ID: "gpt-6-astra", ContextWindow: 272_000, MaxOutput: 128_000, Thinking: true, Images: true, Tools: true, Pricing: ai.Pricing{Input: 10, Output: 50}}`,
		"openrouter openai/gpt-5":                  `{Provider: "openrouter", ID: "openai/gpt-5", ContextWindow: 400_000, MaxOutput: 128_000, Tools: true, Pricing: ai.Pricing{Input: 1.25}}`,
		"bedrock us-gov.anthropic.claude-sonnet-5": `{Provider: "bedrock", ID: "us-gov.anthropic.claude-sonnet-5", ContextWindow: 1_000_000, MaxOutput: 128_000, Tools: true, Pricing: ai.Pricing{Input: 2, CacheWriteLong: 4}}`,
		"deepseek deepseek-flash":                  `{Provider: "deepseek", ID: "deepseek-flash", ContextWindow: 1_000_000, MaxOutput: 384_000, Thinking: true, Images: true, Tools: true, Pricing: ai.Pricing{Input: 0.3, Output: 1.2, CacheRead: 0.006}}`,
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s:\n got %s\nwant %s", k, got[k], w)
		}
	}
	for k := range got {
		if _, isWanted := want[k]; !isWanted {
			t.Errorf("%s is taken", k)
		}
	}
	wantSkipped := []string{"gpt-free`: no input price", "gpt-huge-output`: output limit", "gpt-tiers`: 2 price tiers"}
	if len(skipped) != len(wantSkipped) {
		t.Fatalf("skipped = %q, want %d", skipped, len(wantSkipped))
	}
	for i, s := range skipped {
		if !strings.Contains(s, wantSkipped[i]) {
			t.Errorf("skipped[%d] = %q, want it to contain %q", i, s, wantSkipped[i])
		}
	}
}

func TestCheckIntegrity(t *testing.T) {
	b := []byte("package")
	sum := sha512.Sum512(b)
	integrity := "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
	if err := checkIntegrity(b, integrity); err != nil {
		t.Errorf("matching integrity: %v", err)
	}
	if err := checkIntegrity([]byte("tampered"), integrity); err == nil {
		t.Error("a tampered package passes")
	}
	if err := checkIntegrity(b, "sha1-abc"); err == nil {
		t.Error("a sha1 integrity passes")
	}
}
