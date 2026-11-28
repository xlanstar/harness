package codemode_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/futurenestit/harness/agent"
	"github.com/futurenestit/harness/ai"
	. "github.com/futurenestit/harness/ai/aitest"
	"github.com/futurenestit/harness/extension/codemode"
	"github.com/futurenestit/harness/session"
	"github.com/futurenestit/harness/session/memstore"
	. "github.com/futurenestit/harness/session/sessiontest"
)

// BenchmarkScriptCalls runs a script issuing 1000 nested calls at once, of
// ReadOnly tools (run together) and of tools that are not (run alone). It
// measures the nested call path: validation, gates, locking and settling.
func BenchmarkScriptCalls(b *testing.B) {
	const calls = 1000
	for _, readOnly := range []bool{true, false} {
		b.Run(fmt.Sprintf("readOnly=%t", readOnly), func(b *testing.B) {
			echo := Echo("echo")
			echo.ToolSpec.Annotations = agent.Annotations{ReadOnly: readOnly}
			script := fmt.Sprintf(`const all = [];
for (let i = 0; i < %d; i++) all.push(tools.echo({text: "x"}));
await Promise.all(all); return "done";`, calls)
			b.ReportAllocs()
			for b.Loop() {
				sess, err := session.Open(b.Context(), memstore.New(), "", ext(func(b *session.Builder) error {
					b.AddModel("m", Script(Calls("", code("c1", script)), Reply("done")))
					b.AddTool(echo)
					b.ToolGate(func(_ context.Context, _ agent.Call) agent.Verdict { return agent.Allow() })
					return nil
				}), codemode.Tool{})
				if err != nil {
					b.Fatal(err)
				}
				if err := sess.Do(b.Context(), session.Send{ID: "u", Msg: ai.UserText("go")}); err != nil {
					b.Fatal(err)
				}
				if _, err := Drain(b.Context(), sess); err != nil {
					b.Fatal(err)
				}
				for _, m := range sess.State().Messages {
					if m.ToolName == codemode.ToolName && !strings.HasSuffix(m.Text(), "\ndone") {
						b.Fatalf("result = %q", m.Text())
					}
				}
			}
		})
	}
}
