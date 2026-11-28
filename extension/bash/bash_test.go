package bash_test

import (
	"context"
	"encoding/json"
	"runtime"
	"testing"

	"github.com/futurenestit/harness/agent"
	"github.com/futurenestit/harness/ai"
	. "github.com/futurenestit/harness/ai/aitest"
	"github.com/futurenestit/harness/extension/bash"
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
	evs, tools := turn(t, e, calls...)
	got := map[string]*agent.Result{}
	for _, ev := range evs {
		if ev.Kind == agent.ToolDone {
			got[ev.CallID] = ev.Result
		}
	}
	return got, tools
}

// turn runs one turn in which the model makes calls, and returns its events
// along with the tools offered to the model.
func turn(t *testing.T, e session.Extension, calls ...ai.ToolCall) ([]agent.Event, []ai.ToolDecl) {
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
	return evs, m.Requests()[0].Tools
}

func TestTool(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	got, tools := results(t, bash.Tool{Dir: t.TempDir(), Shell: "sh"},
		Call("1", "bash", `{"command":"echo hi","timeout":5}`),
		Call("2", "bash", `{"command":"exit 2"}`))
	if len(tools) != 1 || tools[0].Name != "bash" {
		t.Fatalf("tools = %+v", tools)
	}
	if r := got["1"]; r.IsError || r.Text() != "hi" {
		t.Fatalf("bash = %q", r.Text())
	}
	if r := got["2"]; !r.IsError || r.Text() != "Command exited with code 2" {
		t.Fatalf("bash = %q", r.Text())
	}
	var out bash.Output
	if err := json.Unmarshal(got["2"].Data, &out); err != nil || out.ExitCode != 2 {
		t.Fatalf("data = %s, %v", got["2"].Data, err)
	}
}

func TestProgress(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	evs, _ := turn(t, bash.Tool{Dir: t.TempDir(), Shell: "sh"},
		Call("1", "bash", `{"command":"echo a; sleep 0.3; echo b >&2; sleep 0.3"}`),
		Call("2", "bash", `{"command":"i=0; while [ $i -lt 30000 ]; do echo line $i; i=$((i+1)); done"}`))
	snapshots := map[string][]string{}
	for _, ev := range evs {
		if ev.Kind == agent.ToolUpdate {
			snapshots[ev.CallID] = append(snapshots[ev.CallID], ev.Result.Text())
		}
	}
	// Each snapshot is the output so far, not what was added.
	if s := snapshots["1"]; len(s) < 2 || s[0] != "a" || s[len(s)-1] != "a\n[stderr]\nb" {
		t.Fatalf("snapshots = %q", s)
	}
	// Snapshots are bounded like the result, however long the output grows.
	if len(snapshots["2"]) == 0 {
		t.Fatal("no snapshots of the long output")
	}
	for _, s := range snapshots["2"] {
		if len(s) > bash.MaxBytes+200 {
			t.Fatalf("snapshot of %d bytes", len(s))
		}
	}
}
