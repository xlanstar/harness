package main

import (
	"os"
	"testing"
)

// TestRenderTable_roundTrip checks that the committed table is what the
// generator writes for its own entries: a hand edit would be lost at the
// next update, and a field the parser drops would be lost with it.
func TestRenderTable_roundTrip(t *testing.T) {
	code, err := os.ReadFile("../../models.go")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := parseTable(code)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("no entries")
	}
	rendered, err := renderTable(entries)
	if err != nil {
		t.Fatal(err)
	}
	if string(rendered) != string(code) {
		t.Error("models.go is not what internal/update writes; run go generate in ai/catalog")
	}
}

func TestGroupDigits(t *testing.T) {
	for n, want := range map[int]string{0: "0", 4096: "4096", 16_384: "16_384", 1_048_576: "1_048_576"} {
		if got := groupDigits(n); got != want {
			t.Errorf("groupDigits(%d) = %s, want %s", n, got, want)
		}
	}
}
