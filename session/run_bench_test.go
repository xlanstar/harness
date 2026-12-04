package session_test

import (
	"context"
	"fmt"
	"iter"
	"strings"
	"testing"

	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

// loopModel calls echo with payload for its first calls requests, then
// answers.
type loopModel struct {
	requests, calls int
	payload         string
}

func (m *loopModel) Info() ai.ModelInfo {
	return ai.ModelInfo{Provider: "fake", ID: "loop", ContextWindow: 1 << 30}
}

func (m *loopModel) Stream(ctx context.Context, _ ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	m.requests++
	usage := ai.Usage{Input: 1000, Output: 10}
	msg := ai.AssistantText("done")
	if m.requests <= m.calls {
		call := new(Call(fmt.Sprint("c", m.requests), "echo", map[string]string{"text": m.payload}))
		msg = ai.Message{Role: ai.RoleAssistant, StopReason: ai.StopToolUse, Content: []ai.Part{
			{Type: ai.PartToolCall, ToolCall: call},
		}}
	}
	msg.Usage = &usage
	return StreamMessage(ctx, msg)
}

// benchPayload is the text of each echo call in benchmark histories.
var benchPayload = strings.Repeat("x", 1000)

// toolLoopPath runs one turn of tool iterations, three steps each, until
// about steps steps are written, and returns them in write order.
func toolLoopPath(b *testing.B, steps int) []session.Step {
	b.Helper()
	ctx := context.Background()
	seed := memstore.New()
	sess, err := session.Open(
		ctx,
		seed,
		"",
		model(&loopModel{calls: steps / 3, payload: benchPayload}),
		tools(Echo("echo")),
		ext(func(b *session.Builder) error { b.SetMaxIterations(steps); return nil }),
	)
	if err != nil {
		b.Fatal(err)
	}
	if err := sess.Do(ctx, send("u1", "go")); err != nil {
		b.Fatal(err)
	}
	if _, err := Drain(ctx, sess); err != nil {
		b.Fatal(err)
	}
	return stepsOf(b, seed)
}

// BenchmarkRun runs a turn of 20 tool iterations on top of histories of
// growing length. The kernel's own cost per iteration (µs/iteration)
// grows with the history, as State is rebuilt after each append; it stays
// far below a model call.
func BenchmarkRun(b *testing.B) {
	const iterations = 20
	payload := benchPayload
	ctx := context.Background()
	for _, steps := range []int{100, 400, 1600} {
		path := toolLoopPath(b, steps)
		b.Run(fmt.Sprintf("steps=%d", len(path)), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				st := memstore.New()
				for _, s := range path {
					if err := st.Append(ctx, s); err != nil {
						b.Fatal(err)
					}
				}
				m := &loopModel{calls: iterations, payload: payload}
				sess, err := session.Open(ctx, st, "", model(m), tools(Echo("echo")))
				if err != nil {
					b.Fatal(err)
				}
				if err := sess.Do(ctx, send("u2", "more")); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				if _, err := Drain(ctx, sess); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Microseconds())/float64(b.N)/(iterations+1), "µs/iteration")
		})
	}
}
