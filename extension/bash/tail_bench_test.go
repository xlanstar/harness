package bash

import (
	"strings"
	"testing"
)

// BenchmarkTail_text renders the view of a long output, as every progress
// snapshot does.
func BenchmarkTail_text(b *testing.B) {
	for _, tc := range []struct {
		name string
		line string
	}{
		{name: "short-lines", line: "ok\n"},
		{name: "build-log-lines", line: strings.Repeat("x", 79) + "\n"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			t := &tail{max: MaxBytes}
			_, _ = t.Write([]byte(strings.Repeat(tc.line, 4*MaxBytes/len(tc.line))))
			b.ReportAllocs()
			for b.Loop() {
				t.text("", window{bytes: MaxBytes, lines: MaxLines})
			}
		})
	}
}
