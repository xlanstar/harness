package edit_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/futurenestit/harness/agent"
	"github.com/futurenestit/harness/ai"
	. "github.com/futurenestit/harness/ai/aitest"
	"github.com/futurenestit/harness/extension/edit"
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
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello world\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, tools := results(t, edit.Tool{Dir: dir},
		Call("1", "edit", `{"path":"a.txt","edits":[{"oldText":"world","newText":"there"}]}`))
	if len(tools) != 1 || tools[0].Name != "edit" {
		t.Fatalf("tools = %+v", tools)
	}
	r := got["1"]
	if r.IsError || r.Text() != "Successfully replaced 1 block(s) in a.txt." {
		t.Fatalf("edit = %q", r.Text())
	}
	var d edit.Detail
	if err := json.Unmarshal(r.Detail, &d); err != nil || d.FirstChangedLine != 1 {
		t.Fatalf("detail = %s, %v", r.Detail, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(b) != "hello there\n" {
		t.Fatalf("file = %q", b)
	}
}
