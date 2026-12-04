package claude

import (
	"testing"

	"github.com/xlanstar/harness/ai"
)

func BenchmarkThinkingFor(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		_ = ThinkingFor("us.anthropic.claude-sonnet-4-6-v1", ai.ThinkingHigh, false)
	}
}

// mapToolID calls ToolID as the adapters do, through transcript.Options: a
// direct call could be inlined, which none of theirs is.
var mapToolID = ToolID

func BenchmarkToolID(b *testing.B) {
	for _, id := range []string{"toolu_01A09q90qw90lq917835lq9", "functions.bash:0"} {
		b.Run(id, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = mapToolID(id)
			}
		})
	}
}
