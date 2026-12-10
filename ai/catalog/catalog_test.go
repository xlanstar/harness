package catalog_test

import (
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/catalog"
)

func TestLookup(t *testing.T) {
	// The values follow pi's data (internal/update); only what names the
	// model is fixed.
	info, ok := catalog.Lookup("anthropic", ai.ModelTypeChat, "claude-sonnet-4-6")
	if !ok || info.Provider != "anthropic" || info.ID != "claude-sonnet-4-6" || info.Type != ai.ModelTypeChat ||
		info.ContextWindow == 0 || info.Pricing.Input == 0 {
		t.Fatalf("Lookup = %+v, %v", info, ok)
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
	// pi once priced it as Opus 4.1, three times every other regional Opus
	// 4.6; the scheduled update must not bring that back unnoticed.
	au, _ := catalog.Lookup("bedrock", ai.ModelTypeChat, "au.anthropic.claude-opus-4-6-v1")
	eu, _ := catalog.Lookup("bedrock", ai.ModelTypeChat, "eu.anthropic.claude-opus-4-6-v1")
	if au.Pricing != eu.Pricing {
		t.Errorf("au.anthropic.claude-opus-4-6-v1 pricing = %+v, want the eu one, %+v", au.Pricing, eu.Pricing)
	}
}

func TestLookup_typeIsPartOfTheKey(t *testing.T) {
	chat, ok := catalog.Lookup("openai", ai.ModelTypeChat, "gpt-6-luna")
	if !ok || chat.Type != ai.ModelTypeChat || chat.Pricing.Output == 0 || !chat.Tools {
		t.Fatalf("chat = %+v, %v", chat, ok)
	}
	classifier, ok := catalog.Lookup("openai", ai.ModelTypeClassifier, "gpt-6-luna")
	if !ok || classifier.Type != ai.ModelTypeClassifier || classifier.ContextWindow == 0 ||
		classifier.Pricing.Input == 0 || classifier.Pricing.Output != 0 || classifier.Tools {
		t.Fatalf("classifier = %+v, %v", classifier, ok)
	}
	if _, ok := catalog.Lookup("openai", ai.ModelTypeImage, "gpt-6-luna"); ok {
		t.Error("gpt-6-luna is found as an image model")
	}
}

func TestLookup_returnsACopy(t *testing.T) {
	info, _ := catalog.Lookup("openai", ai.ModelTypeChat, "gpt-6-astra")
	if info.Pricing.LongContext == nil || info.Pricing.LongContextThreshold == 0 {
		t.Fatalf("pricing = %+v, want a long-context tier", info.Pricing)
	}
	want := info.Pricing.LongContext.Input
	info.Pricing.LongContext.Input = 0
	again, _ := catalog.Lookup("openai", ai.ModelTypeChat, "gpt-6-astra")
	if again.Pricing.LongContext.Input != want {
		t.Fatalf("long-context input = %v after changing a lookup, want %v", again.Pricing.LongContext.Input, want)
	}
}

// The provider defaults (ai/provider's Default…Model) that the sources
// price; GPT Image 1 has no data.
func TestLookup_defaults(t *testing.T) {
	for _, tc := range []struct {
		provider, id string
		typ          ai.ModelType
	}{
		{provider: "anthropic", id: "claude-sonnet-5-5", typ: ai.ModelTypeChat},
		{provider: "openrouter", id: "anthropic/claude-sonnet-5.5", typ: ai.ModelTypeChat},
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
