//go:build unix

package read

import (
	"context"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestRead_fifo checks a FIFO is refused instead of blocking past ctx.
func TestRead_fifo(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := run(local(dir))(ctx, args{Path: "fifo"})
	if err == nil || !strings.Contains(err.Error(), "fifo is not a regular file") {
		t.Fatalf("err = %v, want not a regular file", err)
	}
}
