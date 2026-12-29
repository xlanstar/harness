package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xlanstar/harness/ai"
)

func TestMerge(t *testing.T) {
	chat := func(id string, input float64) ai.ModelInfo {
		return ai.ModelInfo{Provider: "openai", ID: id, ContextWindow: 1, Pricing: ai.Pricing{Input: input}}
	}
	image := func(id string, input float64) ai.ModelInfo {
		m := chat(id, input)
		m.Type = ai.ModelTypeImage
		return m
	}
	oldTable, err := renderTable([]ai.ModelInfo{
		chat("same", 1), chat("repriced", 1), chat("dropped", 1), chat("still-served", 1),
		image("same", 1), image("repriced", 1), image("dropped", 1),
	})
	if err != nil {
		t.Fatal(err)
	}
	old, err := tableEntries(string(oldTable))
	if err != nil {
		t.Fatal(err)
	}
	fresh := []ai.ModelInfo{
		chat("same", 1), chat("repriced", 2), chat("new", 1), chat("relisted", 3),
		image("same", 1), image("repriced", 2),
		{Provider: "anthropic", ID: "z", Pricing: ai.Pricing{Input: 1}},
	}
	retained := []ai.ModelInfo{chat("still-served", 1), chat("relisted", 1)}

	entries, rep, err := merge(old, fresh, retained)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range entries {
		got = append(got, fmt.Sprintf("%s %s %v", m.Provider, m.ID, m.Pricing.Input))
	}
	want := "anthropic z 1, openai new 1, openai relisted 3, openai repriced 2, openai same 1, openai still-served 1, " +
		"openai repriced 2, openai same 1"
	if strings.Join(got, ", ") != want {
		t.Errorf("entries = %s\nwant %s", strings.Join(got, ", "), want)
	}
	wantReport := map[string][]key{
		"added":    {{"openai", "", "new"}, {"openai", "", "relisted"}, {"anthropic", "", "z"}},
		"changed":  {{"openai", "", "repriced"}, {"openai", ai.ModelTypeImage, "repriced"}},
		"removed":  {{"openai", "", "dropped"}, {"openai", ai.ModelTypeImage, "dropped"}},
		"retained": {{"openai", "", "still-served"}},
		"relisted": {{"openai", "", "relisted"}},
	}
	for name, keys := range map[string][]key{
		"added": rep.added, "changed": rep.changed, "removed": rep.removed,
		"retained": rep.retained, "relisted": rep.relisted,
	} {
		if fmt.Sprint(keys) != fmt.Sprint(wantReport[name]) {
			t.Errorf("%s = %v, want %v", name, keys, wantReport[name])
		}
	}

	if _, _, err := merge(nil, []ai.ModelInfo{{Provider: "elsewhere", ID: "x"}}, nil); err == nil {
		t.Error("an entry of an unknown provider is merged")
	}
}
