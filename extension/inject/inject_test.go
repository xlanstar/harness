package inject_test

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/inject"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

func model(m *Model, tools ...agent.Tool) session.Extension {
	return ext(func(b *session.Builder) error {
		b.AddModel("m", m)
		for _, t := range tools {
			b.AddTool(t)
		}
		return nil
	})
}

// about is a source that names the message it was asked about.
func about(label string) inject.Source {
	return inject.SourceFunc(func(_ context.Context, msg ai.Message) ([]ai.Part, error) {
		return []ai.Part{ai.TextPart(label + ": " + msg.Text())}, nil
	})
}

var errDown = errors.New("down")

func failing() inject.Source {
	return inject.SourceFunc(func(context.Context, ai.Message) ([]ai.Part, error) { return nil, errDown })
}

func open(t *testing.T, st session.Store, exts ...session.Extension) *session.Session {
	t.Helper()
	sess, err := session.Open(t.Context(), st, "", exts...)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func send(t *testing.T, sess *session.Session, text string) {
	t.Helper()
	if err := sess.Do(t.Context(), session.Send{Msg: ai.UserText(text)}); err != nil {
		t.Fatal(err)
	}
}

func drain(t *testing.T, sess *session.Session) {
	t.Helper()
	if _, err := Drain(t.Context(), sess); err != nil {
		t.Fatal(err)
	}
}

// texts renders the user and assistant messages as "role: text", tool
// messages as "tool".
func texts(msgs []ai.Message) []string {
	out := []string{}
	for _, m := range msgs {
		if m.Role == ai.RoleTool {
			out = append(out, "tool")
			continue
		}
		out = append(out, string(m.Role)+": "+m.Text())
	}
	return out
}

func assertMessages(t *testing.T, msgs []ai.Message, want ...string) {
	t.Helper()
	if got := texts(msgs); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("messages:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestIdleSend(t *testing.T) {
	m := Script(Reply("hi"))
	sess := open(t, memstore.New(), model(m), inject.Inject{Sources: []inject.Source{about("ctx")}})
	send(t, sess, "hello")
	assertMessages(t, sess.State().Messages, "user: hello", "user: ctx: hello")
	drain(t, sess)
	assertMessages(t, m.Requests()[0].Messages, "user: hello", "user: ctx: hello")
	if n := len(sess.State().Custom(inject.DefaultType)); n != 1 {
		t.Fatalf("%d inject steps, want 1", n)
	}
}

// TestDuringRun sends a message while a tool runs, so it is applied at a
// safe point of the Run.
func TestDuringRun(t *testing.T) {
	tests := []struct {
		name      string
		mode      session.Mode
		responses []Response
		want      []string
	}{
		{
			name:      "steer",
			mode:      session.ModeSteer,
			responses: []Response{Calls("", Call("c1", "wait", `{}`)), Reply("done")},
			want: []string{
				"user: go", "user: ctx: go", "assistant: ", "tool",
				"user: more", "user: ctx: more", "assistant: done",
			},
		},
		{
			name:      "follow-up",
			mode:      session.ModeFollowUp,
			responses: []Response{Calls("", Call("c1", "wait", `{}`)), Reply("first"), Reply("second")},
			want: []string{
				"user: go", "user: ctx: go", "assistant: ", "tool", "assistant: first",
				"user: more", "user: ctx: more", "assistant: second",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sess *session.Session
			wait := Tool{
				ToolSpec: agent.ToolSpec{Name: "wait", Schema: json.RawMessage(`{"type":"object"}`)},
				Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
					if err := sess.Do(ctx, session.Send{Msg: ai.UserText("more"), Mode: tt.mode}); err != nil {
						return agent.ErrorResult(err.Error())
					}
					return agent.TextResult("ok")
				},
			}
			sess = open(t, memstore.New(), model(Script(tt.responses...), wait),
				inject.Inject{Sources: []inject.Source{about("ctx")}})
			send(t, sess, "go")
			drain(t, sess)
			assertMessages(t, sess.State().Messages, tt.want...)
		})
	}
}

func TestHookSendGetsNoContext(t *testing.T) {
	followUp := ext(func(b *session.Builder) error {
		b.BeforeSettle(func(_ context.Context, st session.State) []session.Command {
			if st.IsSent("hook") {
				return nil
			}
			return []session.Command{session.Send{ID: "hook", Msg: ai.UserText("from hook")}}
		})
		return nil
	})
	sess := open(t, memstore.New(), model(Script(Reply("a"), Reply("b"))), followUp,
		inject.Inject{Sources: []inject.Source{about("ctx")}})
	send(t, sess, "go")
	drain(t, sess)
	assertMessages(t, sess.State().Messages,
		"user: go", "user: ctx: go", "assistant: a", "user: from hook", "assistant: b")
}

func TestSources(t *testing.T) {
	tests := []struct {
		name    string
		sources []inject.Source
		want    []string
		errs    int
	}{
		{
			name:    "in order in one message",
			sources: []inject.Source{about("a"), about("b")},
			want:    []string{"a: go", "b: go"},
			errs:    0,
		},
		{
			name:    "failure skipped",
			sources: []inject.Source{failing(), about("b")},
			want:    []string{"b: go"},
			errs:    1,
		},
		{name: "all failed", sources: []inject.Source{failing(), failing()}, want: nil, errs: 2},
		{
			name: "nothing to add",
			sources: []inject.Source{inject.SourceFunc(func(context.Context, ai.Message) ([]ai.Part, error) {
				return nil, nil
			})},
			want: nil,
			errs: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var errs []error
			sess := open(t, memstore.New(), model(Script()), inject.Inject{
				Type:    "ctx",
				Sources: tt.sources,
				OnError: func(_ context.Context, err error) { errs = append(errs, err) },
			})
			send(t, sess, "go")
			st := sess.State()
			if len(errs) != tt.errs {
				t.Fatalf("%d errors, want %d", len(errs), tt.errs)
			}
			for _, err := range errs {
				if !errors.Is(err, errDown) {
					t.Fatalf("error %v does not wrap the source's", err)
				}
			}
			if tt.want == nil {
				assertMessages(t, st.Messages, "user: go")
				if n := len(st.Custom("ctx")); n != 0 {
					t.Fatalf("%d inject steps, want 0", n)
				}
				return
			}
			if len(st.Messages) != 2 || len(st.Custom("ctx")) != 1 {
				t.Fatalf("messages %q, %d inject steps; want one message after the input",
					texts(st.Messages), len(st.Custom("ctx")))
			}
			var got []string
			for _, p := range st.Messages[1].Content {
				got = append(got, p.Text)
			}
			if strings.Join(got, "|") != strings.Join(tt.want, "|") {
				t.Fatalf("parts %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNoSources(t *testing.T) {
	sess := open(t, memstore.New(), model(Script()), inject.Inject{})
	send(t, sess, "go")
	assertMessages(t, sess.State().Messages, "user: go")
}

func TestClock(t *testing.T) {
	now := func() time.Time { return time.Date(2026, 10, 29, 9, 2, 3, 0, time.FixedZone("UTC+8", 8*3600)) }
	tokyo := time.FixedZone("JST", 9*3600)
	tests := []struct {
		name  string
		clock inject.Clock
		want  string
	}{
		{name: "default", clock: inject.Clock{Now: now}, want: "Current time: 2026-10-29T01:02:03Z"},
		{
			name:  "layout and zone",
			clock: inject.Clock{Now: now, Layout: "Monday 2006-01-02 15:04 MST", Location: tokyo},
			want:  "Current time: Thursday 2026-10-29 10:02 JST",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parts, err := tt.clock.Context(t.Context(), ai.UserText("x"))
			if err != nil {
				t.Fatal(err)
			}
			if len(parts) != 1 || parts[0].Text != tt.want {
				t.Fatalf("parts = %+v, want %q", parts, tt.want)
			}
		})
	}
	parts, err := inject.Clock{}.Context(t.Context(), ai.UserText("x"))
	if err != nil || len(parts) != 1 || !strings.HasPrefix(parts[0].Text, "Current time: ") {
		t.Fatalf("zero Clock: %+v, %v", parts, err)
	}
}

// TestBranches checks that the context follows the branch: a message sent
// on a new branch gets its own, and checking out a message to answer it
// again adds fresh context.
func TestBranches(t *testing.T) {
	var calls atomic.Int32
	counted := inject.SourceFunc(func(_ context.Context, msg ai.Message) ([]ai.Part, error) {
		return []ai.Part{ai.TextPart("ctx " + strconv.Itoa(int(calls.Add(1))) + ": " + msg.Text())}, nil
	})
	store := memstore.New()
	sess := open(t, store, model(Script(Reply("answer"))), inject.Inject{Sources: []inject.Source{counted}})
	send(t, sess, "a")
	drain(t, sess)

	path, err := sess.Path(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	first := session.Turns(path)[0]

	if err := sess.Checkout(t.Context(), first.ParentID); err != nil {
		t.Fatal(err)
	}
	send(t, sess, "b")
	drain(t, sess)
	assertMessages(t, sess.State().Messages, "user: b", "user: ctx 2: b", "assistant: answer")
	if n := len(sess.State().Custom(inject.DefaultType)); n != 1 {
		t.Fatalf("%d inject steps on the new branch, want 1", n)
	}

	if err := sess.Checkout(t.Context(), first.ID); err != nil {
		t.Fatal(err)
	}
	drain(t, sess)
	assertMessages(t, sess.State().Messages, "user: a", "user: ctx 3: a", "assistant: answer")

	if err := sess.Checkout(t.Context(), first.EndID); err != nil {
		t.Fatal(err)
	}
	assertMessages(t, sess.State().Messages, "user: a", "user: ctx 1: a", "assistant: answer")
}

func TestRecoveryEquivalence(t *testing.T) {
	now := func() time.Time { return time.Date(2026, 10, 29, 1, 2, 3, 0, time.UTC) }
	scenarios := map[string]struct {
		responses []Response
		inputs    []session.Command
	}{
		"reply": {
			responses: []Response{Reply("hi")},
			inputs:    []session.Command{session.Send{ID: "u", Msg: ai.UserText("hello")}},
		},
		"tools": {
			responses: []Response{Calls("", Call("c1", "echo", `{"text":"x"}`)), Reply("done")},
			inputs:    []session.Command{session.Send{ID: "u", Msg: ai.UserText("hello")}},
		},
	}
	for name, sc := range scenarios {
		t.Run(name, func(t *testing.T) {
			CheckRecovery(t, Scenario{
				Extensions: func() []session.Extension {
					return []session.Extension{
						model(Script(sc.responses...), Echo("echo")),
						inject.Inject{Sources: []inject.Source{inject.Clock{Now: now}, about("ctx")}},
					}
				},
				Inputs: sc.inputs,
			})
		})
	}
}
