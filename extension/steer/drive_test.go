package steer_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/xlanstar/harness/agent"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/steer"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

// driven is what a Drive yielded.
type driven struct {
	events      []agent.Event
	delivered   []string       // message IDs, in the order Drive reported them
	deliveredAt map[string]int // message ID: the number of events yielded before it was reported
	err         error
}

// dones returns the reasons of the Done events, one per Run.
func (d driven) dones() []string {
	var reasons []string
	for _, ev := range d.events {
		if ev.Kind == agent.EventDone {
			reasons = append(reasons, ev.Reason)
		}
	}
	return reasons
}

// drive ranges over Drive, calling onEvent for each event until it returns
// false.
func drive(t *testing.T, q *steer.Queue, sess *session.Session, onEvent func(agent.Event) bool) driven {
	t.Helper()
	d := driven{deliveredAt: map[string]int{}}
	report := func(msgs []steer.Message) {
		for _, m := range msgs {
			if slices.Contains(d.delivered, m.ID) {
				t.Errorf("%s delivered twice", m.ID)
			}
			d.deliveredAt[m.ID] = len(d.events)
		}
		d.delivered = append(d.delivered, ids(msgs)...)
	}
	for ev, err := range steer.Drive(t.Context(), q, sess, report) {
		if d.err != nil {
			t.Fatalf("yielded %v after the error %v", ev.Kind, d.err)
		}
		if err != nil {
			d.err = err
			continue
		}
		d.events = append(d.events, ev)
		if onEvent != nil && !onEvent(ev) {
			break
		}
	}
	return d
}

// suspendGate suspends every call until it is resumed.
var suspendGate = ext(func(b *session.Builder) error {
	b.ToolGate(func(ctx context.Context, _ agent.Call) agent.Verdict {
		if _, ok := agent.ResumeFrom(ctx); ok {
			return agent.Allow()
		}
		return agent.Verdict{Suspend: &agent.Suspend{Reason: "approval"}}
	})
	return nil
})

// TestDrivePushWhileStreaming pushes a follow-up while the reply streams:
// the same Run answers it, at its last safe point.
func TestDrivePushWhileStreaming(t *testing.T) {
	q := &steer.Queue{}
	release := make(chan struct{})
	m := Script(Gate(release, Reply("first")), Reply("second"))
	sess := open(t, memstore.New(), agentExt(m), q)
	push(t, q, msg("u", "go", session.ModePrompt))
	var isPushed bool
	d := drive(t, q, sess, func(ev agent.Event) bool {
		if ev.Kind == agent.EventTextDelta && !isPushed {
			isPushed = true
			push(t, q, msg("f", "more", session.ModeFollowUp))
			close(release)
		}
		return true
	})
	if d.err != nil {
		t.Fatal(d.err)
	}
	if got := d.dones(); !slices.Equal(got, []string{agent.ReasonStop}) {
		t.Fatalf("Done reasons %v, want one Run", got)
	}
	if got := strings.Join(d.delivered, ","); got != "u,f" {
		t.Fatalf("delivered %s, want u,f", got)
	}
	want := "user:go\nassistant:first\nuser:more\nassistant:second"
	if got := transcript(sess.State()); got != want {
		t.Fatalf("transcript:\n%s\nwant:\n%s", got, want)
	}
}

// TestDriveLateMessage pushes a message after the Run's last safe point:
// Drive answers it with a second Run.
func TestDriveLateMessage(t *testing.T) {
	q := &steer.Queue{}
	m := Script(Reply("first"), Reply("second"))
	sess := open(t, memstore.New(), agentExt(m), q)
	push(t, q, msg("u", "go", session.ModePrompt))
	var isPushed bool
	d := drive(t, q, sess, func(ev agent.Event) bool {
		if ev.Kind == agent.EventStepAppended && ev.StepKind == string(session.KindSettled) && !isPushed {
			isPushed = true
			push(t, q, msg("late", "and then?", session.ModeSteer))
		}
		return true
	})
	if d.err != nil {
		t.Fatal(d.err)
	}
	if got := d.dones(); !slices.Equal(got, []string{agent.ReasonStop, agent.ReasonStop}) {
		t.Fatalf("Done reasons %v, want two Runs", got)
	}
	if got := strings.Join(d.delivered, ","); got != "u,late" {
		t.Fatalf("delivered %s, want u,late", got)
	}
	want := "user:go\nassistant:first\nuser:and then?\nassistant:second"
	if got := transcript(sess.State()); got != want {
		t.Fatalf("transcript:\n%s\nwant:\n%s", got, want)
	}
}

