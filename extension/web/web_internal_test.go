package web

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestFetchDetailJSON(t *testing.T) {
	tests := []struct {
		name      string
		requested string
		page      Page
	}{
		{
			name:      "page",
			requested: "https://example.com/a",
			page:      Page{URL: "https://example.com/b", Title: "T", Text: "body"},
		},
		{name: "no title", requested: "https://example.com", page: Page{URL: "https://example.com/", Text: ""}},
		{
			name:      "escaped text",
			requested: "https://example.com/?q=<a>&b=\"c\"",
			page:      Page{URL: "u", Title: "<T> & \u2028", Text: "\"quoted\"\n\t\x00 h\u00e9llo \xff </script>"},
		},
		{name: "invalid requested url", requested: "\xff\xfe", page: Page{URL: "u"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pageJSON, err := json.Marshal(tt.page)
			if err != nil {
				t.Fatal(err)
			}
			got, err := fetchDetailJSON(tt.requested, pageJSON)
			if err != nil {
				t.Fatal(err)
			}
			expected, err := json.Marshal(fetchDetail{RequestedURL: tt.requested, Page: tt.page})
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(expected) {
				t.Errorf("got\n%s\nwant\n%s", got, expected)
			}
		})
	}
}

func TestReadPart(t *testing.T) {
	page := Page{URL: "https://example.com", Title: "T", Text: "first line\nsecond line\nthird"}
	tests := []struct {
		name     string
		offset   int
		maxBytes int
		expected string
	}{
		{
			name:     "whole page",
			maxBytes: 100,
			expected: "URL: https://example.com\nTitle: T\n\nfirst line\nsecond line\nthird",
		},
		{
			name:     "first part ends at a line break",
			maxBytes: 18,
			expected: "URL: https://example.com\nTitle: T\n\nfirst line\n\n\n" +
				"[bytes 0-11 of 28. Call web_fetch with offset 11 to read on, or with find to look for something.]",
		},
		{
			name:     "last part",
			offset:   11,
			maxBytes: 100,
			expected: "URL: https://example.com\nTitle: T\n\nsecond line\nthird\n\n[bytes 11-28 of 28: the end of the page.]",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := readPart(page, tt.offset, tt.maxBytes)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.expected {
				t.Errorf("got\n%q\nwant\n%q", got, tt.expected)
			}
		})
	}
	if _, err := readPart(page, 28, 100); err == nil {
		t.Error("an offset past the end is accepted")
	}
}

func FuzzReadPart(f *testing.F) {
	f.Add("héllo wörld\nagain", 3, 4)
	f.Add("世界世界世界", 1, 2)
	f.Fuzz(func(t *testing.T, text string, offset, maxBytes int) {
		if offset < 0 || maxBytes <= 0 || !utf8.ValidString(text) {
			t.Skip()
		}
		got, err := readPart(Page{Text: text}, offset, maxBytes)
		if err != nil {
			if offset == 0 || offset < len(text) {
				t.Fatalf("offset %d of %d bytes: %v", offset, len(text), err)
			}
			return
		}
		if !utf8.ValidString(got) {
			t.Fatalf("part %q is not valid UTF-8", got)
		}
	})
}

func TestFindPassages(t *testing.T) {
	text := strings.Repeat("x", 400) + "Needle one" + strings.Repeat("y", 1000) + "needle two, NEEDLE three"
	got := findPassages(Page{URL: "u", Text: text}, "needle", 1<<20)

	isFound := strings.Contains(got, "3 matches for \"needle\":") &&
		strings.Contains(got, "[offset 100]\n…"+strings.Repeat("x", 300)+"Needle one") &&
		strings.Count(got, "[offset ") == 2 // the third match is inside the second passage
	if !isFound {
		t.Errorf("got\n%s", got)
	}

	none := findPassages(Page{URL: "u", Text: text}, "absent", 1<<20)
	if !strings.Contains(none, `No match for "absent"`) {
		t.Errorf("no match: %s", none)
	}

	many := findPassages(Page{URL: "u", Text: strings.Repeat("ab ", 2000)}, "ab", 1<<20)
	if strings.Count(many, "[offset ") != maxFindPassages || !strings.Contains(many, "more not shown") {
		t.Errorf("many matches: %s", many)
	}
}

func TestIndexFold(t *testing.T) {
	tests := []struct {
		name     string
		s, sub   string
		from     int
		expected int
	}{
		{name: "case-insensitive", s: "Go GOPHER", sub: "gopher", expected: 3},
		{name: "after from", s: "aXbX", sub: "x", from: 2, expected: 3},
		{name: "unicode", s: "Ünïcode ÜNÏ", sub: "ünï", from: 1, expected: 10},
		{name: "absent", s: "abc", sub: "d", expected: -1},
		{name: "empty", s: "abc", sub: "", expected: -1},
		{name: "kelvin sign is not ascii k", s: "\u212Aelvin kelvin", sub: "KELVIN", expected: 9},
		{name: "ascii after invalid utf-8", s: "\xe3\x80Ab\xffab", sub: "ab", expected: 2},
		{name: "ascii at the end", s: "x\u00e9AB", sub: "ab", from: 1, expected: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := indexFold(tt.s, tt.sub, tt.from); got != tt.expected {
				t.Errorf("indexFold(%q, %q, %d) = %d, want %d", tt.s, tt.sub, tt.from, got, tt.expected)
			}
		})
	}
}

// FuzzIndexFoldASCII checks indexFoldASCII against the rune by rune search
// indexFold does for other queries.
func FuzzIndexFoldASCII(f *testing.F) {
	f.Add("Go GOPHER", "gopher", 0)
	f.Add("\u212Aelvin \u017Fome kelvin", "kelvin", 1)
	f.Add("\xe3\x80Ab\xffab", "ab", 0)
	f.Fuzz(func(t *testing.T, s, substr string, from int) {
		if substr == "" || !isASCII(substr) || from < 0 {
			t.Skip()
		}
		expected := -1
		for i := from; i+len(substr) <= len(s); {
			if strings.EqualFold(s[i:i+len(substr)], substr) {
				expected = i
				break
			}
			_, size := utf8.DecodeRuneInString(s[i:])
			i += size
		}
		if got := indexFoldASCII(s, substr, from); got != expected {
			t.Errorf("indexFoldASCII(%q, %q, %d) = %d, want %d", s, substr, from, got, expected)
		}
	})
}
