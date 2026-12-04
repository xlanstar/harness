package agent_test

import (
	"context"
	"iter"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
)

// BenchmarkLoop_Run runs one turn whose reply streams as many small text
// deltas, as providers send them: the per-chunk path of the loop.
func BenchmarkLoop_Run(b *testing.B) {
	const deltas = 500
	chunks := make([]ai.Chunk, 0, deltas+1)
	chunks = append(chunks, ai.Chunk{Index: 0, Type: ai.PartText, Text: "Hello"})
	for range deltas - 1 {
		chunks = append(chunks, ai.Chunk{Index: 0, Text: " word"})
	}
	chunks = append(chunks, ai.Chunk{StopReason: ai.StopEnd})
	model := func(context.Context, ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
		return func(yield func(ai.Chunk, error) bool) {
			for _, c := range chunks {
				if !yield(c, nil) {
					return
				}
			}
		}
	}
	exec, err := agent.NewExecutor(nil, nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	loop := agent.Loop{
		Exec:   exec,
		Hooks:  &hooks{model: model},
		Commit: func(context.Context, agent.Fact) (string, error) { return "s", nil },
		Emit:   func(agent.Event) {},
	}
	b.ReportAllocs()
	for b.Loop() {
		out, err := loop.Run(b.Context(), agent.Start{})
		if err != nil || out.Status != agent.StatusSettled {
			b.Fatalf("out = %+v, %v", out, err)
		}
	}
}
