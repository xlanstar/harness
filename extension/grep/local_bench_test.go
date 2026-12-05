package grep

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sourceTree writes dirs×files files of lines lines each that read like Go
// source, with one "TODO" per file.
func sourceTree(b *testing.B, dirs, files, lines int) string {
	b.Helper()
	root := b.TempDir()
	for d := range dirs {
		dir := filepath.Join(root, fmt.Sprintf("pkg%02d", d))
		if err := os.MkdirAll(dir, 0o750); err != nil {
			b.Fatal(err)
		}
		for f := range files {
			var content strings.Builder
			for l := range lines {
				switch {
				case l == lines/2:
					content.WriteString("\t// TODO: handle the error of this call\n")
				case l%10 == 0:
					fmt.Fprintf(&content, "func handle%d(ctx context.Context, in args) (Result, error) {\n", l)
				default:
					fmt.Fprintf(&content, "\tif err := step%d(ctx, in.Value); err != nil {\n", l)
				}
			}
			name := filepath.Join(dir, fmt.Sprintf("file%03d.go", f))
			if err := os.WriteFile(name, []byte(content.String()), 0o600); err != nil {
				b.Fatal(err)
			}
		}
	}
	return root
}

func BenchmarkGrep(b *testing.B) {
	root := sourceTree(b, 10, 30, 300)
	env := local{dir: root}
	for _, tc := range []struct {
		name string
		q    Query
	}{
		{name: "regexp", q: Query{Pattern: `TODO: \w+`}},
		{name: "literal", q: Query{Pattern: "TODO", Literal: true}},
		{name: "ignore-case", q: Query{Pattern: "todo", IgnoreCase: true}},
		{name: "context", q: Query{Pattern: "TODO", ContextLines: 2}},
		{name: "many-matches", q: Query{Pattern: `handle\d+\(`}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				for _, err := range env.Grep(b.Context(), tc.q) {
					if err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
