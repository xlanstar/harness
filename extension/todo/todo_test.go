package todo_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/approval"
	"github.com/xlanstar/harness/extension/todo"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

func model(m *Model) session.Extension {
	return ext(func(b *session.Builder) error {
		b.AddModel("m", m)
		return nil
	})
}

// writeCall is a todo_write call with items given as "status content".
func writeCall(id string, items ...string) ai.ToolCall {
	todos := []todo.Item{}
	for _, s := range items {
		status, content, _ := strings.Cut(s, " ")
		todos = append(todos, todo.Item{Content: content, Status: todo.Status(status)})
	}
	return Call(id, todo.ToolName, map[string]any{"todos": todos})
}

func open(t *testing.T, st session.Store, exts ...session.Extension) *session.Session {
	t.Helper()
	sess, err := session.Open(t.Context(), st, "", exts...)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func turn(t *testing.T, sess *session.Session, id string) agent.Event {
	t.Helper()
	if err := sess.Do(t.Context(), session.Send{ID: id, Msg: ai.UserText("go")}); err != nil {
		t.Fatal(err)
	}
	evs, err := Drain(t.Context(), sess)
	if err != nil {
		t.Fatal(err)
	}
	return evs[len(evs)-1]
}

func toolResults(st session.State) []ai.Message {
	var out []ai.Message
	for _, m := range st.Messages {
		if m.Role == ai.RoleTool {
			out = append(out, m)
		}
	}
	return out
}

func TestWriteReplacesTheList(t *testing.T) {
	m := Script(
		Calls("", writeCall("c1", "in_progress plan", "pending build")),
		Calls("", writeCall("c2", "completed plan", "in_progress  build ", "cancelled polish")),
		Reply("done"),
	)
	st := memstore.New()
	sess := open(t, st, model(m), todo.Tool{})
	turn(t, sess, "u")

	want := []todo.Item{
		{Content: "plan", Status: todo.StatusCompleted},
		{Content: "build", Status: todo.StatusInProgress},
		{Content: "polish", Status: todo.StatusCancelled},
	}
	if got := todo.List(sess.State()); !slices.Equal(got, want) {
		t.Fatalf("List = %+v, want %+v", got, want)
	}
	res := toolResults(sess.State())
	if got := res[1].Text(); got != "Updated the todo list: 3 items, 2 done, 1 in progress." {
		t.Fatalf("result = %q", got)
	}
	// The list is on the Path.
	if got := todo.List(open(t, st, model(m), todo.Tool{}).State()); !slices.Equal(got, want) {
		t.Fatalf("List after reopening = %+v", got)
	}
}

func TestClear(t *testing.T) {
	m := Script(Calls("", writeCall("c1", "pending a")), Calls("", writeCall("c2")), Reply("done"))
	sess := open(t, memstore.New(), model(m), todo.Tool{})
	turn(t, sess, "u")
	if got := todo.List(sess.State()); len(got) != 0 {
		t.Fatalf("List = %+v, want empty", got)
	}
	if got := toolResults(sess.State())[1].Text(); got != "Cleared the todo list." {
		t.Fatalf("result = %q", got)
	}
}

func TestInvalidListIsNotRecorded(t *testing.T) {
	m := Script(
		Calls("", writeCall("c1", "pending a")),
		Calls("", writeCall("c2", "pending  ")),              // blank content
		Calls("", writeCall("c3", "pending x", "pending y")), // over MaxItems
		Calls("", writeCall("c4", "done x")),                 // unknown status
		Reply("done"),
	)
	sess := open(t, memstore.New(), model(m), todo.Tool{MaxItems: 1})
	turn(t, sess, "u")
	for _, r := range toolResults(sess.State())[1:] {
		if !r.IsError {
			t.Fatalf("%s: not an error: %q", r.ToolCallID, r.Text())
		}
	}
	if got := todo.List(sess.State()); !slices.Equal(got, []todo.Item{{Content: "a", Status: todo.StatusPending}}) {
		t.Fatalf("List = %+v", got)
	}
}

func TestNeedsNoApproval(t *testing.T) {
	var spec agent.ToolSpec
	inspect := ext(func(b *session.Builder) error {
		b.ToolGate(func(_ context.Context, call agent.Call) agent.Verdict {
			spec = call.Spec
			return agent.Allow()
		})
		return nil
	})
	m := Script(Calls("", writeCall("c1", "pending a")), Reply("done"))
	turn(t, open(t, memstore.New(), model(m), todo.Tool{}, inspect, approval.Gate{}), "u")
	if spec.Name != todo.ToolName || approval.MayChange(spec) || spec.Replay != agent.ReplaySafe {
		t.Fatalf("spec = %+v", spec)
	}
}

func TestGuardRemindsUntilDone(t *testing.T) {
	m := Script(
		Calls("", writeCall("c1", "in_progress a", "pending b")),
		Reply("finished?"),
		Calls("", writeCall("c2", "completed a", "completed b")),
		Reply("all done"),
	)
	sess := open(t, memstore.New(), model(m), todo.Tool{}, todo.Guard{})
	if ev := turn(t, sess, "u"); ev.Kind != agent.EventDone || ev.Text != "all done" {
		t.Fatalf("last event = %+v", ev)
	}
	st := sess.State()
	if n := len(st.Custom(todo.ReminderType)); n != 1 {
		t.Fatalf("%d reminders, want 1", n)
	}
	var reminder string
	for _, msg := range st.Messages {
		if msg.Role == ai.RoleUser && strings.Contains(msg.Text(), "unfinished") {
			reminder = msg.Text()
		}
	}
	if !strings.Contains(reminder, "- [in_progress] a\n- [pending] b\n") {
		t.Fatalf("reminder = %q", reminder)
	}
}

func TestGuardLimit(t *testing.T) {
	m := Script(
		Calls("", writeCall("c1", "pending a", "pending b")),
		Reply("stop 1"),
		Reply("stop 2"),
		Calls("", writeCall("c2", "completed a", "pending b")), // next turn, with progress: a new count
		Reply("stop 3"),
		Reply("stop 4"),
	)
	sess := open(t, memstore.New(), model(m), todo.Tool{}, todo.Guard{MaxReminders: 1})
	if ev := turn(t, sess, "u1"); ev.Text != "stop 2" {
		t.Fatalf("first turn: last answer = %q", ev.Text)
	}
	if ev := turn(t, sess, "u2"); ev.Text != "stop 4" {
		t.Fatalf("second turn: last answer = %q", ev.Text)
	}
	if n := len(sess.State().Custom(todo.ReminderType)); n != 2 {
		t.Fatalf("%d reminders, want 2", n)
	}
}

func TestGuardWithoutList(t *testing.T) {
	sess := open(t, memstore.New(), model(Script(Reply("hi"))), todo.Guard{})
	if ev := turn(t, sess, "u"); ev.Text != "hi" {
		t.Fatalf("last answer = %q", ev.Text)
	}
}

func TestRecoveryEquivalence(t *testing.T) {
	CheckRecovery(t, Scenario{
		Extensions: func() []session.Extension {
			m := Script(
				Calls("", writeCall("c1", "in_progress a", "pending b")),
				Reply("finished?"),
				Calls("", writeCall("c2", "completed a", "cancelled b")),
				Reply("all done"),
			)
			return []session.Extension{model(m), todo.Tool{}, todo.Guard{}}
		},
		Inputs: []session.Command{session.Send{ID: "u", Msg: ai.UserText("go")}},
	})
}
