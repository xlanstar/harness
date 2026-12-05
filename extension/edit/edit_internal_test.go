package edit

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readBack(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func numbered(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	return b.String()
}

func TestEdit(t *testing.T) {
	tests := []struct {
		name, file string
		edits      []replacement
		want       string // file afterwards
		err        string
	}{
		{
			name: "single", file: "a\nb\nc\n",
			edits: []replacement{{OldText: "b", NewText: "B"}}, want: "a\nB\nc\n",
		},
		{
			name: "matched against the original", file: "one two three\n",
			edits: []replacement{{OldText: "three", NewText: "3"}, {OldText: "one", NewText: "1"}}, want: "1 two 3\n",
		},
		{
			name: "same line, disjoint", file: "x = f(a, b)\n",
			edits: []replacement{{OldText: "f(", NewText: "g("}, {OldText: "b)", NewText: "c)"}}, want: "x = g(a, c)\n",
		},
		{
			name: "delete lines", file: "a\nb\nc\n",
			edits: []replacement{{OldText: "b\n", NewText: ""}}, want: "a\nc\n",
		},
		{
			name: "crlf and bom kept", file: "\uFEFFa\r\nb\r\nc\r\n",
			edits: []replacement{{OldText: "a\nb", NewText: "x\ny"}}, want: "\uFEFFx\r\ny\r\nc\r\n",
		},
		{
			name: "fuzzy keeps other lines", file: "keep \u201cthis\u201d  \nsay \u201chi\u201d   \nend\u00a0\n",
			edits: []replacement{{OldText: `say "hi"`, NewText: `say "bye"`}},
			want:  "keep \u201cthis\u201d  \nsay \"bye\"\nend\u00a0\n",
		},
		{
			name: "no newline at end", file: "a\nb",
			edits: []replacement{{OldText: "b", NewText: "c"}}, want: "a\nc",
		},
		{name: "not found", file: "a\n", edits: []replacement{{OldText: "z", NewText: "y"}}, err: "could not find the text"},
		{
			name: "duplicate", file: "a a\n",
			edits: []replacement{{OldText: "a", NewText: "b"}}, err: "found 2 occurrences of the text",
		},
		{
			name: "overlap", file: "abc\n",
			edits: []replacement{{OldText: "ab", NewText: "x"}, {OldText: "bc", NewText: "y"}},
			err:   "edits[0] and edits[1] overlap",
		},
		{
			name: "empty old text", file: "a\n",
			edits: []replacement{{OldText: "", NewText: "b"}}, err: "oldText must not be empty",
		},
		{name: "whitespace old text", file: "a\n", edits: []replacement{{OldText: "  ", NewText: "b"}}, err: "could not find"},
		{name: "no change", file: "a\n", edits: []replacement{{OldText: "a", NewText: "a"}}, err: "no changes made"},
		{name: "no edits", file: "a\n", err: "at least one replacement"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, dir, "f", tt.file)
			_, err := run(local(dir))(t.Context(), args{Path: "f", Edits: tt.edits})
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("err = %v, want %q", err, tt.err)
				}
				if got := readBack(t, dir, "f"); got != tt.file {
					t.Fatalf("file changed on error: %q", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := readBack(t, dir, "f"); got != tt.want {
				t.Fatalf("file = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestEdit_diff(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "f", numbered(20))
	res, err := run(local(dir))(t.Context(), args{Path: "f", Edits: []replacement{
		{OldText: "line 2\n", NewText: "line two\nline 2.5\n"},
		{OldText: "line 18\n", NewText: ""},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var d Detail
	if err := json.Unmarshal(res.Detail, &d); err != nil {
		t.Fatal(err)
	}
	want := `--- f
+++ f
@@ -1,5 +1,6 @@
 line 1
-line 2
+line two
+line 2.5
 line 3
 line 4
 line 5
@@ -15,6 +16,5 @@
 line 15
 line 16
 line 17
-line 18
 line 19
 line 20
`
	if d.Diff != want || d.FirstChangedLine != 2 {
		t.Fatalf("first = %d, diff =\n%s", d.FirstChangedLine, d.Diff)
	}
}
