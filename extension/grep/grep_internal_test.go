package grep

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func numbered(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	return b.String()
}

func TestGrep(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("x", maxLineLength+10)
	writeFiles(t, dir, map[string]string{
		".gitignore":            "ignored.go\n",
		"a.go":                  "package a\n\nfunc Foo() {}\nfunc foo() {}\n",
		"b.txt":                 "Foo bar\r\nbaz\r\n",
		"ignored.go":            "Foo\n",
		"sub/c.go":              "x := a.Foo()\n",
		"node_modules/m.js":     "Foo\n",
		"bin.dat":               "Foo\x00\n",
		"many.txt":              numbered(20),
		"long.txt":              "Foo" + long + "\n",
		"special.txt":           "a.b(c)\naxb(c)\n",
		"no-newline.txt":        "last Foo",
		"invalid-utf8.txt":      "Foo \xff\n",
		"sub/deeper/nested.txt": "Foo\n",
	})

	tests := []struct {
		name string
		tool Tool
		in   args
		want string // the whole text
		err  string
	}{
		{name: "file", in: args{Pattern: "Foo", Path: "a.go"}, want: "a.go:3: func Foo() {}"},
		{
			name: "ignore case", in: args{Pattern: "foo", Path: "a.go", IgnoreCase: true},
			want: "a.go:3: func Foo() {}\na.go:4: func foo() {}",
		},
		{
			name: "regexp", in: args{Pattern: `^func \w+\(`, Path: "a.go"},
			want: "a.go:3: func Foo() {}\na.go:4: func foo() {}",
		},
		{name: "literal", in: args{Pattern: "a.b(c)", Literal: true, Path: "special.txt"}, want: "special.txt:1: a.b(c)"},
		{name: "glob", in: args{Pattern: "Foo", Glob: "*.go"}, want: "a.go:3: func Foo() {}\nsub/c.go:1: x := a.Foo()"},
		{name: "glob with path", in: args{Pattern: "Foo", Glob: "sub/**/*.txt"}, want: "sub/deeper/nested.txt:1: Foo"},
		{
			name: "directory", in: args{Pattern: "Foo", Path: "sub"},
			want: "sub/c.go:1: x := a.Foo()\nsub/deeper/nested.txt:1: Foo",
		},
		{
			name: "absolute path", in: args{Pattern: "Foo", Path: filepath.Join(dir, "sub", "c.go")},
			want: filepath.ToSlash(filepath.Join(dir, "sub", "c.go")) + ":1: x := a.Foo()",
		},
		{name: "crlf", in: args{Pattern: "bar$", Path: "b.txt"}, want: "b.txt:1: Foo bar"},
		{name: "no newline", in: args{Pattern: "Foo", Path: "no-newline.txt"}, want: "no-newline.txt:1: last Foo"},
		{name: "invalid utf-8", in: args{Pattern: "Foo", Path: "invalid-utf8.txt"}, want: "invalid-utf8.txt:1: Foo \uFFFD"},
		{name: "ignored path searched", in: args{Pattern: "Foo", Path: "node_modules"}, want: "node_modules/m.js:1: Foo"},
		{
			name: "context", in: args{Pattern: "line (5|7)$", Path: "many.txt", ContextLines: 1},
			want: "many.txt-4- line 4\nmany.txt:5: line 5\nmany.txt-6- line 6\nmany.txt:7: line 7\nmany.txt-8- line 8",
		},
		{
			name: "context before a match drops older lines",
			in:   args{Pattern: "line (10|16)$", Path: "many.txt", ContextLines: 2},
			want: "many.txt-8- line 8\nmany.txt-9- line 9\nmany.txt:10: line 10\nmany.txt-11- line 11\nmany.txt-12- line 12\n" +
				"many.txt-14- line 14\nmany.txt-15- line 15\nmany.txt:16: line 16\nmany.txt-17- line 17\nmany.txt-18- line 18",
		},
		{
			name: "limit", in: args{Pattern: "line", Path: "many.txt", Limit: 2},
			want: "many.txt:1: line 1\nmany.txt:2: line 2\n\n" +
				"[Reached limit=2; more lines match. Use limit=4 for more, or narrow the pattern, path or glob.]",
		},
		{
			name: "limit keeps the context of the last match",
			in:   args{Pattern: "line (2|4)$", Path: "many.txt", Limit: 1, ContextLines: 1},
			want: "many.txt-1- line 1\nmany.txt:2: line 2\nmany.txt-3- line 3\n\n" +
				"[Reached limit=1; more lines match. Use limit=2 for more, or narrow the pattern, path or glob.]",
		},
		{
			name: "default limit", tool: Tool{Limit: 1}, in: args{Pattern: "line", Path: "many.txt"},
			want: "many.txt:1: line 1\n\n" +
				"[Reached limit=1; more lines match. Use limit=2 for more, or narrow the pattern, path or glob.]",
		},
		{
			name: "max bytes", tool: Tool{MaxBytes: 40}, in: args{Pattern: "line", Path: "many.txt"},
			want: "many.txt:1: line 1\nmany.txt:2: line 2\n\n" +
				"[Reached the 40B output limit; more lines match. Narrow the pattern, path or glob, or use less context.]",
		},
		{
			name: "long line", in: args{Pattern: "Foo", Path: "long.txt"},
			want: "long.txt:1: Foo" + long[:maxLineLength-3] + "... [truncated]\n\n" +
				"[Some lines were cut at 500 characters; read the file to see them in full.]",
		},
		{name: "no match", in: args{Pattern: "nothing here"}, want: "No matches found"},
		{name: "binary file", in: args{Pattern: "Foo", Path: "bin.dat"}, err: "bin.dat is a binary file"},
		{name: "invalid pattern", in: args{Pattern: "("}, err: "set literal"},
		{name: "unclosed bracket in glob", in: args{Pattern: "Foo", Glob: "[a.go"}, want: "No matches found"},
		{name: "missing", in: args{Pattern: "x", Path: "nope"}, err: "no such file"},
		{name: "empty pattern", in: args{}, err: "pattern must not be empty"},
		{name: "negative context", in: args{Pattern: "x", ContextLines: -1}, err: "must not be negative"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := run(local{dir: dir, ignore: tt.tool.Ignore}, tt.tool)(t.Context(), tt.in)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("err = %v, want %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := res.Text(); got != tt.want {
				t.Fatalf("text:\n got %q\nwant %q", got, tt.want)
			}
		})
	}
}