// TestDriveDeliveredAtSafePoint reports a message taken at a safe point
// as soon as its step is written, before the model answers it.
func TestDriveDeliveredAtSafePoint(t *testing.T) {
	q := &steer.Queue{}
	tool := work(func() { push(t, q, msg("s", "steer", session.ModeSteer)) })
	m := Script(Calls("", Call("c1", "work", `{}`)), Reply("done"))
	sess := open(t, memstore.New(), agentExt(m, tool), q)
	push(t, q, msg("u", "go", session.ModePrompt))
	d := drive(t, q, sess, nil)
	if d.err != nil {
		t.Fatal(d.err)
	}
	if got := strings.Join(d.delivered, ","); got != "u,s" {
		t.Fatalf("delivered %s, want u,s", got)
	}
	answered := slices.IndexFunc(d.events, func(ev agent.Event) bool {
		return ev.Kind == agent.EventModelDone && ev.Message.Text() == "done"
	})
	if d.deliveredAt["u"] != 0 || d.deliveredAt["s"] >= answered {
		t.Fatalf(
			"delivered u after %d events and s after %d, want before the Run and before event %d",
			d.deliveredAt["u"],
			d.deliveredAt["s"],
			answered,
		)
	}
}

func TestDriveStopsWhenSuspended(t *testing.T) {
	q := &steer.Queue{}
	m := Script(Calls("", Call("c1", "work", `{}`)), Reply("done"))
	sess := open(t, memstore.New(), agentExt(m, work(func() {})), suspendGate, q)
	push(t, q, msg("u", "go", session.ModePrompt))
	d := drive(t, q, sess, func(ev agent.Event) bool {
		if ev.Kind == agent.EventRunStart {
			push(t, q, msg("s", "steer", session.ModeSteer))
		}
		return true
	})
	if d.err != nil {
		t.Fatal(d.err)
	}
	if got := d.dones(); !slices.Equal(got, []string{session.ReasonSuspended}) {
		t.Fatalf("Done reasons %v, want one suspended Run", got)
	}
	if q.Len() != 1 {
		t.Fatalf("Len = %d, want the steer message held", q.Len())
	}

	// Drive again without answering: the held message cannot be flushed.
	d = drive(t, q, sess, nil)
	if got := d.dones(); d.err != nil || !slices.Equal(got, []string{session.ReasonSuspended}) {
		t.Fatalf("Done reasons %v, err %v, want one suspended Run", got, d.err)
	}

	if err := sess.Do(t.Context(), session.Resume{CallID: "c1"}); err != nil {
		t.Fatal(err)
	}
	d = drive(t, q, sess, nil)
	if d.err != nil {
		t.Fatal(d.err)
	}
	if got := strings.Join(d.delivered, ","); got != "s" {
		t.Fatalf("delivered %s after Resume, want s", got)
	}
	want := "user:go\nassistant:\ntool:worked\nuser:steer\nassistant:done"
	if got := transcript(sess.State()); got != want {
		t.Fatalf("transcript:\n%s\nwant:\n%s", got, want)
	}
}

func TestDriveStopsWhenAborted(t *testing.T) {
	q := &steer.Queue{}
	sess := open(t, memstore.New(), agentExt(Script(Hang(), Reply("unused"))), q)
	push(t, q, msg("u", "go", session.ModePrompt))
	d := drive(t, q, sess, func(ev agent.Event) bool {
		if ev.Kind == agent.EventIterationStart {
			push(t, q, msg("f", "more", session.ModeFollowUp))
			if err := sess.Do(t.Context(), session.Abort{}); err != nil {
				t.Error(err)
			}
		}
		return true
	})
	if d.err != nil {
		t.Fatal(d.err)
	}
	if got := d.dones(); !slices.Equal(got, []string{session.ReasonAborted}) {
		t.Fatalf("Done reasons %v, want one aborted Run", got)
	}
	if q.Len() != 1 {
		t.Fatalf("Len = %d, want the follow-up left waiting", q.Len())
	}
}

// TestDriveAbortedBeforeFlush aborts before Drive writes the messages, as
// WatchAbort may between Runs: the messages are written all the same (a
// write does not depend on ctx), and the Run records the abort.
func TestDriveAbortedBeforeFlush(t *testing.T) {
	q := &steer.Queue{}
	sess := open(t, memstore.New(), agentExt(Script(Reply("unused"))), q)
	push(t, q, msg("u", "go", session.ModePrompt))
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(session.AbortError{Reason: "stopped elsewhere"})
	var dones []agent.Event
	for ev, err := range steer.Drive(ctx, q, sess, nil) {
		if err != nil {
			t.Fatal(err)
		}
		if ev.Kind == agent.EventDone {
			dones = append(dones, ev)
		}
	}
	outcome, _ := sess.State().Outcome()
	if len(dones) != 1 || dones[0].Reason != session.ReasonAborted || outcome.Error != "aborted: stopped elsewhere" {
		t.Fatalf("Dones %+v, outcome %+v; want one aborted Run with the reason", dones, outcome)
	}
	if got, want := transcript(sess.State()), "user:go"; got != want {
		t.Fatalf("transcript %q, want %q", got, want)
	}
}

