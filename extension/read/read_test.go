package read_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/read"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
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
		if ev.Kind == agent.EventToolDone {
			got[ev.CallID] = ev.Result
		}
	}
	return got, m.Requests()[0].Tools
}

func TestTool(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\ntwo\nthree\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, tools := results(t, read.Tool{Dir: dir},
		Call("1", "read", `{"path":"a.txt","offset":2,"limit":1}`),
		Call("2", "read", `{"path":"a.txt","extra":true}`))
	if len(tools) != 1 || tools[0].Name != "read" {
		t.Fatalf("tools = %+v", tools)
	}
	if r := got["1"]; r.IsError || r.Text() != "two\n\n[1 more lines in file. Use offset=3 to continue.]" {
		t.Fatalf("read = %q", r.Text())
	}
	if r := got["2"]; !r.IsError { // the schema rejects unknown arguments
		t.Fatalf("extra argument accepted: %q", r.Text())
	}
}
