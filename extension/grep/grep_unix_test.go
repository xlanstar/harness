//go:build unix

package grep

import (
	"context"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestGrepFIFO checks a FIFO is refused when named and skipped in a
// directory, instead of blocking past ctx.
func TestGrepFIFO(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	grep := run(local{dir: dir}, Tool{})
	if _, err := grep(ctx, args{Pattern: "x", Path: "fifo"}); err == nil || !strings.Contains(err.Error(), "fifo is not a regular file") {
		t.Fatalf("err = %v, want not a regular file", err)
	}
	if res, err := grep(ctx, args{Pattern: "x"}); err != nil || res.Text() != "No matches found" {
		t.Fatalf("directory = %q, %v", res.Text(), err)
	}
}
