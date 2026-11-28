package session_test

import (
	"context"
	"fmt"
	"iter"
	"strings"
	"testing"

	"github.com/futurenestit/harness/ai"
	. "github.com/futurenestit/harness/ai/aitest"
	"github.com/futurenestit/harness/session"
	"github.com/futurenestit/harness/session/memstore"
	. "github.com/futurenestit/harness/session/sessiontest"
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
		msg = ai.Message{Role: ai.RoleAssistant, StopReason: ai.StopToolUse, Content: []ai.Part{
			{Type: ai.PartToolCall, ToolCall: new(Call(fmt.Sprint("c", m.requests), "echo", map[string]string{"text": m.payload}))},
		}}
	}
	msg.Usage = &usage
	return StreamMessage(ctx, msg)
}

// BenchmarkRun runs a turn of 20 tool iterations on top of histories of
// growing length. The kernel's own cost per iteration (µs/iteration)
// grows with the history, as State is rebuilt after each append; it stays
// far below a model call.
func BenchmarkRun(b *testing.B) {
	const iterations = 20
	payload := strings.Repeat("x", 1000)
	ctx := context.Background()
	for _, steps := range []int{100, 400, 1600} {
		seed := memstore.New()
		sess, err := session.Open(ctx, seed, "", model(&loopModel{calls: steps / 3, payload: payload}), tools(Echo("echo")),
			ext(func(b *session.Builder) error { b.SetMaxIterations(steps); return nil }))
		if err != nil {
			b.Fatal(err)
		}
		if err := sess.Do(ctx, send("u1", "go")); err != nil {
			b.Fatal(err)
		}
		if _, err := Drain(ctx, sess); err != nil {
			b.Fatal(err)
		}
		path := seed.Steps()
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
				sess, err := session.Open(ctx, st, "", model(&loopModel{calls: iterations, payload: payload}), tools(Echo("echo")))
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
