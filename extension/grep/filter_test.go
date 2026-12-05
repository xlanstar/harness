package grep

import (
	"regexp"
	"strings"
	"testing"
)

func TestNewLiteralFilter(t *testing.T) {
	tests := []struct {
		name, pattern string
		literal       string // "" when there is no filter
		isFolded      bool
	}{
		{name: "literal", pattern: "TODO", literal: "TODO"},
		{name: "prefix", pattern: `func (\w+)Handler`, literal: "Handler"},
		{name: "repeated", pattern: `(abc){2}`, literal: "abc"},
		{name: "plus", pattern: `x+`, literal: "x"},
		{name: "folded", pattern: "(?i)TODO", literal: "todo", isFolded: true},
		{name: "folded with punctuation", pattern: `(?i)to-do: \w+`, literal: "to-do: ", isFolded: true},
		{name: "kelvin sign left out", pattern: "(?i)keys", literal: "ey", isFolded: true},
		{name: "replacement character left out", pattern: "ab\uFFFDc", literal: "ab"},
		{name: "non-ascii kept when case matters", pattern: "café", literal: "café"},
		{name: "non-ascii left out when folded", pattern: "(?i)é", literal: ""},
		{name: "alternation", pattern: "(?i)TODO|fixme", literal: ""},
		{name: "optional", pattern: "(abc)?", literal: ""},
		{name: "class", pattern: `[a-z]+`, literal: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newLiteralFilter(tt.pattern)
			if tt.literal == "" {
				if f != nil {
					t.Fatalf("filter on %q", f.literal)
				}
				return
			}
			if f == nil || string(f.literal) != tt.literal || f.isFolded != tt.isFolded {
				t.Fatalf("filter = %+v", f)
			}
		})
	}
}

func FuzzLiteralFilter(f *testing.F) {
	for _, seed := range []struct{ pattern, line string }{
		{pattern: "TODO", line: "// TODO: fix"},
		{pattern: "(?i)todo", line: "// ToDo: fix"},
		{pattern: "(?i)keys", line: "\u212AEYS"},
		{pattern: "(?i)ss", line: "\u017F\u017F"},
		{pattern: "a\uFFFDb", line: "a\xffb"},
		{pattern: "(?i)a\uFFFDb", line: "A\xffB"},
		{pattern: `(?i)err\w+ != nil`, line: "ERRor != NIL"},
		{pattern: "(?i)x", line: strings.Repeat("X", maxFilteredLine+1)},
	} {
		f.Add(seed.pattern, seed.line)
	}
	f.Fuzz(func(t *testing.T, pattern, line string) {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return
		}
		filter := newLiteralFilter(pattern)
		if filter != nil && re.MatchString(line) && !filter.mayMatch([]byte(line)) {
			t.Fatalf("%q matches %q, but the filter on %q rejects it", pattern, line, filter.literal)
		}
	})
}