// TestGrep_skips checks that a directory search skips ignored, binary and
// unlisted files, and that Data holds what the model sees.
func TestGrep_skips(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		".gitignore":        "ignored.go\n",
		"a.go":              "Foo\n",
		"ignored.go":        "Foo\n",
		"bin.dat":           "Foo\x00\n",
		"node_modules/m.js": "Foo\n",
		".git/HEAD":         "Foo\n",
	})
	res, err := run(local{dir: dir}, Tool{})(t.Context(), args{Pattern: "Foo"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text() != "a.go:1: Foo" {
		t.Fatalf("text = %q", res.Text())
	}
	if string(res.Data) != `{"lines":[{"path":"a.go","line":1,"text":"Foo"}],"truncated":false}` {
		t.Fatalf("data = %s", res.Data)
	}
	var out Output
	if err := json.Unmarshal(res.Data, &out); err != nil || len(out.Lines) != 1 {
		t.Fatalf("data = %s, %v", res.Data, err)
	}
}

func TestGrep_longLine(t *testing.T) {
	dir := t.TempDir()
	// Longer than the reader's buffer, with the match at the end.
	writeFiles(t, dir, map[string]string{"huge.txt": strings.Repeat("y", 200<<10) + "needle\nnext\n"})
	res, err := run(local{dir: dir}, Tool{})(t.Context(), args{Pattern: "needle", ContextLines: 1})
	if err != nil {
		t.Fatal(err)
	}
	want := "huge.txt:1: " + strings.Repeat("y", maxLineLength) + "... [truncated]\nhuge.txt-2- next"
	if !strings.HasPrefix(res.Text(), want) {
		t.Fatalf("text = %q", res.Text())
	}
}

func TestGrep_contextPerFile(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"a.txt": "a1\na2\na3\n", "b.txt": "match\n"})
	res, err := run(local{dir: dir}, Tool{})(t.Context(), args{Pattern: "match", ContextLines: 2})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text() != "b.txt:1: match" {
		t.Fatalf("text = %q", res.Text())
	}
}

func TestGrep_canceled(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"a.txt": "x\n"})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := run(local{dir: dir}, Tool{})(ctx, args{Pattern: "x"}); err == nil {
		t.Fatal("no error after cancel")
	}
}
