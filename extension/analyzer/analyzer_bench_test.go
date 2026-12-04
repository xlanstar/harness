package analyzer_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/analyzer"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

// BenchmarkAnalyzer_Middleware records the first call of a session whose
// instructions are 8 sections of 4 KiB: the Analyzer locates each section
// in the system messages of the request.
func BenchmarkAnalyzer_Middleware(b *testing.B) {
	rec := &analyzer.Recorder{}
	b.ReportAllocs()
	for b.Loop() {
		sess, err := session.Open(b.Context(), memstore.New(), "",
			ext(func(b *session.Builder) error {
				b.AddModel("main", Script(Reply("done")))
				for i := range 8 {
					b.AddSection(fmt.Sprintf("section%d", i), strings.Repeat(fmt.Sprintf("Rule %d of the house. ", i), 200))
				}
				return nil
			}),
			analyzer.Analyzer{Recorder: rec},
		)
		if err != nil {
			b.Fatal(err)
		}
		if err := sess.Do(b.Context(), session.Send{Msg: ai.UserText("go")}); err != nil {
			b.Fatal(err)
		}
		if _, err := Drain(b.Context(), sess); err != nil {
			b.Fatal(err)
		}
	}
}
