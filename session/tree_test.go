package session_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/futurenestit/harness/ai"
	. "github.com/futurenestit/harness/ai/aitest"
	"github.com/futurenestit/harness/session"
	"github.com/futurenestit/harness/session/filestore"
	"github.com/futurenestit/harness/session/memstore"
	. "github.com/futurenestit/harness/session/sessiontest"
)

// echoUser answers "re: " and the last user text.
func echoUser(req ai.ChatRequest) (ai.Message, error) {
	for _, msg := range slices.Backward(req.Messages) {
		if msg.Role == ai.RoleUser {
			return ai.AssistantText("re: " + msg.Text()), nil
		}
	}
	return ai.AssistantText("re:"), nil
}

func echoModel() session.Extension {
	return model(Script(echoUser, echoUser, echoUser, echoUser))
}

func turnTexts(t *testing.T, sess *session.Session) []string {
	t.Helper()
	path, err := sess.Path(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, tn := range session.Turns(path) {
		out = append(out, tn.Text+" → "+tn.Answer)
	}
	return out
}

func checkout(t *testing.T, sess *session.Session, id string) {
	t.Helper()
	if err := sess.Checkout(context.Background(), id); err != nil {
		t.Fatalf("Checkout(%q): %v", id, err)
	}
}

func TestCheckoutForksAndSwitches(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	sess := open(t, st, echoModel())
	do(t, sess, send("1", "a"))
	drain(t, sess)
	do(t, sess, send("2", "b"))
	drain(t, sess)
	path, _ := sess.Path(ctx)
	turns := session.Turns(path)
	oldEnd := turns[1].EndID

	// Ask the second message differently; the instructions change on the
	// new branch only.
	checkout(t, sess, turns[1].ParentID)
	do(t, sess, session.SetSection{Name: "base", Text: "forked"}, send("3", "b2"))
	drain(t, sess)
	if got := turnTexts(t, sess); !slices.Equal(got, []string{"a → re: a", "b2 → re: b2"}) {
		t.Fatalf("fork turns = %q", got)
	}

	leaves, err := session.Leaves(ctx, st)
	if err != nil || len(leaves) != 2 || leaves[0].ID != oldEnd {
		t.Fatalf("leaves = %v, %v; want the old branch first", leaves, err)
	}

	// A restart finds the branch written last.
	reopened := open(t, st, echoModel())
	if reopened.State().Head != sess.State().Head {
		t.Fatal("reopen did not find the branch written last")
	}

	// Switch back: messages and instructions are the old branch's.
	checkout(t, sess, oldEnd)
	if got := turnTexts(t, sess); !slices.Equal(got, []string{"a → re: a", "b → re: b"}) {
		t.Fatalf("switched turns = %q", got)
	}
	if got := sess.State().Sections[0].Text; got != "You are a test agent." {
		t.Fatalf("section on the old branch = %q", got)
	}
	do(t, sess, send("4", "c"))
	drain(t, sess)
	if got := turnTexts(t, sess); len(got) != 3 || got[2] != "c → re: c" {
		t.Fatalf("continued turns = %q", got)
	}
}

func TestCheckoutRoot(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	sess := open(t, st, echoModel())
	do(t, sess, send("1", "a"))
	drain(t, sess)

	checkout(t, sess, "")
	if st := sess.State(); st.Head != "" || len(st.Messages) != 0 {
		t.Fatalf("state at the root = %+v", st)
	}
	if path, err := sess.Path(ctx); path != nil || err != nil {
		t.Fatalf("path at the root = %v, %v", path, err)
	}
	do(t, sess, send("2", "fresh"))
	drain(t, sess)
	if got := turnTexts(t, sess); !slices.Equal(got, []string{"fresh → re: fresh"}) {
		t.Fatalf("turns = %q", got)
	}
	roots, err := st.Children(ctx, "")
	if err != nil || len(roots) != 2 {
		t.Fatalf("roots = %v, %v", roots, err)
	}
}

func TestCheckoutErrors(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	var sess *session.Session
	var during error
	hook := ext(func(b *session.Builder) error {
		b.BeforeRun(func(ctx context.Context, _ session.RunInfo) []session.Command {
			during = sess.Checkout(ctx, "")
			return nil
		})
		return nil
	})
	sess = open(t, st, echoModel(), hook)
	do(t, sess, send("1", "a"))
	drain(t, sess)
	if !errors.Is(during, session.ErrRunning) {
		t.Fatalf("Checkout during Run = %v", during)
	}

	head := sess.State().Head
	var storeErr *session.StoreError
	if err := sess.Checkout(ctx, "missing"); !errors.As(err, &storeErr) {
		t.Fatalf("Checkout(missing) = %v", err)
	}
	if sess.State().Head != head {
		t.Fatal("a failed Checkout moved the session")
	}
}

func TestTurns(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	m := Script(Calls("looking", Call("c1", "echo", `{"text":"x"}`)), Reply("found"), echoUser)
	sess := open(t, st, model(m), tools(Echo("echo")))
	do(t, sess, send("1", "find"))
	drain(t, sess)
	do(t, sess, send("2", "thanks"))
	drain(t, sess)
	path, err := sess.Path(ctx)
	if err != nil {
		t.Fatal(err)
	}
	turns := session.Turns(path)
	if len(turns) != 2 {
		t.Fatalf("turns = %+v", turns)
	}
	first, second := turns[0], turns[1]
	if first.Text != "find" || first.Answer != "found" || first.ParentID != "" {
		t.Fatalf("first turn = %+v", first)
	}
	if second.ParentID != first.EndID || second.EndID != path[len(path)-1].ID {
		t.Fatalf("turn ends: first %+v, second %+v", first, second)
	}
	if path[0].ID != first.ID || second.Answer != "re: thanks" {
		t.Fatalf("second turn = %+v", second)
	}
}

func TestStoreChildren(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		open   func(t *testing.T, dir string) session.Store
		reopen bool
	}{
		{name: "memstore", open: func(*testing.T, string) session.Store { return memstore.New() }},
		{name: "filestore", reopen: true, open: func(t *testing.T, dir string) session.Store {
			st, err := filestore.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			return st
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			st := tc.open(t, dir)
			steps := []session.Step{
				{ID: "r", Kind: session.KindCustom},
				{ID: "a", ParentID: "r", Kind: session.KindCustom},
				{ID: "b", ParentID: "r", Kind: session.KindCustom},
				{ID: "a1", ParentID: "a", Kind: session.KindCustom},
				{ID: "r2", Kind: session.KindCustom},
			}
			for _, s := range append(steps, steps[1]) { // the duplicate is ignored
				if err := st.Append(ctx, s); err != nil {
					t.Fatal(err)
				}
			}
			check := func(st session.Store) {
				t.Helper()
				tree, ok := st.(session.Tree)
				if !ok {
					t.Fatal("store does not implement session.Tree")
				}
				ids := func(id string) []string {
					children, err := tree.Children(ctx, id)
					if err != nil {
						t.Fatal(err)
					}
					var out []string
					for _, c := range children {
						out = append(out, c.ID)
					}
					return out
				}
				if got := ids(""); !slices.Equal(got, []string{"r", "r2"}) {
					t.Fatalf("roots = %q", got)
				}
				if got := ids("r"); !slices.Equal(got, []string{"a", "b"}) {
					t.Fatalf("children of r = %q", got)
				}
				if got := ids("b"); len(got) != 0 {
					t.Fatalf("children of b = %q", got)
				}
				if _, err := tree.Children(ctx, "missing"); err == nil {
					t.Fatal("Children(missing) should fail")
				}
				leaves, err := session.Leaves(ctx, tree)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, l := range leaves {
					got = append(got, l.ID)
				}
				if !slices.Equal(got, []string{"a1", "b", "r2"}) {
					t.Fatalf("leaves = %q", got)
				}
			}
			check(st)
			if tc.reopen {
				_ = st.(*filestore.Store).Close()
				check(tc.open(t, dir))
			}
		})
	}
}

