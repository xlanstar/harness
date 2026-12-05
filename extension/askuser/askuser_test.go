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
		{
			name:   "option",
			q:      databases,
			reply:  askuser.Reply{Answer: " postgres "},
			result: "The user answered: Postgres",
		},
		{
			name:   "free text",
			q:      databases,
			reply:  askuser.Reply{Answer: "SQLite"},
			result: "The user answered: SQLite",
		},
		{
			name:   "no options",
			q:      askuser.Question{Text: "Name?"},
			reply:  askuser.Reply{Answer: "Ada"},
			result: "The user answered: Ada",
		},
		{
			name:   "declined",
			q:      databases,
			reply:  askuser.Reply{Declined: true},
			result: "The user declined to answer.",
		},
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
			if ev := reply(t, sess, tt.reply); ev.Kind != agent.EventDone {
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
	if ev := reply(t, sess, askuser.Reply{Answer: "mysql"}); ev.Kind != agent.EventDone {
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
	resume := session.Resume{CallID: call.CallID, Payload: json.RawMessage(`"Postgres"`)}
	if err := sess.Do(t.Context(), resume); err != nil {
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
	var asked int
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

// startMixed runs until a question (c1, c3) and a call waiting for
// approval (c2) are suspended.
func startMixed(t *testing.T) *session.Session {
	t.Helper()
	write := Echo("write")
	write.ToolSpec.Annotations = agent.Annotations{} // may change things: needs approval
	m := Script(
		Calls("",
			ask("c1", databases),
			Call("c2", "write", `{"text":"x"}`),
			ask("c3", askuser.Question{Text: "Name?"}),
		),
		Reply("ok"),
	)
	tools := ext(func(b *session.Builder) error {
		b.AddTool(write)
		return nil
	})
	sess, err := session.Open(t.Context(), memstore.New(), "", append(exts(m), tools)...)
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Do(t.Context(), session.Send{ID: "u", Msg: ai.UserText("go")}); err != nil {
		t.Fatal(err)
	}
	if ev := run(t, sess); ev.Reason != session.ReasonSuspended || len(ev.Pending) != 3 {
		t.Fatalf("last event = %+v, want three calls suspended", ev)
	}
	return sess
}

func TestQuestions(t *testing.T) {
	sess := startMixed(t)
	got := askuser.Questions(sess.State())
	if len(got) != 2 || got[0].CallID != "c1" || got[0].Text != databases.Text || len(got[0].Options) != 2 ||
		got[1].CallID != "c3" || got[1].Text != "Name?" {
		t.Fatalf("Questions = %+v, want c1 and c3 without the approval", got)
	}
	cmd, err := askuser.RespondTo(sess.State(), "c1", askuser.Reply{Answer: "MySQL"})
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Do(t.Context(), cmd); err != nil {
		t.Fatal(err)
	}
	if got := askuser.Questions(sess.State()); len(got) != 1 || got[0].CallID != "c3" {
		t.Fatalf("Questions after answering c1 = %+v", got)
	}
}

func TestRespondTo(t *testing.T) {
	sess := startMixed(t)
	for _, id := range []string{"c2", "unknown", ""} {
		_, err := askuser.RespondTo(sess.State(), id, askuser.Reply{Answer: "MySQL"})
		if !errors.Is(err, askuser.ErrNotWaiting) {
			t.Fatalf("RespondTo(%q) err = %v, want ErrNotWaiting", id, err)
		}
	}
	cmd, err := askuser.RespondTo(sess.State(), "c1", askuser.Reply{Answer: "MySQL"})
	if err != nil {
		t.Fatal(err)
	}
	if resume, ok := cmd.(session.Resume); !ok || resume.CallID != "c1" {
		t.Fatalf("RespondTo = %#v, want a Resume of c1", cmd)
	}
	if err := sess.Do(t.Context(), cmd); err != nil {
		t.Fatal(err)
	}
	_, err = askuser.RespondTo(sess.State(), "c1", askuser.Reply{Answer: "Postgres"})
	if !errors.Is(err, askuser.ErrNotWaiting) {
		t.Fatalf("RespondTo an answered call: err = %v, want ErrNotWaiting", err)
	}
	cmd, err = askuser.RespondTo(sess.State(), "c3", askuser.Reply{Answer: "Ada"})
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Do(t.Context(), cmd); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range approval.Respond(approval.Waiting(sess.State())[0], approval.Decision{Approved: true}) {
		if err := sess.Do(t.Context(), cmd); err != nil {
			t.Fatal(err)
		}
	}
	if ev := run(t, sess); ev.Kind != agent.EventDone || ev.Reason == session.ReasonSuspended {
		t.Fatalf("last event = %+v, want the turn answered", ev)
	}
	want := map[string]string{"c1": "The user answered: MySQL", "c2": "x", "c3": "The user answered: Ada"}
	results := sess.State().ToolResults()
	if len(results) != 3 {
		t.Fatalf("%d results, want 3", len(results))
	}
	for _, r := range results {
		if r.Text() != want[r.CallID] {
			t.Errorf("result of %s = %q, want %q", r.CallID, r.Text(), want[r.CallID])
		}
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
		{q: databases, text: "MYSQL", want: "MySQL", wantOK: true},
		{q: databases, text: " other ", want: "other", wantOK: true},
		{q: databases, text: "", want: "", wantOK: false},
		{q: only, text: "Postgres", want: "Postgres", wantOK: true},
		{q: only, text: "other", want: "", wantOK: false},
		{q: askuser.Question{OptionsOnly: true}, text: "anything", want: "anything", wantOK: true},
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
