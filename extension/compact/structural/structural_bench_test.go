package structural_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/extension/compact"
	"github.com/xlanstar/harness/extension/compact/structural"
)

// longSession is a coding session of n tool calls, one in every
// failEvery failing, with edits carrying a file's content as a write tool
// does.
func longSession(n, failEvery int) []ai.Message {
	content := strings.Repeat("func f() { return nil }\n", 200)
	msgs := []ai.Message{ai.UserText("Refactor the auth package and keep the tests green.")}
	for i := range n {
		id := fmt.Sprintf("c%d", i)
		path := fmt.Sprintf("pkg/file%d.go", i%40)
		var call ai.Message
		switch i % 3 {
		case 0:
			call = called(id, "read", map[string]string{"path": path})
		case 1:
			call = called(id, "write", map[string]string{"path": path, "content": content})
		default:
			call = called(id, "bash", map[string]string{"command": fmt.Sprintf("go test ./pkg/%d", i%40)})
		}
		isFailed := failEvery > 0 && i%failEvery == 0
		msgs = append(msgs, call, result(call, "done\n"+content[:200], isFailed))
		if i%10 == 0 {
			msgs = append(msgs, ai.AssistantText("Next I will look at "+path+"."), ai.UserText("Please keep going."))
		}
	}
	return msgs
}

// BenchmarkNew summarizes a long session with the Default sections, as a
// compaction does.
func BenchmarkNew(b *testing.B) {
	for _, tc := range []struct {
		name             string
		calls, failEvery int
	}{
		{name: "calls=300/failures=0", calls: 300, failEvery: 0},
		{name: "calls=300/failures=30", calls: 300, failEvery: 10},
		{name: "calls=1000/failures=100", calls: 1000, failEvery: 10},
	} {
		b.Run(tc.name, func(b *testing.B) {
			summarize := structural.New()
			req := compact.Request{Messages: longSession(tc.calls, tc.failEvery)}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := summarize(b.Context(), req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
