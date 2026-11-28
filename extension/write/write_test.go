package write_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/futurenestit/harness/agent"
	"github.com/futurenestit/harness/ai"
	. "github.com/futurenestit/harness/ai/aitest"
	"github.com/futurenestit/harness/extension/write"
	"github.com/futurenestit/harness/session"
	"github.com/futurenestit/harness/session/memstore"
	. "github.com/futurenestit/harness/session/sessiontest"
)

type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

// results runs one turn in which the model makes calls, and returns the
// tool results by call ID along with the tools offered to the model.
func results(t *testing.T, e session.Extension, calls ...ai.ToolCall) (map[string]*agent.Result, []ai.ToolDecl) {
	t.Helper()
	m := Script(Calls("", calls...), Reply("done"))
	ctx := context.Background()
	sess, err := session.Open(ctx, memstore.New(), "",
		ext(func(b *session.Builder) error { b.AddModel("m", m); return nil }), e)
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Do(ctx, session.Send{ID: "u", Msg: ai.UserText("go")}); err != nil {
		t.Fatal(err)
	}
	evs, err := Drain(ctx, sess)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]*agent.Result{}
	for _, ev := range evs {
		if ev.Kind == agent.ToolDone {
			got[ev.CallID] = ev.Result
		}
	}
	return got, m.Requests()[0].Tools
}

func TestTool(t *testing.T) {
	dir := t.TempDir()
	got, tools := results(t, write.Tool{Dir: dir}, Call("1", "write", `{"path":"new/a.txt","content":"hi\n"}`))
	if len(tools) != 1 || tools[0].Name != "write" {
		t.Fatalf("tools = %+v", tools)
	}
	if r := got["1"]; r.IsError || r.Text() != "Successfully wrote 3 bytes to new/a.txt" {
		t.Fatalf("write = %q", r.Text())
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "new", "a.txt")); string(b) != "hi\n" {
		t.Fatalf("file = %q", b)
	}
}
