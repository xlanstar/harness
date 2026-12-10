package main

import (
	"strings"
	"testing"

	"github.com/xlanstar/harness/ai"
)

func TestMerge(t *testing.T) {
	chat := func(id string, input float64) ai.ModelInfo {
		return ai.ModelInfo{Provider: "openai", ID: id, ContextWindow: 1, Pricing: ai.Pricing{Input: input}}
	}
	old := []ai.ModelInfo{chat("same", 1), chat("repriced", 1), chat("dropped", 1)}
	fresh := []ai.ModelInfo{chat("same", 1), chat("repriced", 2), chat("new", 1), {Provider: "anthropic", ID: "z", Pricing: ai.Pricing{Input: 1}}}

	entries, rep, err := merge(old, fresh)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range entries {
		ids = append(ids, m.Provider+" "+m.ID)
	}
	if got, want := strings.Join(ids, ", "), "anthropic z, openai dropped, openai new, openai repriced, openai same"; got != want {
		t.Errorf("entries = %s, want %s", got, want)
	}
	if len(rep.added) != 2 || len(rep.changed) != 1 || len(rep.kept) != 1 || rep.kept[0].id != "dropped" {
		t.Errorf("report = %+v", rep)
	}

	if _, _, err := merge([]ai.ModelInfo{{Provider: "elsewhere", ID: "x"}}, nil); err == nil {
		t.Error("an entry of an unknown provider is merged")
	}
}
