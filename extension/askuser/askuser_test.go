package askuser_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/approval"
	"github.com/xlanstar/harness/extension/askuser"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

var databases = askuser.Question{Text: "Which database?", Options: []string{"Postgres", "MySQL"}}

func ask(id string, q askuser.Question) ai.ToolCall { return Call(id, askuser.ToolName, q) }

func exts(m *Model) []session.Extension {
	return []session.Extension{
		ext(func(b *session.Builder) error {
			b.AddModel("m", m)
			return nil
		}),
		askuser.Tool{},
		approval.Gate{}, // asks nothing: the tool is read-only
	}
}

func open(t *testing.T, st session.Store, m *Model) *session.Session {
	t.Helper()
	sess, err := session.Open(t.Context(), st, "", exts(m)...)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func run(t *testing.T, sess *session.Session) agent.Event {
	t.Helper()
	evs, err := Drain(t.Context(), sess)
	if err != nil {
		t.Fatal(err)
	}
	return evs[len(evs)-1]
}

// start sends a message and runs until the question waits.
func start(t *testing.T, sess *session.Session) session.PendingCall {
	t.Helper()
	if err := sess.Do(t.Context(), session.Send{ID: "u", Msg: ai.UserText("set it up")}); err != nil {
		t.Fatal(err)
	}
	if ev := run(t, sess); ev.Reason != session.ReasonSuspended {
		t.Fatalf("last event = %v, want suspended", ev.Reason)
	}
	w := askuser.Waiting(sess.State())
	if len(w) != 1 {
		t.Fatalf("waiting = %+v", w)
	}
	return w[0]
}

// reply answers the waiting question with r and runs.
func reply(t *testing.T, sess *session.Session, r askuser.Reply) agent.Event {
	t.Helper()
	err := askuser.Answer(t.Context(), sess, func(context.Context, askuser.Question) (askuser.Reply, error) {
		return r, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return run(t, sess)
}

func result(t *testing.T, st session.State) ai.Message {
	t.Helper()
	for _, m := range st.Messages {
		if m.Role == ai.RoleTool {
			return m
		}
	}
	t.Fatal("no tool result")
	return ai.Message{}
}

func TestAnswer(t *testing.T) {
	tests := []struct {
		name   string
		q      askuser.Question
		reply  askuser.Reply
		result string
	}{
		{"option", databases, askuser.Reply{Answer: " postgres "}, "The user answered: Postgres"},
		{"free text", databases, askuser.Reply{Answer: "SQLite"}, "The user answered: SQLite"},
		{"no options", askuser.Question{Text: "Name?"}, askuser.Reply{Answer: "Ada"}, "The user answered: Ada"},
		{"declined", databases, askuser.Reply{Declined: true}, "The user declined to answer."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := Script(Calls("", ask("c1", tt.q)), Reply("ok"))
			st := memstore.New()
			start(t, open(t, st, m))

			// The question waits across a restart.
			sess := open(t, st, m)
			call := askuser.Waiting(sess.State())[0]
			if q := askuser.QuestionOf(call); q.Text != tt.q.Text || len(q.Options) != len(tt.q.Options) {
				t.Fatalf("question = %+v", q)
			}
			if ev := reply(t, sess, tt.reply); ev.Kind != agent.Done {
				t.Fatalf("last event = %v", ev.Kind)
			}
			if r := result(t, sess.State()); r.IsError || r.Text() != tt.result {
				t.Fatalf("result = %+v", r)
			}
		})
	}
}

func TestRefusedAnswerIsAskedAgain(t *testing.T) {
	q := databases
	q.OptionsOnly = true
	m := Script(Calls("", ask("c1", q)), Reply("ok"))
	sess := open(t, memstore.New(), m)
	start(t, sess)

	for _, answer := range []string{"SQLite", "  "} {
		if ev := reply(t, sess, askuser.Reply{Answer: answer}); ev.Reason != session.ReasonSuspended {
			t.Fatalf("%q: last event = %v, want suspended", answer, ev.Reason)
		}
		w := askuser.Waiting(sess.State())
		if len(w) != 1 || askuser.QuestionOf(w[0]).Rejected != answer {
			t.Fatalf("%q: waiting = %+v", answer, w)
		}
	}
	if ev := reply(t, sess, askuser.Reply{Answer: "mysql"}); ev.Kind != agent.Done {
		t.Fatalf("last event = %v", ev.Kind)
	}
	if r := result(t, sess.State()); r.Text() != "The user answered: MySQL" {
		t.Fatalf("result = %+v", r)
	}
}

func TestInvalidPayload(t *testing.T) {
	m := Script(Calls("", ask("c1", databases)), Reply("ok"))
	sess := open(t, memstore.New(), m)
	call := start(t, sess)
	if err := sess.Do(t.Context(), session.Resume{CallID: call.CallID, Payload: json.RawMessage(`"Postgres"`)}); err != nil {
		t.Fatal(err)
	}
	run(t, sess)
	if r := result(t, sess.State()); !r.IsError {
		t.Fatalf("result = %+v", r)
	}
}

func TestAnswerStopsOnError(t *testing.T) {
	m := Script(Calls("", ask("c1", databases), ask("c2", databases)), Reply("ok"))
	sess := open(t, memstore.New(), m)
	if err := sess.Do(t.Context(), session.Send{ID: "u", Msg: ai.UserText("go")}); err != nil {
		t.Fatal(err)
	}
	run(t, sess)
	errQuit := errors.New("quit")
	asked := 0
	err := askuser.Answer(t.Context(), sess, func(context.Context, askuser.Question) (askuser.Reply, error) {
		asked++
		if asked == 2 {
			return askuser.Reply{}, errQuit
		}
		return askuser.Reply{Answer: "MySQL"}, nil
	})
	if !errors.Is(err, errQuit) {
		t.Fatalf("Answer = %v", err)
	}
	if w := askuser.Waiting(sess.State()); len(w) != 1 || w[0].CallID != "c2" {
		t.Fatalf("waiting = %+v", w)
	}
}

func TestMatch(t *testing.T) {
	only := databases
	only.OptionsOnly = true
	tests := []struct {
		q      askuser.Question
		text   string
		want   string
		wantOK bool
	}{
		{databases, "MYSQL", "MySQL", true},
		{databases, " other ", "other", true},
		{databases, "", "", false},
		{only, "Postgres", "Postgres", true},
		{only, "other", "", false},
		{askuser.Question{OptionsOnly: true}, "anything", "anything", true},
	}
	for _, tt := range tests {
		if got, ok := tt.q.Match(tt.text); got != tt.want || ok != tt.wantOK {
			t.Errorf("%+v.Match(%q) = %q, %v; want %q, %v", tt.q, tt.text, got, ok, tt.want, tt.wantOK)
		}
	}
}

func TestRecoveryEquivalence(t *testing.T) {
	q := databases
	q.OptionsOnly = true
	newExts := func() []session.Extension {
		return exts(Script(Calls("", ask("c1", q), ask("c2", databases)), Reply("ok")))
	}
	// Up to the pause.
	CheckRecovery(t, Scenario{
		Extensions: newExts,
		Inputs:     []session.Command{session.Send{ID: "u", Msg: ai.UserText("go")}},
	})

	st := memstore.New()
	sess, err := session.Open(t.Context(), st, "", newExts()...)
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Do(t.Context(), session.Send{ID: "u", Msg: ai.UserText("go")}); err != nil {
		t.Fatal(err)
	}
	run(t, sess)
	w := askuser.Waiting(sess.State())
	paused, err := st.Steps(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Both answered.
	CheckRecovery(t, Scenario{
		Extensions: newExts,
		Seed:       paused,
		Inputs: []session.Command{
			askuser.Respond(w[0], askuser.Reply{Answer: "MySQL"}),
			askuser.Respond(w[1], askuser.Reply{Declined: true}),
		},
	})
	// A refused answer to c1 suspends it again; c2 is answered. The
	// refused answer is seeded: re-applied after a crash, it would answer
	// the new pause.
	if err := sess.Do(t.Context(), askuser.Respond(w[0], askuser.Reply{Answer: "SQLite"})); err != nil {
		t.Fatal(err)
	}
	refused, err := st.Steps(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	CheckRecovery(t, Scenario{
		Extensions: newExts,
		Seed:       refused,
		Inputs:     []session.Command{askuser.Respond(w[1], askuser.Reply{Answer: "Postgres"})},
	})
}
