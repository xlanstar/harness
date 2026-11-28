package filestore_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/futurenestit/harness/session"
	"github.com/futurenestit/harness/session/filestore"
)

func step(id, parent string) session.Step {
	return session.Step{
		ID:       id,
		ParentID: parent,
		Kind:     session.KindCustom,
		Body:     json.RawMessage(`{}`),
		Time:     time.Unix(0, 0).UTC(),
	}
}

// TestTornLastLine checks a step appended after a crash cut the last line
// is not joined to it and lost on the next load.
func TestTornLastLine(t *testing.T) {
	for _, tail := range []struct {
		name         string
		text         string
		wantChildren int // of b; a complete x is kept
	}{
		{name: "torn", text: `{"id":"torn","parentId":"b","ki`, wantChildren: 1},
		{name: "complete without newline", text: mustJSON(t, step("x", "b")), wantChildren: 2},
	} {
		t.Run(tail.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			s := open(t, dir)
			for _, st := range []session.Step{step("a", ""), step("b", "a")} {
				if err := s.Append(ctx, st); err != nil {
					t.Fatal(err)
				}
			}
			closeStore(t, s)
			f, err := os.OpenFile(filepath.Join(dir, "steps.jsonl"), os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString(tail.text); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}

			s = open(t, dir)
			if err := s.Append(ctx, step("c", "b")); err != nil {
				t.Fatal(err)
			}
			closeStore(t, s)

			s = open(t, dir)
			defer closeStore(t, s)
			path, err := s.Path(ctx, "c")
			if err != nil || len(path) != 3 {
				t.Fatalf("Path(c) = %d steps, %v", len(path), err)
			}
			children, err := s.Children(ctx, "b")
			if err != nil {
				t.Fatal(err)
			}
			if len(children) != tail.wantChildren {
				t.Fatalf("children of b = %d, want %d", len(children), tail.wantChildren)
			}
		})
	}
}

func open(t *testing.T, dir string) *filestore.Store {
	t.Helper()
	s, err := filestore.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func closeStore(t testing.TB, s *filestore.Store) {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
