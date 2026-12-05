package session_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

func TestModeText(t *testing.T) {
	tests := []struct {
		name string
		mode session.Mode
		text string
	}{
		{name: "prompt", mode: session.ModePrompt, text: "prompt"},
		{name: "steer", mode: session.ModeSteer, text: "steer"},
		{name: "follow up", mode: session.ModeFollowUp, text: "follow_up"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.mode.String(); got != tt.text {
				t.Errorf("String() = %q, want %q", got, tt.text)
			}
			encoded, err := json.Marshal(tt.mode)
			if err != nil || string(encoded) != `"`+tt.text+`"` {
				t.Fatalf("json.Marshal = %s, %v", encoded, err)
			}
			var decoded session.Mode
			if err := json.Unmarshal(encoded, &decoded); err != nil || decoded != tt.mode {
				t.Fatalf("json.Unmarshal(%s) = %v, %v", encoded, decoded, err)
			}
		})
	}
}

func TestModeTextUnknown(t *testing.T) {
	unknown := session.Mode(7)
	if got := unknown.String(); got != "Mode(7)" {
		t.Errorf("String() = %q", got)
	}
	if text, err := unknown.MarshalText(); err == nil {
		t.Errorf("MarshalText() = %q, want an error", text)
	}
	for _, text := range []string{"", "Steer", "follow-up", "7"} {
		var m session.Mode
		if err := m.UnmarshalText([]byte(text)); err == nil {
			t.Errorf("UnmarshalText(%q) = %v, want an error", text, m)
		}
	}
}

func TestSteerAndFollowUp(t *testing.T) {
	var sess *session.Session
	var once sync.Once
	tool := Tool{
		ToolSpec: agent.ToolSpec{Name: "work", Annotations: agent.Annotations{ReadOnly: true}},
		Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
			once.Do(func() {
				followUp := session.Send{ID: "f", Msg: ai.UserText("after that, summarize"), Mode: session.ModeFollowUp}
				_ = sess.Do(ctx, followUp)
				_ = sess.Do(ctx, session.Send{ID: "s", Msg: ai.UserText("also check X"), Mode: session.ModeSteer})
			})
			return agent.TextResult("worked")
		},
	}
	m := Script(Calls("", Call("c1", "work", `{}`)), Reply("checked X"), Reply("summary"))
	sess = open(t, memstore.New(), model(m), tools(tool))
	do(t, sess, send("u", "start"))
	evs := drain(t, sess)
	if e := last(evs); e.Text != "summary" {
		t.Fatalf("last = %+v", e)
	}
	got := roles(sess.State().Messages)
	if got != "system,user,assistant,tool,user,assistant,user,assistant" {
		t.Fatalf("roles = %s", got)
	}
	msgs := sess.State().Messages
	if msgs[4].Text() != "also check X" || msgs[6].Text() != "after that, summarize" {
		t.Fatalf("order: %q %q", msgs[4].Text(), msgs[6].Text())
	}
}

func TestStateIsSent(t *testing.T) {
	handle := ext(func(b *session.Builder) error {
		b.OnInput(func(_ context.Context, in session.Input) session.InputAction {
			return session.InputAction{Handled: in.Msg.Text() == "/cmd"}
		})
		return nil
	})
	sess := open(t, memstore.New(), model(Script()), handle)
	do(t, sess, send("u", "hi"), send("h", "/cmd"), session.Send{Msg: ai.UserText("no id")})
	st := sess.State()
	if !st.IsSent("u") {
		t.Fatal("IsSent(u) = false")
	}
	if st.IsSent("h") || st.IsSent("other") || st.IsSent("") {
		t.Fatal("IsSent reports a message that was not written")
	}
}

// rejectOnInput attaches cmd to every Send whose text contains "bad".
func rejectOnInput(cmd session.Command) session.Extension {
	return ext(func(b *session.Builder) error {
		b.OnInput(func(ctx context.Context, in session.Input) session.InputAction {
			if !strings.Contains(in.Msg.Text(), "bad") {
				return session.InputAction{}
			}
			return session.InputAction{Commands: []session.Command{session.AppendCustom{Type: "ok"}, cmd}}
		})
		return nil
	})
}

func TestOnInputInvalidCommand(t *testing.T) {
	for _, bad := range []session.Command{session.Resume{CallID: "c"}, session.Continue{}, session.End{}} {
		// Idle: Do fails and nothing is written.
		st := memstore.New()
		sess := open(t, st, model(Script()), rejectOnInput(bad))
		if err := sess.Do(context.Background(), send("u", "bad")); !errors.Is(err, session.ErrNotAllowed) {
			t.Fatalf("%T: Do err = %v", bad, err)
		}
		if st.Len() != 0 {
			t.Fatalf("%T: steps written: %s", bad, kinds(t, st))
		}

		// During a Run: the Run ends with the error, the message is not written.
		var once sync.Once
		tool := Tool{
			ToolSpec: agent.ToolSpec{Name: "work", Annotations: agent.Annotations{ReadOnly: true}},
			Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
				once.Do(func() {
					_ = sess.Do(ctx, session.Send{ID: "f", Msg: ai.UserText("bad"), Mode: session.ModeFollowUp})
				})
				return agent.TextResult("worked")
			},
		}
		m := Script(Calls("", Call("c1", "work", `{}`)), Reply("done"), Reply("unused"))
		sess = open(t, memstore.New(), model(m), tools(tool), rejectOnInput(bad))
		do(t, sess, send("u", "start"))
		if _, err := Drain(context.Background(), sess); !errors.Is(err, session.ErrNotAllowed) {
			t.Fatalf("%T: run err = %v", bad, err)
		}
		if got := roles(sess.State().Messages); got != "system,user,assistant,tool,assistant" {
			t.Fatalf("%T: roles = %s", bad, got)
		}
	}
}
