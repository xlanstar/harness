package grep_test

import (
	"context"
	"iter"
	"os"
	"path/filepath"
	"testing"

	"github.com/futurenestit/harness/agent"
	"github.com/futurenestit/harness/ai"
	. "github.com/futurenestit/harness/ai/aitest"
	"github.com/futurenestit/harness/extension/grep"
	"github.com/futurenestit/harness/session"
	"github.com/futurenestit/harness/session/memstore"
	. "github.com/futurenestit/harness/session/sessiontest"
)

type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

// results runs one turn in which the model makes calls, and returns the
// tool results by call ID along with the specs the gate saw.
func results(t *testing.T, e session.Extension, calls ...ai.ToolCall) (map[string]*agent.Result, []agent.ToolSpec) {
	t.Helper()
	m := Script(Calls("", calls...), Reply("done"))
	var specs []agent.ToolSpec
	ctx := context.Background()
	sess, err := session.Open(ctx, memstore.New(), "",
		ext(func(b *session.Builder) error {
			b.AddModel("m", m)
			b.ToolGate(func(_ context.Context, call agent.Call) agent.Verdict {
				specs = append(specs, call.Spec)
				return agent.Allow()
			})
			return nil
		}), e)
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
	return got, specs
}

func TestTool(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\ntwo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, specs := results(t, grep.Tool{Dir: dir},
		Call("1", "grep", `{"pattern":"t.o"}`),
		Call("2", "grep", `{"pattern":"x","path":"missing"}`))
	spec := specs[0]
	if spec.Name != "grep" || !spec.Annotations.ReadOnly || !spec.Annotations.Idempotent || spec.Replay != agent.ReplaySafe {
		t.Fatalf("spec = %+v", spec)
	}
	if r := got["1"]; r.IsError || r.Text() != "a.txt:2: two" {
		t.Fatalf("grep = %q", r.Text())
	}
	if r := got["2"]; !r.IsError {
		t.Fatalf("missing path: %q", r.Text())
	}
}

// fakeEnv returns the same lines for any query.
type fakeEnv struct {
	lines []grep.Line
	q     grep.Query // the last query
}

func (e *fakeEnv) Grep(_ context.Context, q grep.Query) iter.Seq2[grep.Line, error] {
	e.q = q
	return func(yield func(grep.Line, error) bool) {
		for _, l := range e.lines {
			if !yield(l, nil) {
				return
			}
		}
	}
}

func TestEnv(t *testing.T) {
	env := &fakeEnv{lines: []grep.Line{
		{Path: "/w/a.go", Num: 1, Text: "foo"},
		{Path: "/w/a.go", Num: 2, Text: "after", IsContext: true},
		{Path: "/w/a.go", Num: 9, Text: "before the next", IsContext: true},
		{Path: "/w/a.go", Num: 10, Text: "foo again"},
	}}
	got, _ := results(t, grep.Tool{Env: env},
		Call("1", "grep", `{"pattern":"foo","path":"/w","glob":"*.go","ignoreCase":true,"literal":true,"context":1,"limit":1}`))
	want := "/w/a.go:1: foo\n/w/a.go-2- after\n\n" +
		"[Reached limit=1; more lines match. Use limit=2 for more, or narrow the pattern, path or glob.]"
	if r := got["1"]; r.IsError || r.Text() != want {
		t.Fatalf("grep = %q", r.Text())
	}
	wantQ := grep.Query{Path: "/w", Pattern: "foo", Literal: true, IgnoreCase: true, Glob: "*.go", ContextLines: 1}
	if env.q != wantQ {
		t.Fatalf("query = %+v", env.q)
	}
}
