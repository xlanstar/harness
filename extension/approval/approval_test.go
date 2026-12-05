package approval_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/approval"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

// rm is a destructive, replay-safe tool counting its runs.
func rm(runs *atomic.Int32) Tool {
	return Tool{
		ToolSpec: agent.ToolSpec{
			Name:        "rm",
			Schema:      json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
			Annotations: agent.Annotations{Destructive: true},
			Replay:      agent.ReplaySafe,
		},
		Fn: func(context.Context, json.RawMessage) agent.Result {
			if runs != nil {
				runs.Add(1)
			}
			return agent.TextResult("removed")
		},
	}
}

func exts(m *Model, runs *atomic.Int32) []session.Extension {
	return []session.Extension{
		ext(func(b *session.Builder) error {
			b.AddModel("m", m)
			b.AddTool(Echo("echo"))
			b.AddTool(rm(runs))
			return nil
		}),
		approval.Gate{},
	}
}

func open(t *testing.T, st session.Store, extensions ...session.Extension) *session.Session {
	t.Helper()
	sess, err := session.Open(t.Context(), st, "", extensions...)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

// turn sends text and runs until the turn ends or pauses.
func turn(t *testing.T, sess *session.Session, id, text string) agent.Event {
	t.Helper()
	if err := sess.Do(t.Context(), session.Send{ID: id, Msg: ai.UserText(text)}); err != nil {
		t.Fatal(err)
	}
	return run(t, sess)
}

func run(t *testing.T, sess *session.Session) agent.Event {
	t.Helper()
	evs, err := Drain(t.Context(), sess)
	if err != nil {
		t.Fatal(err)
	}
	return evs[len(evs)-1]
}

// results returns the tool results by call ID.
func results(st session.State) map[string]ai.Message {
	out := map[string]ai.Message{}
	for _, m := range st.Messages {
		if m.Role == ai.RoleTool {
			out[m.ToolCallID] = m
		}
	}
	return out
}

func failIfAsked(t *testing.T) approval.AskFunc {
	return func(_ context.Context, call session.PendingCall) (approval.Decision, error) {
		t.Errorf("asked about %s", call.CallID)
		return approval.Decision{}, nil
	}
}

func TestReadOnlyRunsAtOnce(t *testing.T) {
	m := Script(Calls("", Call("c1", "echo", `{"text":"hi"}`)), Reply("done"))
	sess := open(t, memstore.New(), exts(m, nil)...)
	if ev := turn(t, sess, "u", "go"); ev.Kind != agent.EventDone {
		t.Fatalf("last event = %v", ev.Kind)
	}
}

func TestDeclineAndApprove(t *testing.T) {
	var runs atomic.Int32
	m := Script(Calls("", Call("c1", "rm", `{"path":"a"}`), Call("c2", "rm", `{"path":"b"}`)), Reply("done"))
	sess := open(t, memstore.New(), exts(m, &runs)...)
	if ev := turn(t, sess, "u", "go"); ev.Reason != session.ReasonSuspended {
		t.Fatalf("last event = %v, want suspended", ev.Reason)
	}
	if w := approval.Waiting(sess.State()); len(w) != 2 || w[0].Layer != approval.Name {
		t.Fatalf("waiting = %+v", w)
	}
	declineC1 := func(_ context.Context, call session.PendingCall) (approval.Decision, error) {
		if call.CallID == "c1" {
			return approval.Decision{Reason: "keep a"}, nil
		}
		return approval.Decision{Approved: true}, nil
	}
	if err := approval.Answer(t.Context(), sess, declineC1); err != nil {
		t.Fatal(err)
	}
	if len(approval.Waiting(sess.State())) != 0 {
		t.Fatal("calls still waiting after Answer")
	}
	if ev := run(t, sess); ev.Kind != agent.EventDone {
		t.Fatalf("last event = %v", ev.Kind)
	}
	res := results(sess.State())
	if r := res["c1"]; !r.IsError || !strings.Contains(r.Text(), "keep a") {
		t.Fatalf("c1 = %+v", r)
	}
	if r := res["c2"]; r.IsError || runs.Load() != 1 {
		t.Fatalf("c2 = %+v, runs = %d", r, runs.Load())
	}
	if approval.IsAllowed(sess.State(), "rm") {
		t.Fatal("rm allowed without Always")
	}
}

func TestAlways(t *testing.T) {
	var runs atomic.Int32
	m := Script(
		Calls("", Call("c1", "rm", `{"path":"a"}`), Call("c2", "rm", `{"path":"b"}`)),
		Reply("done"),
		Calls("", Call("c3", "rm", `{"path":"c"}`)),
		Reply("done again"),
	)
	st := memstore.New()
	sess := open(t, st, exts(m, &runs)...)
	turn(t, sess, "u1", "go")
	var asked int
	err := approval.Answer(t.Context(), sess, func(context.Context, session.PendingCall) (approval.Decision, error) {
		asked++
		return approval.Decision{Always: true}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if asked != 1 {
		t.Fatalf("asked %d times; the second call of the batch is allowed by the first answer", asked)
	}
	run(t, sess)
	if !approval.IsAllowed(sess.State(), "rm") {
		t.Fatal("rm not allowed")
	}
	// Later calls run at once, also after a restart.
	sess = open(t, st, exts(m, &runs)...)
	if ev := turn(t, sess, "u2", "again"); ev.Kind != agent.EventDone {
		t.Fatalf("last event = %v", ev.Kind)
	}
	if runs.Load() != 3 {
		t.Fatalf("runs = %d", runs.Load())
	}
}

func TestRespondTo(t *testing.T) {
	var runs atomic.Int32
	// wait suspends itself, as a tool waiting for something else does.
	wait := Tool{
		ToolSpec: agent.ToolSpec{Name: "wait", Annotations: agent.Annotations{ReadOnly: true}, Replay: agent.ReplaySafe},
		Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
			if _, ok := agent.ResumeFrom(ctx); ok {
				return agent.TextResult("waited")
			}
			return agent.Result{Suspend: &agent.Suspend{Reason: "waiting"}}
		},
	}
	m := Script(Calls("", Call("c1", "rm", `{"path":"a"}`), Call("c2", "wait", `{}`)), Reply("done"))
	sess := open(t, memstore.New(), append(exts(m, &runs), ext(func(b *session.Builder) error {
		b.AddTool(wait)
		return nil
	}))...)
	if ev := turn(t, sess, "u", "go"); ev.Reason != session.ReasonSuspended || len(ev.Pending) != 2 {
		t.Fatalf("last event = %+v, want two calls suspended", ev)
	}
	for _, id := range []string{"c2", "unknown", ""} {
		_, err := approval.RespondTo(sess.State(), id, approval.Decision{Approved: true})
		if !errors.Is(err, approval.ErrNotWaiting) {
			t.Fatalf("RespondTo(%q) err = %v, want ErrNotWaiting", id, err)
		}
	}
	cmds, err := approval.RespondTo(sess.State(), "c1", approval.Decision{Always: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(cmds) != 2 {
		t.Fatalf("RespondTo = %#v, want the allowance and the Resume", cmds)
	}
	if resume, ok := cmds[1].(session.Resume); !ok || resume.CallID != "c1" {
		t.Fatalf("RespondTo = %#v, want a Resume of c1 last", cmds)
	}
	for _, cmd := range cmds {
		if err := sess.Do(t.Context(), cmd); err != nil {
			t.Fatal(err)
		}
	}
	if !approval.IsAllowed(sess.State(), "rm") {
		t.Fatal("rm not allowed")
	}
	if _, err := approval.RespondTo(sess.State(), "c1", approval.Decision{}); !errors.Is(err, approval.ErrNotWaiting) {
		t.Fatalf("RespondTo an answered call: err = %v, want ErrNotWaiting", err)
	}
	if err := sess.Do(t.Context(), session.Resume{CallID: "c2"}); err != nil {
		t.Fatal(err)
	}
	if ev := run(t, sess); ev.Reason == session.ReasonSuspended || runs.Load() != 1 {
		t.Fatalf("last event = %+v, runs = %d; want the turn answered and rm run once", ev, runs.Load())
	}
}

func TestAnswerAfterCrashBetweenAllowAndResume(t *testing.T) {
	m := Script(Calls("", Call("c1", "rm", `{}`)), Reply("done"))
	base := memstore.New()
	turn(t, open(t, base, exts(m, nil)...), "u", "go")

	// The allowance is written, the Resume is not.
	sess := open(t, &CrashStore{Store: base, Limit: 1}, exts(m, nil)...)
	err := approval.Answer(t.Context(), sess, func(context.Context, session.PendingCall) (approval.Decision, error) {
		return approval.Decision{Always: true}, nil
	})
	if !errors.Is(err, ErrCrash) {
		t.Fatalf("Answer = %v, want a crash", err)
	}

	sess = open(t, base, exts(m, nil)...)
	if len(approval.Waiting(sess.State())) != 1 {
		t.Fatal("the call is not waiting after the crash")
	}
	if err := approval.Answer(t.Context(), sess, failIfAsked(t)); err != nil {
		t.Fatal(err)
	}
	if ev := run(t, sess); ev.Kind != agent.EventDone {
		t.Fatalf("last event = %v", ev.Kind)
	}
	if r := results(sess.State())["c1"]; r.IsError {
		t.Fatalf("c1 = %+v", r)
	}
}

func TestInvalidPayload(t *testing.T) {
	m := Script(Calls("", Call("c1", "rm", `{}`)), Reply("done"))
	sess := open(t, memstore.New(), exts(m, nil)...)
	turn(t, sess, "u", "go")
	if err := sess.Do(t.Context(), session.Resume{CallID: "c1", Payload: json.RawMessage(`"yes"`)}); err != nil {
		t.Fatal(err)
	}
	run(t, sess)
	if r := results(sess.State())["c1"]; !r.IsError || !strings.Contains(r.Text(), "invalid approval payload") {
		t.Fatalf("c1 = %+v", r)
	}
}

func TestNeeds(t *testing.T) {
	notReadOnly := approval.Gate{Needs: func(s agent.ToolSpec) bool { return !s.Annotations.ReadOnly }}
	fetch := agent.ToolSpec{Name: "fetch", Annotations: agent.Annotations{ReadOnly: true, OpenWorld: true}}
	if !(approval.Gate{}).Requires(fetch) {
		t.Fatal("default: an open-world tool needs approval")
	}
	if notReadOnly.Requires(fetch) {
		t.Fatal("Needs is not used")
	}
	if (approval.Gate{}).Requires(Echo("echo").ToolSpec) {
		t.Fatal("default: a read-only, closed-world tool needs approval")
	}
}

func TestRecoveryEquivalence(t *testing.T) {
	newExts := func() []session.Extension {
		m := Script(Calls("", Call("c1", "rm", `{"path":"a"}`), Call("c2", "rm", `{"path":"b"}`)), Reply("done"))
		return exts(m, nil)
	}
	// Up to the pause.
	CheckRecovery(t, Scenario{
		Extensions: newExts,
		Inputs:     []session.Command{session.Send{ID: "u", Msg: ai.UserText("go")}},
	})

	// From the pause, with rm allowed always: the allowance wins over the
	// answer to c2.
	st := memstore.New()
	sess := open(t, st, newExts()...)
	turn(t, sess, "u", "go")
	waiting := approval.Waiting(sess.State())
	if err := sess.Do(t.Context(), approval.Allow("rm")); err != nil {
		t.Fatal(err)
	}
	seed, err := st.Steps(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	CheckRecovery(t, Scenario{
		Extensions: newExts,
		Seed:       seed,
		Inputs: []session.Command{
			session.Resume{CallID: waiting[0].CallID, Payload: agent.JSON(approval.Decision{Always: true})},
			session.Resume{CallID: waiting[1].CallID, Payload: agent.JSON(approval.Decision{Reason: "no"})},
		},
	})
}
