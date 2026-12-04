package catalog_test

import (
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/catalog"
)

func TestLookup(t *testing.T) {
	info, ok := catalog.Lookup("anthropic", ai.ModelTypeChat, "claude-sonnet-4-6")
	want := ai.ModelInfo{
		Provider: "anthropic", ID: "claude-sonnet-4-6", ContextWindow: 1_000_000, MaxOutput: 128_000,
		Thinking: true, Images: true, Tools: true,
		Pricing: ai.Pricing{Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75, CacheWriteLong: 6},
	}
	if !ok || info != want {
		t.Fatalf("Lookup = %+v, %v; want %+v", info, ok, want)
	}

	if _, ok := catalog.Lookup("anthropic", ai.ModelTypeChat, "claude-unknown-9"); ok {
		t.Error("an unknown model is found")
	}
	if _, ok := catalog.Lookup("openrouter", ai.ModelTypeChat, "claude-sonnet-4-6"); ok {
		t.Error("a model is found under another provider")
	}
}

// TestLookup_corrections covers where the catalog departs from pi's data.
func TestLookup_corrections(t *testing.T) {
	// The adapters send no context-1m beta header, without which the API
	// stops Sonnet 4.5 at 200k.
	for _, id := range []string{"claude-sonnet-4-5", "claude-sonnet-4-5-20250929"} {
		if info, ok := catalog.Lookup("anthropic", ai.ModelTypeChat, id); !ok || info.ContextWindow != 200_000 {
			t.Errorf("%s: context window %d, %v; want 200000", id, info.ContextWindow, ok)
		}
	}
	// pi prices it as Opus 4.1 while every other Opus 4.6 costs a third.
	if info, ok := catalog.Lookup("bedrock", ai.ModelTypeChat, "au.anthropic.claude-opus-4-6-v1"); ok {
		t.Errorf("au.anthropic.claude-opus-4-6-v1 is listed with pricing %+v", info.Pricing)
	}
}

func TestLookup_typeIsPartOfTheKey(t *testing.T) {
	chat, ok := catalog.Lookup("openai", ai.ModelTypeChat, "gpt-6-luna")
	if !ok || chat.Type != ai.ModelTypeChat || chat.Pricing.Output != 0.5 || !chat.Tools {
		t.Fatalf("chat = %+v, %v", chat, ok)
	}
	classifier, ok := catalog.Lookup("openai", ai.ModelTypeClassifier, "gpt-6-luna")
	if !ok || classifier.Type != ai.ModelTypeClassifier || classifier.ContextWindow != 922_000 ||
		classifier.Pricing.Input != 0.1 || classifier.Pricing.Output != 0 || classifier.Tools {
		t.Fatalf("classifier = %+v, %v", classifier, ok)
	}
	if _, ok := catalog.Lookup("openai", ai.ModelTypeImage, "gpt-6-luna"); ok {
		t.Error("gpt-6-luna is found as an image model")
	}
}

func TestLookup_returnsACopy(t *testing.T) {
	info, _ := catalog.Lookup("openai", ai.ModelTypeChat, "gpt-6-astra")
	if info.Pricing.LongContext == nil || info.Pricing.LongContextThreshold != 272_000 {
		t.Fatalf("pricing = %+v, want a long-context tier above 272k", info.Pricing)
	}
	info.Pricing.LongContext.Input = 0
	again, _ := catalog.Lookup("openai", ai.ModelTypeChat, "gpt-6-astra")
	if again.Pricing.LongContext.Input != 20 {
		t.Fatalf("long-context input = %v after changing a lookup, want 20", again.Pricing.LongContext.Input)
	}
}

// The provider defaults (ai/provider's Default…Model) that the sources
// price; Claude Sonnet 5.5 and GPT Image 1 have no data.
func TestLookup_defaults(t *testing.T) {
	for _, tc := range []struct {
		provider, id string
		typ          ai.ModelType
	}{
		{provider: "openai", id: "gpt-6-astra", typ: ai.ModelTypeChat},
		{provider: "openai", id: "gpt-6-luna", typ: ai.ModelTypeClassifier},
		{provider: "bedrock", id: "global.anthropic.claude-sonnet-4-6", typ: ai.ModelTypeChat},
		{provider: "google", id: "gemini-3.1-pro-preview", typ: ai.ModelTypeChat},
	} {
		info, ok := catalog.Lookup(tc.provider, tc.typ, tc.id)
		if !ok || info.ContextWindow == 0 || info.Pricing.Input == 0 {
			t.Errorf("%s %s: %+v, %v", tc.provider, tc.id, info, ok)
		}
	}
}
