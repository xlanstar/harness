package find_test

import (
	"context"
	"encoding/json"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/futurenestit/harness/agent"
	"github.com/futurenestit/harness/ai"
	. "github.com/futurenestit/harness/ai/aitest"
	"github.com/futurenestit/harness/extension/find"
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
	for _, name := range []string{"a.go", "sub/b.go", "sub/c.txt"} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, specs := results(t, find.Tool{Dir: dir},
		Call("1", "find", `{"pattern":"*.go"}`),
		Call("2", "find", `{"pattern":"*","path":"missing"}`))
	spec := specs[0]
	if spec.Name != "find" || !spec.Annotations.ReadOnly || !spec.Annotations.Idempotent || spec.Replay != agent.ReplaySafe {
		t.Fatalf("spec = %+v", spec)
	}
	r := got["1"]
	if r.IsError || r.Text() != "a.go\nsub/b.go" {
		t.Fatalf("find = %q", r.Text())
	}
	var out find.Output
	if err := json.Unmarshal(r.Data, &out); err != nil || !slices.Equal(out.Paths, []string{"a.go", "sub/b.go"}) || out.Truncated {
		t.Fatalf("data = %s, %v", r.Data, err)
	}
	if r := got["2"]; !r.IsError {
		t.Fatalf("missing directory: %q", r.Text())
	}
}

// fakeEnv finds the same paths under any directory.
type fakeEnv struct {
	paths []string
	dir   string // the directory last asked for
}

func (e *fakeEnv) Find(_ context.Context, dir, _ string) iter.Seq2[string, error] {
	e.dir = dir
	return func(yield func(string, error) bool) {
		for _, p := range e.paths {
			if !yield(p, nil) {
				return
			}
		}
	}
}

func TestEnv(t *testing.T) {
	env := &fakeEnv{paths: []string{"/w/a", "/w/b", "/w/c/"}}
	got, _ := results(t, find.Tool{Env: env, Limit: 2},
		Call("1", "find", `{"pattern":"*","path":"/w"}`))
	want := "/w/a\n/w/b\n\n[Reached limit=2; more paths match. Use limit=4 for more, or refine the pattern.]"
	if r := got["1"]; r.IsError || r.Text() != want {
		t.Fatalf("find = %q", r.Text())
	}
	if env.dir != "/w" {
		t.Fatalf("dir = %q", env.dir)
	}
}
