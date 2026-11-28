package write

import (
	"os"
	"path/filepath"
	"testing"
)

func readBack(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestWrite(t *testing.T) {
	dir := t.TempDir()
	write := run(local(dir))
	out, err := write(t.Context(), args{Path: "a/b/c.txt", Content: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if out != "Successfully wrote 5 bytes to a/b/c.txt" || readBack(t, dir, "a/b/c.txt") != "hello" {
		t.Fatalf("out = %q", out)
	}
	if _, err := write(t.Context(), args{Path: "a/b/c.txt", Content: "bye"}); err != nil {
		t.Fatal(err)
	}
	if got := readBack(t, dir, "a/b/c.txt"); got != "bye" {
		t.Fatalf("overwrite = %q", got)
	}
}
