package ls_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/futurenestit/harness/agent"
	"github.com/futurenestit/harness/ai"
	. "github.com/futurenestit/harness/ai/aitest"
	"github.com/futurenestit/harness/extension/ls"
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
	for _, name := range []string{"b.txt", ".env", "A.md", "sub/x", "empty/"} {
		p := filepath.Join(dir, name)
		if strings.HasSuffix(name, "/") {
			if err := os.MkdirAll(p, 0o750); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	links := runtime.GOOS != "windows"
	if links {
		if err := os.Symlink("sub", filepath.Join(dir, "link")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("nowhere", filepath.Join(dir, "broken")); err != nil {
			t.Fatal(err)
		}
	}
	got, specs := results(t, ls.Tool{Dir: dir},
		Call("1", "ls", `{}`),
		Call("2", "ls", `{"path":"sub"}`),
		Call("3", "ls", `{"path":"empty"}`),
		Call("4", "ls", `{"path":"`+filepath.ToSlash(filepath.Join(dir, "sub"))+`"}`),
		Call("5", "ls", `{"limit":2}`),
		Call("6", "ls", `{"path":"missing"}`),
		Call("7", "ls", `{"path":"b.txt"}`))
	spec := specs[0]
	if spec.Name != "ls" || !spec.Annotations.ReadOnly || !spec.Annotations.Idempotent || spec.Replay != agent.ReplaySafe {
		t.Fatalf("spec = %+v", spec)
	}
	want := ".env\nA.md\nb.txt\nempty/\nsub/"
	if links {
		want = ".env\nA.md\nb.txt\nbroken\nempty/\nlink/\nsub/"
	}
	if r := got["1"]; r.IsError || r.Text() != want {
		t.Fatalf("ls = %q, want %q", r.Text(), want)
	}
	if r := got["2"]; r.IsError || r.Text() != "x" {
		t.Fatalf("ls sub = %q", r.Text())
	}
	if r := got["3"]; r.IsError || r.Text() != "(empty directory)" {
		t.Fatalf("ls empty = %q", r.Text())
	}
	if r := got["4"]; r.IsError || r.Text() != "x" {
		t.Fatalf("ls absolute = %q", r.Text())
	}
	total := strings.Count(want, "\n") + 1
	r := got["5"]
	if wantText := ".env\nA.md\n\n[Reached limit=2; the directory has " + strconv.Itoa(total) + " entries. Use limit=" + strconv.Itoa(total) + " to see all.]"; r.Text() != wantText {
		t.Fatalf("ls limit = %q, want %q", r.Text(), wantText)
	}
	var out ls.Output
	if err := json.Unmarshal(r.Data, &out); err != nil ||
		!slices.Equal(out.Entries, []ls.Entry{{Name: ".env"}, {Name: "A.md"}}) || !out.Truncated {
		t.Fatalf("data = %s, %v", r.Data, err)
	}
	if r := got["6"]; !r.IsError {
		t.Fatalf("missing: %q", r.Text())
	}
	if r := got["7"]; !r.IsError || !strings.Contains(r.Text(), "b.txt is not a directory") {
		t.Fatalf("file: %q", r.Text())
	}
}

// fakeEnv lists the same entries for any path.
type fakeEnv []ls.Entry

func (e fakeEnv) ReadDir(context.Context, string) ([]ls.Entry, error) { return slices.Clone(e), nil }

func TestEnv(t *testing.T) {
	env := fakeEnv{{Name: "b"}, {Name: "a", IsDir: true}, {Name: "c-long-name"}}
	got, _ := results(t, ls.Tool{Env: env, MaxBytes: 10}, Call("1", "ls", `{"path":"/w"}`))
	want := "a/\nb\n\n[Reached the 10B output limit; showing 2 of 3. Search by name pattern to see the others.]"
	if r := got["1"]; r.IsError || r.Text() != want {
		t.Fatalf("ls = %q", r.Text())
	}
}
