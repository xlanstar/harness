package filestore_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/filestore"
	"github.com/xlanstar/harness/session/sessiontest"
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
		name    string
		text    string
		wantIDs []string // a complete x is kept
	}{
		{name: "torn", text: `{"id":"torn","parentId":"b","ki`, wantIDs: []string{"a", "b", "c"}},
		{name: "complete without newline", text: mustJSON(t, step("x", "b")), wantIDs: []string{"a", "b", "x", "c"}},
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
			steps, err := s.Steps(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, st := range steps {
				ids = append(ids, st.ID)
			}
			if !slices.Equal(ids, tail.wantIDs) {
				t.Fatalf("steps = %q, want %q", ids, tail.wantIDs)
			}
		})
	}
}

func TestStore(t *testing.T) {
	sessiontest.CheckStore(t, func(t *testing.T) session.Store {
		s := open(t, t.TempDir())
		t.Cleanup(func() { closeStore(t, s) })
		return s
	})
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
