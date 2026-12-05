package structural_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/compact"
	"github.com/xlanstar/harness/extension/compact/structural"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	"github.com/xlanstar/harness/session/sessiontest"
)

func summarize(t *testing.T, f compact.Func, req compact.Request) string {
	t.Helper()
	summary, err := f(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return summary.Text
}

func ExampleNew() {
	summarize := structural.New()
	summary, _ := summarize(context.Background(), compact.Request{Messages: conversation()})
	fmt.Println(summary.Text)
	// Output:
	// [Goals]
	// - Fix the login bug
	// - Always run the linter too.
	// - why do you always run the linter?
	//
	// [Preferences]
	// - Always run the linter too.
	//
	// [Files Modified]
	// - auth/login.go
	//
	// [Files Read]
	// - auth/login.go
	//
	// [Commits]
	// - 1a2b3c4 fix(auth): accept valid passwords
	//
	// [Errors]
	// - bash go test ./auth: FAIL auth TestLogin
	//
	// [Transcript]
	// - user: ok
	// - user: Fix the login bug It rejects valid passwords.
	// - → read auth/login.go
	// - → edit auth/login.go
	// - → edit auth/login.go
	// - → bash go test ./auth
	// - assistant: The test still fails.
	// - user: Always run the linter too. Also never push.
	// - user: why do you always run the linter?
	// - → bash git commit -am fix
}

func TestNew_mergesPrevious(t *testing.T) {
	sections := []structural.Section{
		structural.Goals(),
		{Title: "Notes", Extract: func(msgs []ai.Message) []string {
			var notes []string
			for _, m := range msgs {
				notes = append(notes, m.Text())
			}
			return notes
		}},
	}
	previous := "A prose summary by a model.\n[not a section]\n\n" +
		"[Goals]\n- goal one\n- goal two\n\n" +
		"[Removed]\n- dropped\n\n" +
		"[Notes]\n- line\nwith a stray line\n- kept"
	got := summarize(t, structural.New(sections...), compact.Request{
		Previous: previous,
		Messages: []ai.Message{ai.UserText("goal three\nmore"), ai.UserText("line")},
	})
	expected := "A prose summary by a model.\n[not a section]\n\n" +
		"[Goals]\n- goal one\n- goal two\n- goal three\n\n" +
		"[Notes]\n- kept\n- goal three more\n- line"
	if got != expected {
		t.Fatalf("summary =\n%s\nwant\n%s", got, expected)
	}
	// Merging again with nothing new is a fixed point.
	if again := summarize(t, structural.New(sections...), compact.Request{Previous: got}); again != got {
		t.Fatalf("second merge =\n%s", again)
	}
}

func TestNew_goalsKeepTheFoundingRequest(t *testing.T) {
	var msgs []ai.Message
	for i := range 15 {
		msgs = append(msgs, ai.UserText(fmt.Sprintf("request %d", i)))
	}
	got := summarize(t, structural.New(structural.Goals()), compact.Request{Messages: msgs})
	expected := []string{"request 0", "request 1", "request 2"}
	for i := 8; i < 15; i++ {
		expected = append(expected, fmt.Sprintf("request %d", i))
	}
	if got != "[Goals]\n- "+strings.Join(expected, "\n- ") {
		t.Fatalf("summary =\n%s", got)
	}
}

func TestNew_invalidSections(t *testing.T) {
	extract := func([]ai.Message) []string { return nil }
	tests := []struct {
		name     string
		sections []structural.Section
	}{
		{name: "no title", sections: []structural.Section{{Extract: extract}}},
		{name: "no extract", sections: []structural.Section{{Title: "A"}}},
		{name: "bracket in title", sections: []structural.Section{{Title: "[A]", Extract: extract}}},
		{
			name:     "duplicate title",
			sections: []structural.Section{{Title: "A", Extract: extract}, {Title: "A", Extract: extract}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := structural.New(tt.sections...)(t.Context(), compact.Request{}); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestLatest(t *testing.T) {
	got := structural.Latest(3)([]string{"a", "b", "c"}, []string{"a", "d"})
	if !slices.Equal(got, []string{"c", "a", "d"}) {
		t.Errorf("Latest(3) = %q", got)
	}
}

// TestNew_withCompactor compacts a session twice: the second summary merges
// the first one.
func TestNew_withCompactor(t *testing.T) {
	m := aitest.Script(aitest.Reply("a1"), aitest.Reply("a2"))
	m.ByCall = true
	c := compact.Compactor{Compact: structural.New(), Policy: compact.Policy{KeepRecentTokens: 1}}
	modelExt := extension(func(b *session.Builder) error { b.AddModel("main", m); return nil })
	sess, err := session.Open(t.Context(), memstore.New(), "", modelExt, c)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"Fix the login bug", "Then add a test"} {
		if err := sess.Do(t.Context(), session.Send{ID: text, Msg: ai.UserText(text)}); err != nil {
			t.Fatal(err)
		}
		if _, err := sessiontest.Drain(t.Context(), sess); err != nil {
			t.Fatal(err)
		}
		if err := c.Now(t.Context(), sess, ""); err != nil {
			t.Fatal(err)
		}
	}
	summary := sess.State().Summary()
	if !strings.HasPrefix(summary, "[Goals]\n- Fix the login bug\n- Then add a test\n") {
		t.Fatalf("summary =\n%s", summary)
	}
}

type extension func(b *session.Builder) error

func (f extension) Install(b *session.Builder) error { return f(b) }
