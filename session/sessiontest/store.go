package sessiontest

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/xlanstar/harness/session"
)

// CheckStore checks that a session.Store keeps the contract the kernel
// relies on: Path, idempotent Append, ErrUnknownStep, isolated Child
// namespaces, bodies kept byte for byte (session.Step) and, when the store
// implements session.Tree, Steps in write order. newStore returns an empty
// store for each subtest. The steps written have arbitrary IDs, as a store
// must not assume content-addressed ones.
func CheckStore(t *testing.T, newStore func(t *testing.T) session.Store) {
	t.Helper()
	t.Run("empty path", func(t *testing.T) {
		st := newStore(t)
		checkPath(t, st, "", "")
	})
	t.Run("append is idempotent by id", func(t *testing.T) {
		st := newStore(t)
		appendSteps(t, st, testStep("a", ""), testStep("b", "a"))
		repeated := testStep("a", "")
		repeated.Body = json.RawMessage(`{"type":"repeated"}`)
		appendSteps(t, st, repeated)
		checkPath(t, st, "", "a b")
		checkPath(t, st, "a", "a")
		checkSteps(t, st, "a b")
	})
	t.Run("empty head is the last step written", func(t *testing.T) {
		st := newStore(t)
		appendSteps(t, st, testStep("a", ""), testStep("b", "a"), testStep("c", "a"))
		checkPath(t, st, "", "a c")
		appendSteps(t, st, testStep("d", "b"))
		checkPath(t, st, "", "a b d")
		appendSteps(t, st, testStep("r", ""))
		checkPath(t, st, "", "r")
	})
	t.Run("path from the root to head", func(t *testing.T) {
		st := newStore(t)
		appendSteps(t, st, testStep("a", ""), testStep("b", "a"), testStep("c", "a"), testStep("d", "b"))
		checkPath(t, st, "a", "a")
		checkPath(t, st, "c", "a c")
		checkPath(t, st, "d", "a b d")
	})
	t.Run("unknown head", func(t *testing.T) {
		st := newStore(t)
		appendSteps(t, st, testStep("a", ""))
		if _, err := st.Path(t.Context(), "missing"); !errors.Is(err, session.ErrUnknownStep) {
			t.Fatalf("Path(missing) error = %v, want ErrUnknownStep", err)
		}
	})
	t.Run("unknown parent", func(t *testing.T) {
		st := newStore(t)
		appendSteps(t, st, testStep("a", ""))
		if err := st.Append(t.Context(), testStep("x", "missing")); !errors.Is(err, session.ErrUnknownStep) {
			t.Fatalf("Append with unknown parent error = %v, want ErrUnknownStep", err)
		}
		checkPath(t, st, "", "a")
		checkSteps(t, st, "a")
	})
	t.Run("child namespaces are isolated", func(t *testing.T) {
		st := newStore(t)
		one, two := st.Child("one"), st.Child("two")
		appendSteps(t, one, testStep("a", ""), testStep("b", "a"))
		appendSteps(t, two, testStep("a", ""))
		checkPath(t, st, "", "")
		appendSteps(t, st, testStep("p", ""))
		checkPath(t, st, "", "p")
		checkPath(t, one, "", "a b")
		checkPath(t, two, "", "a")
		checkPath(t, st.Child("one"), "", "a b")
		if _, err := two.Path(t.Context(), "b"); !errors.Is(err, session.ErrUnknownStep) {
			t.Fatalf("step b of namespace one found in namespace two: %v", err)
		}
	})
	t.Run("tree steps in write order", func(t *testing.T) {
		st := newStore(t)
		if _, ok := st.(session.Tree); !ok {
			t.Skip("the store does not implement session.Tree")
		}
		checkSteps(t, st, "")
		appendSteps(t, st,
			testStep("r", ""), testStep("a", "r"), testStep("b", "r"),
			testStep("r2", ""), testStep("a1", "a"), testStep("a", "r"),
		)
		checkSteps(t, st, "r a b r2 a1")
	})
	t.Run("bodies round-trip byte for byte", func(t *testing.T) {
		st := newStore(t)
		step := testStep("a", "")
		step.Body = json.RawMessage(exactBody)
		appendSteps(t, st, step)
		checkBody(t, "Path", readPath(t, st, "a"))
		if tree, ok := st.(session.Tree); ok {
			steps, err := tree.Steps(t.Context())
			if err != nil {
				t.Fatalf("Steps: %v", err)
			}
			checkBody(t, "Steps", steps)
		}
	})
}

// exactBody is a body as the kernel encodes one (encoding/json: compact,
// HTML-escaped) that a store re-encoding JSON would change: key order,
// escapes and number spellings.
const exactBody = `{"z":"\u003cb\u003e \u0026 ü \u2028","a":[1.50,1e3,-0,null,true],"m":{"y":{},"b":""}}`

func checkBody(t *testing.T, read string, steps []session.Step) {
	t.Helper()
	if len(steps) != 1 {
		t.Fatalf("%s: %d steps, want 1", read, len(steps))
	}
	if got := string(steps[0].Body); got != exactBody {
		t.Fatalf(
			"%s: body = %s\nwant %s (the step ID is a hash over the body: store it byte for byte)",
			read,
			got,
			exactBody,
		)
	}
}

func testStep(id, parentID string) session.Step {
	return session.Step{
		ID:       id,
		ParentID: parentID,
		Kind:     session.KindCustom,
		Body:     json.RawMessage(`{"type":"sessiontest"}`),
		Time:     time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
	}
}

func appendSteps(t *testing.T, st session.Store, steps ...session.Step) {
	t.Helper()
	for _, step := range steps {
		if err := st.Append(t.Context(), step); err != nil {
			t.Fatalf("Append(%q): %v", step.ID, err)
		}
	}
}

// checkPath compares the IDs of Path(head) with want, separated by spaces,
// and checks each step's ParentID is the step before it.
func checkPath(t *testing.T, st session.Store, head, want string) {
	t.Helper()
	path := readPath(t, st, head)
	if got := stepIDs(path); got != want {
		t.Fatalf("Path(%q) = %q, want %q", head, got, want)
	}
	var parentID string
	for _, step := range path {
		if step.ParentID != parentID {
			t.Fatalf("Path(%q): step %q has parent %q, want %q", head, step.ID, step.ParentID, parentID)
		}
		parentID = step.ID
	}
}

func readPath(t *testing.T, st session.Store, head string) []session.Step {
	t.Helper()
	path, err := st.Path(t.Context(), head)
	if err != nil {
		t.Fatalf("Path(%q): %v", head, err)
	}
	return path
}

// checkSteps compares the IDs of Tree.Steps with want, separated by spaces,
// when st implements session.Tree.
func checkSteps(t *testing.T, st session.Store, want string) {
	t.Helper()
	tree, ok := st.(session.Tree)
	if !ok {
		return
	}
	steps, err := tree.Steps(t.Context())
	if err != nil {
		t.Fatalf("Steps: %v", err)
	}
	if got := stepIDs(steps); got != want {
		t.Fatalf("Steps = %q, want %q", got, want)
	}
}

func stepIDs(steps []session.Step) string {
	ids := make([]string, 0, len(steps))
	for _, step := range steps {
		ids = append(ids, step.ID)
	}
	return strings.Join(ids, " ")
}
