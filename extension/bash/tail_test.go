package bash

import (
	"strings"
	"testing"
)

func TestTail(t *testing.T) {
	tests := []struct {
		name, in, body, shown string
		lines                 int
	}{
		{name: "empty"},
		{name: "small", in: "a\nb\n", body: "a\nb"},
		{name: "no final newline", in: "a\nb", body: "a\nb"},
		{name: "blank lines", in: "\n\n", body: "\n"},
		{name: "drops partial first line", in: "aaaa\nbb\ncc\n", body: "bb\ncc", shown: "lines 2-3 of 3"},
		{name: "line limit", in: "a\nb\nc\n", lines: 2, body: "b\nc", shown: "lines 2-3 of 3"},
		{name: "invalid utf-8", in: "a\xffb\n", body: "a\uFFFDb"},
		{
			name: "long last line", in: "x\n" + strings.Repeat("é", 10), body: strings.Repeat("é", 5),
			shown: "the last 10B of line 2",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := &tail{max: 10}
			for _, c := range []byte(tt.in) { // byte by byte exercises the compaction
				_, _ = w.Write([]byte{c})
			}
			lines := tt.lines
			if lines == 0 {
				lines = MaxLines
			}
			body, shown := w.text("", window{bytes: 10, lines: lines})
			if body != tt.body || shown != tt.shown {
				t.Fatalf("body = %q, shown = %q", body, shown)
			}
		})
	}
}

func TestTail_namesStream(t *testing.T) {
	w := &tail{max: 10}
	_, _ = w.Write([]byte("x\n" + strings.Repeat("y", 20)))
	if _, shown := w.text("stderr ", window{bytes: 10, lines: MaxLines}); shown != "the last 10B of stderr line 2" {
		t.Fatalf("shown = %q", shown)
	}
	if size := w.size(); size != (window{bytes: 22, lines: 2}) {
		t.Fatalf("size = %+v", size)
	}
}
