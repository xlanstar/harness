package read

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xlanstar/harness/ai"
)

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func numbered(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	return b.String()
}

func tail(s string) string {
	if len(s) > 300 {
		return "…" + s[len(s)-300:]
	}
	return s
}

func TestRead(t *testing.T) {
	dir := t.TempDir()
	read := run(local(dir))
	writeFile(t, dir, "small.txt", "a\nb\nc\n")
	writeFile(t, dir, "many.txt", numbered(MaxLines+10))
	writeFile(t, dir, "wide.txt", strings.Repeat(strings.Repeat("x", 1000)+"\n", 60))
	writeFile(t, dir, "huge-line.txt", strings.Repeat("y", MaxBytes+1)+"\n")
	writeFile(t, dir, "empty.txt", "")
	writeFile(t, dir, "bin", "ab\x00cd")
	writeFile(t, dir, "img.png", "\x89PNG\r\n\x1a\nrest")
	writeFile(t, dir, "invalid.txt", "a\xffb\nc\n")
	writeFile(t, dir, "no-newline.txt", "a\nb")

	tests := []struct {
		name string
		in   args
		want []string // substrings of the text
		err  string
	}{
		{name: "whole", in: args{Path: "small.txt"}, want: []string{"a\nb\nc"}},
		{name: "at prefix", in: args{Path: "@small.txt"}, want: []string{"a\nb\nc"}},
		{name: "offset", in: args{Path: "small.txt", Offset: 2}, want: []string{"b\nc"}},
		{
			name: "limit",
			in:   args{Path: "small.txt", Limit: 1},
			want: []string{"a\n\n[2 more lines in file. Use offset=2 to continue.]"},
		},
		{
			name: "line limit",
			in:   args{Path: "many.txt"},
			want: []string{"line 2000\n\n[Showing lines 1-2000 of 2010. Use offset=2001 to continue.]"},
		},
		{name: "next page", in: args{Path: "many.txt", Offset: 2001}, want: []string{"line 2001\n", "line 2010"}},
		{
			name: "byte limit",
			in:   args{Path: "wide.txt"},
			want: []string{"[Showing lines 1-51 of 60 (50.0KB limit). Use offset=52 to continue.]"},
		},
		{
			name: "huge line",
			in:   args{Path: "huge-line.txt"},
			want: []string{"[Line 1 is 50.0KB, larger than the 50.0KB limit. Use bash: sed -n '1p' huge-line.txt"},
		},
		{name: "empty", in: args{Path: "empty.txt"}, want: []string{"(empty file)"}},
		{
			name: "beyond end",
			in:   args{Path: "small.txt", Offset: 4},
			err:  "offset 4 is beyond the end of small.txt (3 lines total)",
		},
		{name: "negative", in: args{Path: "small.txt", Offset: -1}, err: "must not be negative"},
		{name: "binary", in: args{Path: "bin"}, err: "bin is a binary file"},
		{name: "missing", in: args{Path: "nope.txt"}, err: "no such file"},
		{name: "invalid utf8", in: args{Path: "invalid.txt"}, want: []string{"a\uFFFDb\nc"}},
		{name: "no final newline", in: args{Path: "no-newline.txt", Offset: 2}, want: []string{"b"}},
		{name: "directory", in: args{Path: "."}, err: "is not a regular file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := read(t.Context(), tt.in)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("err = %v, want %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range tt.want {
				if !strings.Contains(res.Text(), w) {
					t.Fatalf("text does not contain %q:\n%s", w, tail(res.Text()))
				}
			}
		})
	}

	res, err := read(t.Context(), args{Path: "img.png"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Content) != 2 || res.Content[1].Type != ai.PartImage || res.Content[1].MediaType != "image/png" {
		t.Fatalf("image result = %+v", res.Content)
	}
}
