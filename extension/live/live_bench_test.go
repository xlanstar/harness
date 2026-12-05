package live_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/extension/live"
)

// BenchmarkBridge_observe streams a reply of 2 KiB of text deltas through
// a Bridge, as a model does token by token; the timer never fires, so the
// deltas coalesce until MaxBytes of text waits.
func BenchmarkBridge_observe(b *testing.B) {
	for _, deltaBytes := range []int{4, 32} {
		b.Run(fmt.Sprintf("delta=%dB", deltaBytes), func(b *testing.B) {
			var published int
			bridge := &live.Bridge{Publish: func(agent.Event) bool { published++; return true }}
			never := func(time.Duration, func()) func() bool { return func() bool { return true } }
			observe := live.Observer(bridge, never)
			delta := agent.Event{Kind: agent.EventTextDelta, Text: strings.Repeat("x", deltaBytes)}
			done := agent.Event{Kind: agent.EventDone}
			deltas := live.DefaultMaxBytes / deltaBytes
			b.ReportAllocs()
			for b.Loop() {
				for range deltas {
					observe(b.Context(), delta)
				}
				observe(b.Context(), done)
			}
		})
	}
}
