package session_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/filestore"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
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

	leaves := session.Leaves(stepsOf(t, st))
	if len(leaves) != 2 || leaves[0].ID != oldEnd {
		t.Fatalf("leaves = %v; want the old branch first", leaves)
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
	var roots int
	for _, step := range stepsOf(t, st) {
		if step.ParentID == "" {
			roots++
		}
	}
	if roots != 2 {
		t.Fatalf("roots = %d, want 2", roots)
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

func TestStoreSteps(t *testing.T) {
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
				steps, err := tree.Steps(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if got := stepIDs(steps); !slices.Equal(got, []string{"r", "a", "b", "a1", "r2"}) {
					t.Fatalf("steps = %q", got)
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

// fork is a tree written in this order:
//
//	r ─┬─ a ─── a1
//	   └─ b ─┬─ b1
//	         └─ b2
//	r2 ─── c
func fork() []session.Step {
	return []session.Step{
		{ID: "r"},
		{ID: "a", ParentID: "r"},
		{ID: "b", ParentID: "r"},
		{ID: "r2"},
		{ID: "b1", ParentID: "b"},
		{ID: "a1", ParentID: "a"},
		{ID: "c", ParentID: "r2"},
		{ID: "b2", ParentID: "b"},
	}
}

func TestLeaves(t *testing.T) {
	tests := []struct {
		name     string
		steps    []session.Step
		expected []string
	}{
		{name: "empty", expected: []string{}},
		{name: "one branch", steps: []session.Step{{ID: "r"}, {ID: "a", ParentID: "r"}}, expected: []string{"a"}},
		{name: "branches and roots", steps: fork(), expected: []string{"a1", "b1", "b2", "c"}},
		{
			name:     "repeated id ignored",
			steps:    []session.Step{{ID: "r"}, {ID: "a", ParentID: "r"}, {ID: "r", ParentID: "a"}},
			expected: []string{"a"},
		},
		{
			name:     "parent not before it is a root",
			steps:    []session.Step{{ID: "a", ParentID: "missing"}, {ID: "r"}},
			expected: []string{"a", "r"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := stepIDs(session.Leaves(tt.steps)); !slices.Equal(got, tt.expected) {
				t.Fatalf("Leaves() = %q, want %q", got, tt.expected)
			}
		})
	}
}

func TestLatestLeaf(t *testing.T) {
	tests := []struct {
		name     string
		steps    []session.Step
		id       string
		expected string
	}{
		{name: "leaf", steps: fork(), id: "a1", expected: "a1"},
		{name: "one branch below", steps: fork(), id: "a", expected: "a1"},
		{name: "branch written last", steps: fork(), id: "b", expected: "b2"},
		{name: "root step", steps: fork(), id: "r", expected: "b2"},
		{name: "another root", steps: fork(), id: "r2", expected: "c"},
		{name: "empty id is the last step written", steps: fork(), id: "", expected: "b2"},
		{name: "empty id without steps", id: "", expected: ""},
		{name: "unknown id unchanged", steps: fork(), id: "missing", expected: "missing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := session.LatestLeaf(tt.steps, tt.id); got != tt.expected {
				t.Fatalf("LatestLeaf(%q) = %q, want %q", tt.id, got, tt.expected)
			}
		})
	}
}

// messageNode is the comparable part of a MessageNode.
type messageNode struct {
	id, parentID, text string
	versions           string
}

func messageNodes(nodes []session.MessageNode) []messageNode {
	out := []messageNode{}
	for _, n := range nodes {
		out = append(out, messageNode{id: n.ID, parentID: n.ParentID, text: n.Msg.Text(), versions: strings.Join(n.Versions, ",")})
	}
	return out
}

func TestMessageTree(t *testing.T) {
	user := func(id, parentID, text string) session.Step { return messageStep(t, id, parentID, ai.UserText(text)) }
	reply := func(id, parentID, text string) session.Step {
		return messageStep(t, id, parentID, ai.AssistantText(text))
	}
	other := func(id, parentID string, kind session.StepKind) session.Step {
		return newStep(t, id, parentID, kind, session.CustomBody{Type: "x"})
	}
	settled := func(id, parentID string) session.Step {
		return settledStep(t, id, parentID, session.SettledBody{Reason: "stop"})
	}
	tests := []struct {
		name     string
		steps    []session.Step
		expected []messageNode
	}{
		{name: "empty", expected: []messageNode{}},
		{
			name: "edited user message",
			steps: []session.Step{
				user("u1", "", "a"), reply("a1", "u1", "A"), settled("s1", "a1"),
				user("u2", "s1", "b"),
				other("c", "s1", session.KindConfig), user("u2b", "c", "b edited"),
			},
			expected: []messageNode{
				{id: "u1", text: "a", versions: "u1"},
				{id: "a1", parentID: "u1", text: "A", versions: "a1"},
				{id: "u2", parentID: "a1", text: "b", versions: "u2,u2b"},
				{id: "u2b", parentID: "a1", text: "b edited", versions: "u2,u2b"},
			},
		},
		{
			name: "regenerated reply",
			steps: []session.Step{
				user("u1", "", "a"), other("l", "u1", session.KindLoadout), reply("a1", "l", "A"),
				other("x", "l", session.KindCustom), reply("a2", "x", "A again"),
				reply("a3", "u1", "A once more"),
			},
			expected: []messageNode{
				{id: "u1", text: "a", versions: "u1"},
				{id: "a1", parentID: "u1", text: "A", versions: "a1,a2,a3"},
				{id: "a2", parentID: "u1", text: "A again", versions: "a1,a2,a3"},
				{id: "a3", parentID: "u1", text: "A once more", versions: "a1,a2,a3"},
			},
		},
		{
			name: "several roots",
			steps: []session.Step{
				user("u1", "", "a"), other("l", "", session.KindLoadout), user("u2", "l", "b"),
			},
			expected: []messageNode{
				{id: "u1", text: "a", versions: "u1,u2"},
				{id: "u2", text: "b", versions: "u1,u2"},
			},
		},
		{
			name: "tool results",
			steps: []session.Step{
				user("u1", "", "a"), reply("a1", "u1", ""),
				messageStep(t, "t1", "a1", ai.Message{Role: ai.RoleTool, ToolCallID: "c1", Content: []ai.Part{ai.TextPart("x")}}),
				reply("a2", "t1", "done"),
			},
			expected: []messageNode{
				{id: "u1", text: "a", versions: "u1"},
				{id: "a1", parentID: "u1", versions: "a1"},
				{id: "t1", parentID: "a1", text: "x", versions: "t1"},
				{id: "a2", parentID: "t1", text: "done", versions: "a2"},
			},
		},
		{
			name: "same parent, other role",
			steps: []session.Step{
				user("u1", "", "a"), reply("a1", "u1", "A"), user("u2", "u1", "steer"),
			},
			expected: []messageNode{
				{id: "u1", text: "a", versions: "u1"},
				{id: "a1", parentID: "u1", text: "A", versions: "a1"},
				{id: "u2", parentID: "u1", text: "steer", versions: "u2"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := messageNodes(session.MessageTree(tt.steps)); !slices.Equal(got, tt.expected) {
				t.Fatalf("MessageTree() =\n%+v\nwant\n%+v", got, tt.expected)
			}
		})
	}
}

// TestMessageTreeEditRegenerateSwitch builds the shapes a chat UI makes with
// a real Session: edit a user message, regenerate a reply, switch versions.
func TestMessageTreeEditRegenerateSwitch(t *testing.T) {
	m := Script(Reply("A"), Reply("B"), Reply("B edited"), Reply("B again"))
	m.ByCall = true // the regenerated reply differs from the first
	st := memstore.New()
	sess := open(t, st, model(m))
	do(t, sess, send("1", "a"))
	drain(t, sess)
	do(t, sess, send("2", "b"))
	drain(t, sess)
	path, err := sess.Path(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	turns := session.Turns(path)

	// Edit: a Config step on the new branch sits before the edited message.
	checkout(t, sess, turns[1].ParentID)
	do(t, sess, session.SetSection{Name: "base", Text: "edited"}, send("3", "b2"))
	drain(t, sess)
	path, err = sess.Path(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	editedID := session.Turns(path)[1].ID

	// Regenerate: back to the step before the reply.
	checkout(t, sess, path[len(path)-2].ParentID)
	drain(t, sess)

	steps := stepsOf(t, st)
	byText := map[string]session.MessageNode{}
	for _, n := range session.MessageTree(steps) {
		byText[n.Msg.Text()] = n
	}
	edited, original := byText["b2"], byText["b"]
	if want := []string{original.ID, edited.ID}; !slices.Equal(edited.Versions, want) || edited.ParentID != byText["A"].ID {
		t.Fatalf("edited = %+v; want versions %q after %q", edited, want, byText["A"].ID)
	}
	regenerated := byText["B again"]
	if want := []string{byText["B edited"].ID, regenerated.ID}; !slices.Equal(regenerated.Versions, want) || regenerated.ParentID != editedID {
		t.Fatalf("regenerated = %+v; want versions %q after %q", regenerated, want, editedID)
	}

	// Switch versions: each goes to the end of its branch written last.
	for _, tc := range []struct {
		versionID string
		expected  []string
	}{
		{versionID: original.ID, expected: []string{"a → A", "b → B"}},
		{versionID: edited.ID, expected: []string{"a → A", "b2 → B again"}},
		{versionID: byText["B edited"].ID, expected: []string{"a → A", "b2 → B edited"}},
	} {
		checkout(t, sess, session.LatestLeaf(steps, tc.versionID))
		if got := turnTexts(t, sess); !slices.Equal(got, tc.expected) {
			t.Fatalf("after switching to %q: turns = %q, want %q", tc.versionID, got, tc.expected)
		}
	}
	if leaves := session.Leaves(steps); len(leaves) != 3 {
		t.Fatalf("leaves = %q, want 3", stepIDs(leaves))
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
	return stepsOf(t, st)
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
