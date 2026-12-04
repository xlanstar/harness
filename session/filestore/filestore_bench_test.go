package filestore_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/xlanstar/harness/session/filestore"
)

// BenchmarkOpen loads a file of steps, as every Open of a session does.
func BenchmarkOpen(b *testing.B) {
	for _, steps := range []int{1_000, 10_000} {
		b.Run(fmt.Sprintf("steps=%d", steps), func(b *testing.B) {
			// Written directly: appending would fsync every step.
			dir := b.TempDir()
			var file bytes.Buffer
			var parent string
			for i := range steps {
				id := fmt.Sprint("s", i)
				line, err := json.Marshal(step(id, parent))
				if err != nil {
					b.Fatal(err)
				}
				file.Write(append(line, '\n'))
				parent = id
			}
			if err := os.WriteFile(filepath.Join(dir, "steps.jsonl"), file.Bytes(), 0o600); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				s, err := filestore.Open(dir)
				if err != nil {
					b.Fatal(err)
				}
				if err := s.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkAppend appends a chain of steps. Each Append is one write and
// one fsync (F_FULLFSYNC on darwin, about 4.5 ms), paid twice per tool call
// of a batch.
func BenchmarkAppend(b *testing.B) {
	s, err := filestore.Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	defer closeStore(b, s)
	var parent string
	var i int
	b.ReportAllocs()
	for b.Loop() {
		id := fmt.Sprint("s", i)
		if err := s.Append(b.Context(), step(id, parent)); err != nil {
			b.Fatal(err)
		}
		parent = id
		i++
	}
}