func TestDriveStopsOnModelError(t *testing.T) {
	q := &steer.Queue{}
	sess := open(t, memstore.New(), agentExt(Script(Fail(errors.New("boom")), Reply("unused"))), q)
	push(t, q, msg("u", "go", session.ModePrompt))
	d := drive(t, q, sess, func(ev agent.Event) bool {
		if ev.Kind == agent.EventRunStart {
			push(t, q, msg("f", "more", session.ModeFollowUp))
		}
		return true
	})
	if d.err != nil {
		t.Fatal(d.err)
	}
	if got := d.dones(); !slices.Equal(got, []string{session.ReasonError}) {
		t.Fatalf("Done reasons %v, want one failed Run", got)
	}
	if q.Len() != 1 {
		t.Fatalf("Len = %d, want the follow-up left waiting", q.Len())
	}
}

func TestDriveStopsOnError(t *testing.T) {
	q := &steer.Queue{}
	// Flush writes the Send; the Run fails to write its first step.
	sess := open(t, &CrashStore{Store: memstore.New(), Limit: 1}, agentExt(Script(Reply("unused"))), q)
	push(t, q, msg("u", "go", session.ModePrompt))
	d := drive(t, q, sess, func(ev agent.Event) bool {
		if ev.Kind == agent.EventRunStart {
			push(t, q, msg("f", "more", session.ModeFollowUp))
		}
		return true
	})
	if strings.Join(d.delivered, ",") != "u" || !errors.Is(d.err, ErrCrash) {
		t.Fatalf("err = %v, want the crash", d.err)
	}
	if len(d.dones()) != 0 {
		t.Fatalf("Done reasons %v after an error", d.dones())
	}
}

func TestDriveBreakAborts(t *testing.T) {
	q := &steer.Queue{}
	sess := open(t, memstore.New(), agentExt(Script(Gate(make(chan struct{}), Reply("never finished")))), q)
	push(t, q, msg("u", "go", session.ModePrompt))
	d := drive(t, q, sess, func(ev agent.Event) bool { return ev.Kind != agent.EventTextDelta })
	if d.err != nil {
		t.Fatal(d.err)
	}
	outcome, ok := sess.State().Outcome()
	if !ok || outcome.Reason != session.ReasonAborted {
		t.Fatalf("outcome %+v, %v; want aborted", outcome, ok)
	}
}

func TestDriveIdle(t *testing.T) {
	q := &steer.Queue{}
	sess := open(t, memstore.New(), agentExt(Script()), q)
	d := drive(t, q, sess, nil)
	if got := d.dones(); d.err != nil || !slices.Equal(got, []string{session.ReasonIdle}) {
		t.Fatalf("Done reasons %v, err %v, want one idle Run", got, d.err)
	}
}

// TestDriveMessageAfterEnd takes a steer message at the safe point where an
// earlier hook's End settles the turn: a second Run answers it.
func TestDriveMessageAfterEnd(t *testing.T) {
	q := &steer.Queue{}
	release := make(chan struct{})
	m := Script(Gate(release, Reply("first")), Reply("second"))
	ender := ext(func(b *session.Builder) error {
		b.AfterIteration(func(context.Context, session.Iteration) []session.Command {
			return []session.Command{session.End{Reason: "enough"}}
		})
		return nil
	})
	sess := open(t, memstore.New(), agentExt(m), ender, q)
	push(t, q, msg("u", "go", session.ModePrompt))
	var isPushed bool
	d := drive(t, q, sess, func(ev agent.Event) bool {
		if ev.Kind == agent.EventTextDelta && !isPushed {
			isPushed = true
			push(t, q, msg("s", "more", session.ModeSteer))
			close(release)
		}
		return true
	})
	if d.err != nil {
		t.Fatal(d.err)
	}
	if got := d.dones(); !slices.Equal(got, []string{"enough", "enough"}) {
		t.Fatalf("Done reasons %v, want two Runs", got)
	}
	want := "user:go\nassistant:first\nuser:more\nassistant:second"
	if got := transcript(sess.State()); got != want {
		t.Fatalf("transcript:\n%s\nwant:\n%s", got, want)
	}
}
