package limit

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	"github.com/xlanstar/harness/session/sessiontest"
)

type benchExtension func(b *session.Builder) error

func (f benchExtension) Install(b *session.Builder) error { return f(b) }

// longTurn returns the context of a hook after a turn of iterations
// batches of 4 calls each, and the last assistant message with calls.
func longTurn(b *testing.B, iterations int) (context.Context, ai.Message) {
	b.Helper()
	var responses []aitest.Response
	for i := range iterations {
		var calls []ai.ToolCall
		for j := range 4 {
			calls = append(calls, aitest.Call(fmt.Sprintf("c%d-%d", i, j), "echo", `{"text":"hi"}`))
		}
		responses = append(responses, aitest.Calls("", calls...))
	}
	responses = append(responses, aitest.Reply("done"))
	base := benchExtension(func(bd *session.Builder) error {
		bd.AddModel("m", aitest.Script(responses...))
		bd.AddTool(sessiontest.Echo("echo"))
		bd.SetMaxIterations(iterations + 1)
		return nil
	})
	sess, err := session.Open(b.Context(), memstore.New(), "", base)
	if err != nil {
		b.Fatal(err)
	}
	if err := sess.Do(b.Context(), session.Send{ID: "go", Msg: ai.UserText("go")}); err != nil {
		b.Fatal(err)
	}
	if _, err := sessiontest.Drain(b.Context(), sess); err != nil {
		b.Fatal(err)
	}
	ctx := sess.Context(b.Context())
	for _, msg := range slices.Backward(session.StateFrom(ctx).Messages) {
		if len(msg.ToolCalls()) > 0 {
			return ctx, msg
		}
	}
	b.Fatal("no assistant message with calls")
	return nil, ai.Message{}
}

// BenchmarkLimit_gate checks the last call of a batch whose other results
// are recorded, as the gate of a sequential tool does, and a nested call,
// which no assistant message has.
func BenchmarkLimit_gate(b *testing.B) {
	for _, iterations := range []int{10, 100} {
		ctx, msg := longTurn(b, iterations)
		calls := msg.ToolCalls()
		for _, tc := range []struct {
			name string
			id   string
		}{
			{name: "sequential", id: calls[len(calls)-1].ID},
			{name: "nested", id: "nested"},
		} {
			b.Run(fmt.Sprintf("iterations=%d/%s", iterations, tc.name), func(b *testing.B) {
				call := agent.Call{ID: tc.id, Name: "echo"}
				l := Limit{MaxModelCalls: 1000, MaxToolCalls: 1000, MaxTurnTokens: 1 << 30}
				b.ReportAllocs()
				for b.Loop() {
					if verdict := l.gate(ctx, call); verdict.Block != "" {
						b.Fatal(verdict.Block)
					}
				}
			})
		}
	}
}

// BenchmarkLimit_endIfReached checks the limits after an iteration whose
// results are recorded.
func BenchmarkLimit_endIfReached(b *testing.B) {
	for _, iterations := range []int{10, 100} {
		b.Run(fmt.Sprintf("iterations=%d", iterations), func(b *testing.B) {
			ctx, msg := longTurn(b, iterations)
			it := session.Iteration{Assistant: msg}
			l := Limit{MaxModelCalls: 1000, MaxToolCalls: 1000, MaxTurnTokens: 1 << 30}
			b.ReportAllocs()
			for b.Loop() {
				if cmds := l.endIfReached(ctx, it); len(cmds) > 0 {
					b.Fatal(cmds)
				}
			}
		})
	}
}
