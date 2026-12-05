package workdir_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/xlanstar/harness/extension/internal/workdir"
)

func TestResolve(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	dir := t.TempDir()
	abs := filepath.Join(dir, "x", "abs.txt")
	tests := []struct{ in, want string }{
		{in: "a/b.txt", want: filepath.Join(dir, "a", "b.txt")},
		{in: "@a/b.txt", want: filepath.Join(dir, "a", "b.txt")},
		{in: "../up.txt", want: filepath.Join(filepath.Dir(dir), "up.txt")},
		{in: abs, want: abs},
		{in: "~", want: home},
		{in: "~/n.txt", want: filepath.Join(home, "n.txt")},
		{in: ".", want: dir},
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
