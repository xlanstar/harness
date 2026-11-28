package workdir_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/futurenestit/harness/extension/internal/workdir"
)

func TestResolve(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	dir := t.TempDir()
	abs := filepath.Join(dir, "x", "abs.txt")
	tests := []struct{ in, want string }{
		{"a/b.txt", filepath.Join(dir, "a", "b.txt")},
		{"@a/b.txt", filepath.Join(dir, "a", "b.txt")},
		{"../up.txt", filepath.Join(filepath.Dir(dir), "up.txt")},
		{abs, abs},
		{"~", home},
		{"~/n.txt", filepath.Join(home, "n.txt")},
		{".", dir},
	}
	for _, tt := range tests {
		got, err := workdir.Resolve(dir, tt.in)
		if err != nil || got != tt.want {
			t.Errorf("Resolve(%q) = %q, %v; want %q", tt.in, got, err, tt.want)
		}
	}
	cwd, _ := os.Getwd()
	if got, _ := workdir.Resolve("", "f"); got != filepath.Join(cwd, "f") {
		t.Errorf("empty dir: %q", got)
	}
}
