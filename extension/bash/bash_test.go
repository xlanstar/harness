package bash_test

import (
	"context"
	"encoding/json"
	"io"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/bash"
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

// splitter writes "out" to stdout and "err" to stderr from two goroutines.
type splitter struct{}

func (splitter) ExecSplit(_ context.Context, _ string, stdout, stderr io.Writer) (int, error) {
	var wg sync.WaitGroup
	for _, w := range []struct {
		to   io.Writer
		text string
	}{{to: stdout, text: "out\n"}, {to: stderr, text: "err\n"}} {
		wg.Go(func() {
			for range 100 {
				_, _ = io.WriteString(w.to, w.text)
			}
		})
	}
	wg.Wait()
	return 0, nil
}

func TestCombined(t *testing.T) {
	env := bash.Combined(splitter{})
	var out strings.Builder
	if code, err := env.Exec(t.Context(), "x", &out); code != 0 || err != nil {
		t.Fatalf("Exec = %d, %v", code, err)
	}
	if got := out.String(); strings.Count(got, "out\n") != 100 || strings.Count(got, "err\n") != 100 {
		t.Fatalf("Exec wrote %q, want both streams whole", got)
	}
	got, _ := results(t, bash.Tool{Env: env}, Call("1", "bash", `{"command":"x"}`))
	if text := got["1"].Text(); !strings.Contains(text, "[stderr]\nerr") {
		t.Fatalf("result = %q, want stderr apart: the tool uses ExecSplit", text)
	}
}

func TestNote(t *testing.T) {
	_, tools := results(t, bash.Tool{Env: bash.Combined(splitter{}), Note: "Commands run in a sandbox without network access."},
		Call("1", "bash", `{"command":"x"}`))
	if desc := tools[0].Description; !strings.HasSuffix(desc, "programs.\n\nCommands run in a sandbox without network access.") {
		t.Fatalf("description = %q, want the note as its last paragraph", desc)
	}
}
