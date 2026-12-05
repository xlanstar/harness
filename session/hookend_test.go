package session_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

// afterTools is an extension whose AfterIteration hook returns cmds after
// an iteration with tool results.
func afterTools(cmds ...session.Command) session.Extension {
	return ext(func(b *session.Builder) error {
		b.AfterIteration(func(_ context.Context, it session.Iteration) []session.Command {
			if len(it.Results) == 0 {
				return nil
			}
			return cmds
		})
		return nil
	})
}

func echoThenReply() *Model {
	return Script(Calls("", Call("c1", "echo", `{"text":"x"}`)), Reply("after"))
}

func stepIDs(steps []session.Step) []string {
	ids := make([]string, len(steps))
	for i, step := range steps {
		ids[i] = step.ID
	}
	return ids
}

func countKind(steps []session.Step, kind session.StepKind) int {
	var n int
	for _, step := range steps {
		if step.Kind == kind {
			n++
		}
	}
	return n
}

// TestHookEndIsDurable crashes after every append of a turn that a hook
// ends while other commands are written after the End. Settled is written
// first, so the turn ends with End's reason and no further model call at
// every crash point. The steps after Settled are at most once, as every
// write of an AfterIteration after its first (design doc 6.1).
func TestHookEndIsDurable(t *testing.T) {
	end := session.End{Reason: "enough"}
	custom := session.AppendCustom{Type: "note", Data: []byte(`1`)}
	customMessage := session.AppendCustom{Type: "note", Content: agent.Text("note")}
	for _, tc := range []struct {
		name  string
		hooks []session.Extension
	}{
		{
			name:  "custom from a later hook",
			hooks: []session.Extension{afterTools(end), afterTools(custom)},
		},
		{
			name:  "custom message from a later hook",
			hooks: []session.Extension{afterTools(end), afterTools(customMessage)},
		},
		{
			name:  "custom after End in one hook",
			hooks: []session.Extension{afterTools(end, custom, customMessage)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := echoThenReply()
			exts := func() []session.Extension {
				return append([]session.Extension{model(m), tools(Echo("echo"))}, tc.hooks...)
			}
			base := memstore.New()
			sess := open(t, base, exts()...)
			do(t, sess, send("u", "go"))
			if e := last(drain(t, sess)); e.Reason != end.Reason || len(m.Requests()) != 1 {
				t.Fatalf("without a crash: %+v, %d model calls", e, len(m.Requests()))
			}
			want := stepsOf(t, base)
			settledAt := slices.IndexFunc(want, func(s session.Step) bool { return s.Kind == session.KindSettled })
			if settledAt < 0 || settledAt == len(want)-1 || countKind(want, session.KindSettled) != 1 {
				t.Fatalf("want one Settled before the other writes: %s", kinds(t, base))
			}

			for crashAfter := 1; crashAfter < len(want); crashAfter++ {
				store := memstore.New()
				sess := open(t, &CrashStore{Store: store, Limit: crashAfter}, exts()...)
				do(t, sess, send("u", "go"))
				if _, err := Drain(context.Background(), sess); !errors.Is(err, ErrCrash) {
					t.Fatalf("crash after %d: expected a crash, got %v", crashAfter, err)
				}
				drain(t, open(t, store, exts()...))

				recovered := want
				if crashAfter > settledAt {
					recovered = want[:crashAfter] // the writes after Settled are lost
				}
				// Another model call would show as a second assistant message.
				if !slices.Equal(stepIDs(stepsOf(t, store)), stepIDs(recovered)) {
					t.Fatalf(
						"crash after %d: path %s, want the first %d steps",
						crashAfter,
						kinds(t, store),
						len(recovered),
					)
				}
			}
		})
	}
}

// TestHookEndAfterAnotherWrite locks the window left (design doc 6.1): a
// crash after a hook registered before the End hook wrote a step, and
// before Settled, loses the End.
func TestHookEndAfterAnotherWrite(t *testing.T) {
	var m *Model
	exts := func() []session.Extension {
		return []session.Extension{
			model(m), tools(Echo("echo")),
			afterTools(session.AppendCustom{Type: "note", Data: []byte(`1`)}),
			afterTools(session.End{Reason: "enough"}),
		}
	}
	m = echoThenReply()
	base := memstore.New()
	sess := open(t, base, exts()...)
	do(t, sess, send("u", "go"))
	drain(t, sess)

	m = echoThenReply()
	store := memstore.New()
	sess = open(t, &CrashStore{Store: store, Limit: base.Len() - 1}, exts()...)
	do(t, sess, send("u", "go"))
	if _, err := Drain(context.Background(), sess); !errors.Is(err, ErrCrash) {
		t.Fatalf("expected a crash, got %v", err)
	}
	if e := last(drain(t, open(t, store, exts()...))); e.Reason != agent.ReasonStop || len(m.Requests()) != 2 {
		t.Fatalf("recovered: %+v, %d model calls", e, len(m.Requests()))
	}
}

