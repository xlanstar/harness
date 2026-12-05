package toolresult_test

import (
	"context"
	"strings"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/extension/toolresult"
)

// BenchmarkTruncator_Middleware wraps a tool whose output is within the
// default limits, and ones the limits cut by lines, by bytes, and inside a
// single line.
func BenchmarkTruncator_Middleware(b *testing.B) {
	line := strings.Repeat("x", 39) + "\n"
	for _, tc := range []struct {
		name     string
		output   string
		keepTail bool
	}{
		{name: "untruncated", output: strings.Repeat(line, 1000), keepTail: false},
		{name: "lines", output: strings.Repeat("x\n", 50_000), keepTail: false},
		{name: "bytes", output: strings.Repeat(line, 1900), keepTail: false},
		{name: "bytes/tail", output: strings.Repeat(line, 1900), keepTail: true},
		{name: "one_line", output: strings.Repeat("x", 200_000), keepTail: false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			result := agent.TextResult(tc.output)
			next := func(context.Context, agent.Call) agent.Result { return result }
			wrapped := toolresult.Truncator{KeepTail: tc.keepTail}.Middleware()(next)
			call := agent.Call{ID: "c1", Name: "big"}
			b.ReportAllocs()
			for b.Loop() {
				wrapped(b.Context(), call)
			}
		})
	}
}
