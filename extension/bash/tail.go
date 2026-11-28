package bash

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/futurenestit/harness/extension/internal/size"
)

// tail keeps the end of a stream in bounded memory: at least the last max
// bytes.
type tail struct {
	mu            sync.Mutex
	max           int
	buf           []byte
	total         int // bytes written
	newlines      int
	endsInNewline bool
}

// window bounds the end of a stream that is shown.
type window struct{ bytes, lines int }

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(p) == 0 {
		return 0, nil
	}
	t.total += len(p)
	t.newlines += bytes.Count(p, []byte{'\n'})
	t.endsInNewline = p[len(p)-1] == '\n'
	t.buf = append(t.buf, p...)
	if len(t.buf) > 2*t.max { // amortized: drop the head once it doubles
		t.buf = t.buf[:copy(t.buf, t.buf[len(t.buf)-t.max:])]
	}
	return len(p), nil
}

func (t *tail) size() window {
	t.mu.Lock()
	defer t.mu.Unlock()
	return window{bytes: t.total, lines: t.totalLines()}
}

func (t *tail) totalLines() int {
	if t.total > 0 && !t.endsInNewline {
		return t.newlines + 1
	}
	return t.newlines
}

// text returns the end of the output within w (w.bytes at most t.max) and,
// when output was dropped, which part is shown, naming the stream with
// name ("" or "stdout ").
func (t *tail) text(name string, w window) (body, shown string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.total == 0 {
		return "", ""
	}
	totalLines := t.totalLines()
	kept := t.buf
	if len(kept) > w.bytes {
		kept = kept[len(kept)-w.bytes:]
	}
	partial := false
	if len(kept) < t.total {
		// Do not start in the middle of a line, unless the last line alone
		// is too long.
		if i := bytes.IndexByte(bytes.TrimSuffix(kept, []byte{'\n'}), '\n'); i >= 0 {
			kept = kept[i+1:]
		} else {
			partial = true
			for len(kept) > 0 && !utf8.RuneStart(kept[0]) {
				kept = kept[1:]
			}
		}
	}
	lines := strings.Split(strings.TrimSuffix(string(kept), "\n"), "\n")
	if len(lines) > w.lines {
		lines = lines[len(lines)-w.lines:]
	}
	body = strings.ToValidUTF8(strings.Join(lines, "\n"), "\uFFFD")
	switch {
	case len(kept) == t.total && len(lines) == totalLines:
		return body, ""
	case partial:
		return body, fmt.Sprintf("the last %s of %sline %d", size.Format(len(kept)), name, totalLines)
	}
	return body, fmt.Sprintf("%slines %d-%d of %d", name, totalLines-len(lines)+1, totalLines, totalLines)
}