// TestHookEndPrecedence checks the commands that may come with an End in
// the same AfterIteration, without a crash and with CheckRecovery.
func TestHookEndPrecedence(t *testing.T) {
	endA, endB := session.End{Reason: "a"}, session.End{Reason: "b"}
	for _, tc := range []struct {
		name       string
		hooks      []session.Extension
		wantReason string
	}{
		{
			name:       "End, then Continue",
			hooks:      []session.Extension{afterTools(endA), afterTools(session.Continue{})},
			wantReason: "a",
		},
		{
			name:       "Continue, then End",
			hooks:      []session.Extension{afterTools(session.Continue{}), afterTools(endA)},
			wantReason: "a",
		},
		{
			name:       "Continue and End in one hook",
			hooks:      []session.Extension{afterTools(session.Continue{}, endA)},
			wantReason: "a",
		},
		{
			name:       "the first End wins",
			hooks:      []session.Extension{afterTools(endA), afterTools(endB)},
			wantReason: "a",
		},
		{
			name:       "empty reason",
			hooks:      []session.Extension{afterTools(session.End{})},
			wantReason: agent.ReasonEnd,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exts := func() []session.Extension {
				return append([]session.Extension{model(echoThenReply()), tools(Echo("echo"))}, tc.hooks...)
			}
			st := memstore.New()
			sess := open(t, st, exts()...)
			do(t, sess, send("u", "go"))
			e := last(drain(t, sess))
			if e.Reason != tc.wantReason || countKind(stepsOf(t, st), session.KindSettled) != 1 {
				t.Fatalf("Done %+v, path %s", e, kinds(t, st))
			}
			CheckRecovery(t, Scenario{Extensions: exts, Inputs: []session.Command{send("u", "go")}})
		})
	}
}

// TestHookEndWaitsForPendingCalls: with a call waiting for Resume, End does
// nothing and the run suspends; AfterIteration runs again once the batch
// is complete.
func TestHookEndWaitsForPendingCalls(t *testing.T) {
	exts := func() []session.Extension {
		m := Script(Calls("", Call("c1", "ask", `{}`), Call("c2", "echo", `{"text":"x"}`)), Reply("unreachable"))
		return []session.Extension{model(m), tools(ask, Echo("echo")), afterTools(session.End{Reason: "enough"})}
	}
	st := memstore.New()
	sess := open(t, st, exts()...)
	do(t, sess, send("u", "go"))
	if e := last(drain(t, sess)); e.Reason != session.ReasonSuspended || sess.State().Settled {
		t.Fatalf("suspended: %+v, path %s", e, kinds(t, st))
	}
	seed := stepsOf(t, st)
	resume := session.Resume{CallID: "c1", Payload: json.RawMessage(`"answer"`)}
	do(t, sess, resume)
	if e := last(drain(t, sess)); e.Reason != "enough" {
		t.Fatalf("resumed: %+v", e)
	}
	CheckRecovery(t, Scenario{Extensions: exts, Seed: seed, Inputs: []session.Command{resume}})
}

// TestHookEndWithLaterSend: a user message written after End, queued by the
// application or returned by a later hook, is the input of a new turn,
// which the next Run answers. The safe point ② that would write a queued
// Steer is not reached: like a FollowUp, it is applied when the run ends.
func TestHookEndWithLaterSend(t *testing.T) {
	var (
		sess  *session.Session
		once  sync.Once
		cause session.Cause
	)
	work := Tool{
		ToolSpec: agent.ToolSpec{Name: "work", Annotations: agent.Annotations{ReadOnly: true}},
		Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
			once.Do(func() {
				_ = sess.Do(ctx, session.Send{ID: "s", Msg: ai.UserText("steer"), Mode: session.ModeSteer})
				_ = sess.Do(ctx, session.Send{ID: "f", Msg: ai.UserText("follow"), Mode: session.ModeFollowUp})
			})
			return agent.TextResult("worked")
		},
	}
	recordCause := ext(func(b *session.Builder) error {
		b.BeforeRun(func(_ context.Context, run session.RunInfo) []session.Command {
			cause = run.Cause
			return nil
		})
		return nil
	})
	hookSend := session.Send{ID: "h", Msg: ai.UserText("from a hook")}
	m := Script(Calls("", Call("c1", "work", `{}`)), Reply("answered"))
	st := memstore.New()
	sess = open(
		t,
		st,
		model(m),
		tools(work),
		recordCause,
		afterTools(session.End{Reason: "enough"}),
		afterTools(hookSend),
	)
	do(t, sess, send("u", "go"))
	if e := last(drain(t, sess)); e.Reason != "enough" || len(m.Requests()) != 1 {
		t.Fatalf("Done %+v, %d model calls", e, len(m.Requests()))
	}
	const wantKinds = "message,loadout,message,tool_started,message,settled,message,message,message"
	if got := kinds(t, st); got != wantKinds {
		t.Fatalf("path %s, want %s", got, wantKinds)
	}
	state := sess.State()
	if state.Settled || state.Turn.StartID != stepsOf(t, st)[6].ID || state.Turn.ModelCalls != 0 {
		t.Fatalf("the later messages must start a new turn: settled %v, turn %+v", state.Settled, state.Turn)
	}

	if e := last(drain(t, sess)); e.Text != "answered" || len(m.Requests()) != 2 || cause != session.CauseInput {
		t.Fatalf("next run: %+v, %d model calls, cause %s", e, len(m.Requests()), cause)
	}
}

// TestHookEndBeatsAbort: once End is recorded, an abort during the later
// hooks does not settle the turn a second time.
func TestHookEndBeatsAbort(t *testing.T) {
	var sess *session.Session
	abort := ext(func(b *session.Builder) error {
		b.AfterIteration(func(ctx context.Context, _ session.Iteration) []session.Command {
			_ = sess.Do(ctx, session.Abort{Reason: "late"})
			return nil
		})
		return nil
	})
	m := echoThenReply()
	st := memstore.New()
	sess = open(t, st, model(m), tools(Echo("echo")), afterTools(session.End{Reason: "enough"}), abort)
	do(t, sess, send("u", "go"))
	if e := last(drain(t, sess)); e.Reason != "enough" || countKind(stepsOf(t, st), session.KindSettled) != 1 {
		t.Fatalf("Done %+v, path %s", e, kinds(t, st))
	}
}
