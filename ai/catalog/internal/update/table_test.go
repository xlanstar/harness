package main

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/catalog"
)

// TestTableEntries_committedTable checks that every entry of the committed
// table is found, and that the table is what the generator writes for its
// own models: a hand edit would be lost at the next update.
func TestTableEntries_committedTable(t *testing.T) {
	code, err := os.ReadFile("../../models.go")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := tableEntries(string(code))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("no entries")
	}
	models := make([]ai.ModelInfo, 0, len(entries))
	for _, e := range entries {
		m, isKnown := catalog.Lookup(e.key.provider, e.key.typ, e.key.id)
		if !isKnown {
			t.Fatalf("%v is not in the catalog", e.key)
		}
		if want := entryLiteral(m); e.literal != want {
			t.Errorf("%v:\n got %s\nwant %s", e.key, e.literal, want)
		}
		models = append(models, m)
	}
	rendered, err := renderTable(models)
	if err != nil {
		t.Fatal(err)
	}
	if string(rendered) != string(code) {
		t.Error("models.go is not what internal/update writes; run go generate in ai/catalog")
	}
}

func TestTableEntries(t *testing.T) {
	const chat = `{Provider: "openai", ID: "a", Pricing: ai.Pricing{Input: 1}}`
	const image = `{Provider: "openai", ID: "a", Type: ai.ModelTypeImage, Pricing: ai.Pricing{Input: 1}}`
	for _, tt := range []struct {
		name, code string
		want       []tableEntry
		wantErr    string
	}{
		{
			name: "entries", code: tableOpening + "\n\t// OpenAI.\n\t" + chat + ",\n\n\t" + image + ",\n}\n",
			want: []tableEntry{{key{"openai", ai.ModelTypeChat, "a"}, chat}, {key{"openai", ai.ModelTypeImage, "a"}, image}},
		},
		{name: "empty table", code: tableOpening + "\n}\n"},
		{name: "no table", code: "package catalog\n", wantErr: "no models variable"},
		{name: "truncated", code: tableOpening + "\n\t" + chat + ",\n", wantErr: "does not end"},
		{name: "entry over several lines", code: tableOpening + "\n\t{\n\t\tID: \"a\",\n\t},\n}\n", wantErr: "not an entry"},
		{
			name:    "unknown type",
			code:    tableOpening + "\n\t{Provider: \"openai\", ID: \"a\", Type: ai.ModelTypeVideo, Tools: true},\n}\n",
			wantErr: "unknown model type ModelTypeVideo",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tableEntries(tt.code)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("entries = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGroupDigits(t *testing.T) {
	for n, want := range map[int]string{0: "0", 4096: "4096", 16_384: "16_384", 1_048_576: "1_048_576"} {
		if got := groupDigits(n); got != want {
			t.Errorf("groupDigits(%d) = %s, want %s", n, got, want)
		}
	}
}