// seedTwoTurns writes "a" and "b", each answered, and returns the steps.
func seedTwoTurns(t *testing.T) []session.Step {
	t.Helper()
	st := memstore.New()
	sess := open(t, st, model(Script(echoUser, echoUser)), tools(Echo("echo")))
	do(t, sess, send("1", "a"))
	drain(t, sess)
	do(t, sess, send("2", "b"))
	drain(t, sess)
	return st.Steps()
}

func TestRecoveryEquivalenceOnFork(t *testing.T) {
	seed := seedTwoTurns(t)
	turns := session.Turns(seed) // one branch: write order is the Path
	CheckRecovery(t, Scenario{
		Extensions: func() []session.Extension {
			m := Script(echoUser, Calls("", Call("c1", "echo", `{"text":"x"}`)), Reply("forked"))
			return []session.Extension{model(m), tools(Echo("echo"))}
		},
		Seed: seed,
		Before: func(ctx context.Context, sess *session.Session) error {
			return sess.Checkout(ctx, turns[1].ParentID)
		},
		Inputs: []session.Command{send("3", "b2")},
	})
}

func TestRecoveryEquivalenceOnNewRoot(t *testing.T) {
	CheckRecovery(t, Scenario{
		Extensions: func() []session.Extension {
			m := Script(Calls("", Call("c1", "echo", `{"text":"x"}`)), Reply("fresh"))
			return []session.Extension{model(m), tools(Echo("echo"))}
		},
		Seed: seedTwoTurns(t),
		Before: func(ctx context.Context, sess *session.Session) error {
			return sess.Checkout(ctx, "")
		},
		Inputs: []session.Command{send("3", "new")},
	})
}
