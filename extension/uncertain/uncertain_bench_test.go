package uncertain

import (
	"context"
	"fmt"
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

// batchStates runs a turn of iterations batches of 4 calls each, and
// returns the states of the last batch as its first call starts (nothing
// recorded yet) and once its results are recorded.
func batchStates(b *testing.B, iterations int) (starting, recorded session.State) {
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
	lastFirstCall := fmt.Sprintf("c%d-0", iterations-1)
	base := benchExtension(func(bd *session.Builder) error {
		bd.AddModel("m", aitest.Script(responses...))
		bd.AddTool(sessiontest.Echo("echo"))
		bd.SetMaxIterations(iterations + 1)
		bd.WrapTool(func(next agent.ToolFunc) agent.ToolFunc {
			return func(ctx context.Context, call agent.Call) agent.Result {
				if call.ID == lastFirstCall {
					starting = session.StateFrom(ctx)
				}
				return next(ctx, call)
			}
		})
		bd.AfterIteration(func(ctx context.Context, it session.Iteration) []session.Command {
			if len(it.Results) > 0 {
				recorded = session.StateFrom(ctx)
			}
			return nil
		})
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
	return starting, recorded
}

// BenchmarkHasRecordedUncertain checks the last batch of a turn, as the
// first call of every batch does.
func BenchmarkHasRecordedUncertain(b *testing.B) {
	for _, iterations := range []int{10, 100} {
		starting, recorded := batchStates(b, iterations)
		for _, tc := range []struct {
			name string
			st   session.State
		}{
			{name: "starting", st: starting},
			{name: "recorded", st: recorded},
		} {
			b.Run(fmt.Sprintf("iterations=%d/%s", iterations, tc.name), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if hasRecordedUncertain(tc.st) {
						b.Fatal("uncertain")
					}
				}
			})
		}
	}
}
