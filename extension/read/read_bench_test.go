package read

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// BenchmarkRead reads the first page of large files. Memory must stay at
// about the file size: splitting the whole file once cost 2.2 times a file
// of 100-byte lines and 18 times a file of empty lines.
func BenchmarkRead(b *testing.B) {
	dir := b.TempDir()
	files := []struct{ name, content string }{
		{"lines-20MB", strings.Repeat(strings.Repeat("x", 99)+"\n", 200_000)},
		{"empty-lines-10MB", strings.Repeat("\n", 10<<20)},
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f.name), []byte(f.content), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	read := run(local(dir))
	for _, tc := range []struct {
		name string
		in   args
	}{
		{"lines-20MB", args{Path: "lines-20MB"}},
		{"lines-20MB/last-page", args{Path: "lines-20MB", Offset: 199_000}},
		{"empty-lines-10MB", args{Path: "empty-lines-10MB"}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := read(b.Context(), tc.in); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
