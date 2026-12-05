package bash

import (
	"bytes"
	"fmt"
	"sync"
	"unicode/utf8"

	"github.com/xlanstar/harness/extension/internal/size"
)

// tail keeps the end of a stream in bounded memory: at least the last max
// bytes.
type tail struct {
	mu                 sync.Mutex
	max                int
	buf                []byte
	total              int // bytes written
	newlines           int
	hasTrailingNewline bool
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
	t.hasTrailingNewline = p[len(p)-1] == '\n'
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
	if t.total > 0 && !t.hasTrailingNewline {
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
	var isPartial bool
	if len(kept) < t.total {
		// Do not start in the middle of a line, unless the last line alone
		// is too long.
		if i := bytes.IndexByte(bytes.TrimSuffix(kept, []byte{'\n'}), '\n'); i >= 0 {
			kept = kept[i+1:]
		} else {
			isPartial = true
			for len(kept) > 0 && !utf8.RuneStart(kept[0]) {
				kept = kept[1:]
			}
		}
	}
	// Cut in place and copied once: splitting into lines and joining them
	// copied the output four times for every progress snapshot.
	visible := bytes.TrimSuffix(kept, []byte{'\n'})
	lines := min(bytes.Count(visible, []byte{'\n'})+1, w.lines)
	visible = lastLines(visible, lines)
	if !utf8.Valid(visible) { // checked first: it is much faster than ToValidUTF8
		visible = bytes.ToValidUTF8(visible, []byte("\uFFFD"))
	}
	body = string(visible)
	switch {
	case len(kept) == t.total && lines == totalLines:
		return body, ""
	case isPartial:
		return body, fmt.Sprintf("the last %s of %sline %d", size.Format(len(kept)), name, totalLines)
	}
	return body, fmt.Sprintf("%slines %d-%d of %d", name, totalLines-lines+1, totalLines, totalLines)
}

// lastLines returns the last n lines of text, which has at least n.
func lastLines(text []byte, n int) []byte {
	if n <= 0 {
		return nil
	}
	start := len(text)
	for range n {
		i := bytes.LastIndexByte(text[:start], '\n')
		if i < 0 {
			return text
		}
		start = i
	}
	return text[start+1:]
}
