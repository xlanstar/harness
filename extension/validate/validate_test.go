package validate_test

import (
	"strings"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/validate"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

func exts(m *Model, v validate.Reply) []session.Extension {
	return []session.Extension{
		ext(func(b *session.Builder) error {
			b.AddModel("m", m)
			b.AddTool(Echo("echo"))
			return nil
		}),
		v,
	}
}

// cut answers with text cut at the output limit.
func cut(text string) Response {
	return func(ai.ChatRequest) (ai.Message, error) {
		msg := ai.AssistantText(text)
		msg.StopReason = ai.StopLength
		return msg, nil
	}
}

// emptyThen answers with only thinking until the user's message has been
// followed by n retry prompts, then with text. The empty replies are
// omitted from the context, so every retry gets this response again.
func emptyThen(n int, text string) Response {
	return func(req ai.ChatRequest) (ai.Message, error) {
		var retries int
		for i, m := range req.Messages {
			if m.Role != ai.RoleUser {
				continue
			}
			if !strings.Contains(m.Text(), "reply was empty") {
				retries = 0 // a new turn
				continue
			}
			retries++
			if prev := req.Messages[i-1]; prev.Role == ai.RoleAssistant && prev.Text() == "" {
				return ai.Message{}, stringError("the empty reply was sent back")
			}
		}
		if retries >= n {
			return ai.AssistantText(text), nil
		}
		return ai.Message{
			Role:       ai.RoleAssistant,
			Content:    []ai.Part{{Type: ai.PartThinking, Text: "hmm", Signature: "sig"}},
			StopReason: ai.StopEnd,
		}, nil
	}
}

type stringError string

func (e stringError) Error() string { return string(e) }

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

func open(t *testing.T, m *Model, v validate.Reply) *session.Session {
	t.Helper()
	sess, err := session.Open(t.Context(), memstore.New(), "", exts(m, v)...)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func countPrompts(st session.State, substr string) int {
	var n int
	for _, m := range st.Messages {
		if m.Role == ai.RoleUser && strings.Contains(m.Text(), substr) {
			n++
		}
	}
	return n
}

func TestCutReply(t *testing.T) {
	tests := []struct {
		name      string
		v         validate.Reply
		responses []Response
		reason    string
		continues int
	}{
		{
			name:      "ends",
			v:         validate.Reply{},
			responses: []Response{cut("Once upon")},
			reason:    validate.ReasonLength,
			continues: 0,
		},
		{
			name:      "continues",
			v:         validate.Reply{MaxContinues: 2},
			responses: []Response{cut("Once upon"), Reply(" a time.")},
			reason:    agent.ReasonStop,
			continues: 1,
		},
		{
			name:      "gives up",
			v:         validate.Reply{MaxContinues: 2},
			responses: []Response{cut("a"), cut("b"), cut("c")},
			reason:    validate.ReasonLength,
			continues: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sess := open(t, Script(tt.responses...), tt.v)
			if ev := turn(t, sess, "u"); ev.Kind != agent.EventDone || ev.Reason != tt.reason {
				t.Fatalf("last event = %v %q, want done %q", ev.Kind, ev.Reason, tt.reason)
			}
			if n := countPrompts(sess.State(), "cut off"); n != tt.continues {
				t.Fatalf("%d continue prompts, want %d", n, tt.continues)
			}
		})
	}
}

func TestCutToolCallIsNotChecked(t *testing.T) {
	calls := func(req ai.ChatRequest) (ai.Message, error) {
		msg, err := Calls("", Call("c1", "echo", `{"text":"hi"}`))(req)
		msg.StopReason = ai.StopLength
		return msg, err
	}
	sess := open(t, Script(calls, Reply("done")), validate.Reply{})
	if ev := turn(t, sess, "u"); ev.Reason != agent.ReasonStop || ev.Text != "done" {
		t.Fatalf("last event = %q %q", ev.Reason, ev.Text)
	}
}

func TestEmptyReply(t *testing.T) {
	tests := []struct {
		name    string
		v       validate.Reply
		empties int
		reason  string
		retries int
	}{
		{name: "retried", v: validate.Reply{}, empties: 1, reason: agent.ReasonStop, retries: 1},
		{
			name:    "default limit",
			v:       validate.Reply{},
			empties: 5,
			reason:  validate.ReasonEmpty,
			retries: validate.DefaultMaxEmpty,
		},
		{name: "limit", v: validate.Reply{MaxEmpty: 3}, empties: 3, reason: agent.ReasonStop, retries: 3},
		{name: "no retries", v: validate.Reply{MaxEmpty: -1}, empties: 1, reason: validate.ReasonEmpty, retries: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := Script(emptyThen(tt.empties, "hello"))
			sess := open(t, m, tt.v)
			ev := turn(t, sess, "u")
			if ev.Kind != agent.EventDone || ev.Reason != tt.reason {
				t.Fatalf("last event = %v %q, want done %q", ev.Kind, ev.Reason, tt.reason)
			}
			st := sess.State()
			if n := countPrompts(st, "reply was empty"); n != tt.retries {
				t.Fatalf("%d retries, want %d", n, tt.retries)
			}
			if len(m.Requests()) != tt.retries+1 {
				t.Fatalf("%d model calls, want %d", len(m.Requests()), tt.retries+1)
			}
			if tt.reason == agent.ReasonStop && st.LastAnswer() != "hello" {
				t.Fatalf("answer = %q", st.LastAnswer())
			}
		})
	}
}

func TestEmptyCountStartsAgainEachTurn(t *testing.T) {
	m := &Model{Responses: []Response{emptyThen(9, ""), emptyThen(1, "hello")}}
	sess := open(t, m, validate.Reply{MaxEmpty: 1})
	if ev := turn(t, sess, "u1"); ev.Reason != validate.ReasonEmpty {
		t.Fatalf("first turn: reason = %q", ev.Reason)
	}
	// The empty reply that ended the first turn stays in the context, so
	// the second turn gets the second response.
	if ev := turn(t, sess, "u2"); ev.Reason != agent.ReasonStop || ev.Text != "hello" {
		t.Fatalf("second turn: %q %q", ev.Reason, ev.Text)
	}
}

func TestRecoveryEquivalence(t *testing.T) {
	scenarios := map[string]func() []session.Extension{
		"empty retried": func() []session.Extension {
			return exts(Script(emptyThen(2, "hello")), validate.Reply{})
		},
		"empty gives up": func() []session.Extension {
			return exts(Script(emptyThen(9, "")), validate.Reply{})
		},
		"cut continued": func() []session.Extension {
			return exts(Script(cut("a"), cut("b"), Reply("c")), validate.Reply{MaxContinues: 3})
		},
	}
	for name, newExts := range scenarios {
		t.Run(name, func(t *testing.T) {
			CheckRecovery(t, Scenario{
				Extensions: newExts,
				Inputs:     []session.Command{session.Send{ID: "u", Msg: ai.UserText("go")}},
			})
		})
	}
}
