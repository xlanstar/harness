package steer_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/steer"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

func agentExt(m ai.ChatModel, tools ...agent.Tool) session.Extension {
	return ext(func(b *session.Builder) error {
		b.AddModel("m", m)
		for _, tool := range tools {
			b.AddTool(tool)
		}
		return nil
	})
}

// work is a replay-safe tool that runs fn.
func work(fn func()) Tool {
	return Tool{
		ToolSpec: agent.ToolSpec{Name: "work", Annotations: agent.Annotations{ReadOnly: true}, Replay: agent.ReplaySafe},
		Fn: func(context.Context, json.RawMessage) agent.Result {
			fn()
			return agent.TextResult("worked")
		},
	}
}

func msg(id, text string, mode session.Mode) steer.Message {
	return steer.Message{ID: id, Msg: ai.UserText(text), Mode: mode}
}

func push(t *testing.T, q *steer.Queue, msgs ...steer.Message) {
	t.Helper()
	for _, m := range msgs {
		if err := q.Push(m); err != nil {
			t.Fatal(err)
		}
	}
}

func open(t *testing.T, st session.Store, exts ...session.Extension) *session.Session {
	t.Helper()
	sess, err := session.Open(t.Context(), st, "", exts...)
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

func flush(t *testing.T, q *steer.Queue, sess *session.Session) []string {
	t.Helper()
	delivered, err := q.Flush(t.Context(), sess)
	if err != nil {
		t.Fatal(err)
	}
	return ids(delivered)
}

func ids(msgs []steer.Message) []string {
	var out []string
	for _, m := range msgs {
		out = append(out, m.ID)
	}
	return out
}

// transcript is the conversation as "role:text" lines, system message left
// out.
func transcript(st session.State) string {
	var lines []string
	for _, m := range st.Messages {
		if m.Role != ai.RoleSystem {
			lines = append(lines, string(m.Role)+":"+m.Text())
		}
	}
	return strings.Join(lines, "\n")
}

func TestSteerAndFollowUp(t *testing.T) {
	q := &steer.Queue{}
	tool := work(func() {
		push(t, q, msg("f", "then summarize", session.ModeFollowUp), msg("s", "also check X", session.ModeSteer))
	})
	m := Script(Calls("", Call("c1", "work", `{}`)), Reply("checked X"), Reply("summary"))
	sess := open(t, memstore.New(), agentExt(m, tool), q)
	push(t, q, msg("u", "start", session.ModePrompt))
	if got := flush(t, q, sess); strings.Join(got, ",") != "u" {
		t.Fatalf("flush = %v", got)
	}
	if ev := run(t, sess); ev.Text != "summary" {
		t.Fatalf("last = %+v", ev)
	}
	want := "user:start\nassistant:\ntool:worked\nuser:also check X\nassistant:checked X\n" +
		"user:then summarize\nassistant:summary"
	if got := transcript(sess.State()); got != want {
		t.Fatalf("transcript:\n%s\nwant:\n%s", got, want)
	}
	if got := ids(q.Delivered(sess.State())); strings.Join(got, ",") != "s,f" {
		t.Fatalf("delivered = %v", got)
	}
	if len(q.Pending()) != 0 || len(q.Delivered(sess.State())) != 0 {
		t.Fatal("messages left in the queue")
	}
}

func TestEditAndWithdraw(t *testing.T) {
	q := &steer.Queue{}
	tool := work(func() {
		push(t, q, msg("a", "a", session.ModeFollowUp), msg("b", "b", session.ModeFollowUp), msg("c", "c", session.ModeFollowUp))
		if !q.Withdraw("b") || q.Withdraw("b") {
			t.Error("Withdraw")
		}
		if err := q.Edit(msg("c", "c2", session.ModeSteer)); err != nil {
			t.Error(err)
		}
		if err := q.Edit(msg("b", "b2", session.ModeSteer)); !errors.Is(err, steer.ErrNotPending) {
			t.Errorf("Edit withdrawn: %v", err)
		}
		if got := ids(q.Pending()); strings.Join(got, ",") != "a,c" {
			t.Errorf("pending = %v", got)
		}
	})
	m := Script(Calls("", Call("c1", "work", `{}`)), Reply("r1"), Reply("r2"))
	sess := open(t, memstore.New(), agentExt(m, tool), q)
	push(t, q, msg("u", "go", session.ModePrompt))
	flush(t, q, sess)
	run(t, sess)
	// c became a Steer message: it passes a.
	want := "user:go\nassistant:\ntool:worked\nuser:c2\nassistant:r1\nuser:a\nassistant:r2"
	if got := transcript(sess.State()); got != want {
		t.Fatalf("transcript:\n%s\nwant:\n%s", got, want)
	}
	if q.Withdraw("a") {
		t.Fatal("withdrew a delivered message")
	}
}

func TestQueueLenAndClear(t *testing.T) {
	q := &steer.Queue{}
	if q.Len() != 0 || q.Clear() != nil {
		t.Fatal("empty queue")
	}
	push(t, q, msg("a", "a", session.ModeFollowUp), msg("b", "b", session.ModeSteer))
	if q.Len() != 2 {
		t.Fatalf("Len = %d, want 2", q.Len())
	}
	if got := ids(q.Clear()); strings.Join(got, ",") != "a,b" {
		t.Fatalf("Clear = %v", got)
	}
	if q.Len() != 0 || len(q.Pending()) != 0 {
		t.Fatal("messages left after Clear")
	}
	push(t, q, msg("a", "again", session.ModePrompt)) // its ID is free again
	if q.Len() != 1 {
		t.Fatalf("Len = %d after a push, want 1", q.Len())
	}
}

// TestQueueClearKeepsTakenMessages clears the queue after a hook took a
// message: the taken one still enters the conversation and is delivered.
func TestQueueClearKeepsTakenMessages(t *testing.T) {
	q := &steer.Queue{}
	tool := work(func() { push(t, q, msg("s", "steer", session.ModeSteer), msg("f", "follow", session.ModeFollowUp)) })
	m := Script(Calls("", Call("c1", "work", `{}`)), Reply("done"))
	sess := open(t, memstore.New(), agentExt(m, tool), q)
	push(t, q, msg("u", "go", session.ModePrompt))
	flush(t, q, sess)
	var cleared, delivered []string
	for ev, err := range sess.Run(t.Context()) {
		if err != nil {
			t.Fatal(err)
		}
		if ev.Kind == agent.EventStepAppended && sess.State().LastUserText() == "steer" && cleared == nil {
			cleared = ids(q.Clear())
			delivered = ids(q.Delivered(sess.State()))
		}
	}
	if strings.Join(cleared, ",") != "f" || strings.Join(delivered, ",") != "s" {
		t.Fatalf("cleared %v and delivered %v, want f and s", cleared, delivered)
	}
	want := "user:go\nassistant:\ntool:worked\nuser:steer\nassistant:done"
	if got := transcript(sess.State()); got != want {
		t.Fatalf("transcript:\n%s\nwant:\n%s", got, want)
	}
}

func TestHeldWhileSuspended(t *testing.T) {
	q := &steer.Queue{}
	gate := ext(func(b *session.Builder) error {
		b.ToolGate(func(ctx context.Context, _ agent.Call) agent.Verdict {
			if _, ok := agent.ResumeFrom(ctx); ok {
				return agent.Allow()
			}
			return agent.Verdict{Suspend: &agent.Suspend{Reason: "approval"}}
		})
		return nil
	})
	tool := work(func() {})
	m := Script(Calls("", Call("c1", "work", `{}`)), Reply("done"))
	sess := open(t, memstore.New(), agentExt(m, tool), gate, q)
	push(t, q, msg("u", "go", session.ModePrompt))
	flush(t, q, sess)
	push(t, q, msg("s", "steer", session.ModeSteer))
	if ev := run(t, sess); ev.Reason != session.ReasonSuspended {
		t.Fatalf("last = %+v", ev)
	}
	if got := flush(t, q, sess); len(got) != 0 {
		t.Fatalf("flushed while suspended: %v", got)
	}
	if got := ids(q.Pending()); strings.Join(got, ",") != "s" {
		t.Fatalf("pending = %v", got)
	}
	if err := sess.Do(t.Context(), session.Resume{CallID: "c1"}); err != nil {
		t.Fatal(err)
	}
	run(t, sess)
	want := "user:go\nassistant:\ntool:worked\nuser:steer\nassistant:done"
	if got := transcript(sess.State()); got != want {
		t.Fatalf("transcript:\n%s\nwant:\n%s", got, want)
	}
}

func TestFlushRedeliversAfterFailedWrite(t *testing.T) {
	q := &steer.Queue{}
	tool := work(func() { push(t, q, msg("s", "steer", session.ModeSteer)) })
	newExts := func() []session.Extension {
		m := Script(Calls("", Call("c1", "work", `{}`)), Reply("done"))
		return []session.Extension{agentExt(m, tool), q}
	}
	store := memstore.New()
	// u, loadout, assistant, tool started, tool result: the steer write fails.
	sess := open(t, &CrashStore{Store: store, Limit: 5}, newExts()...)
	push(t, q, msg("u", "go", session.ModePrompt))
	flush(t, q, sess)
	if _, err := Drain(t.Context(), sess); !errors.Is(err, ErrCrash) {
		t.Fatalf("run err = %v", err)
	}
	if len(q.Pending()) != 0 {
		t.Fatal("the steer message should be in flight")
	}

	sess = open(t, store, newExts()...)
	if got := flush(t, q, sess); strings.Join(got, ",") != "s" {
		t.Fatalf("flush = %v", got)
	}
	run(t, sess)
	want := "user:go\nassistant:\ntool:worked\nuser:steer\nassistant:done"
	if got := transcript(sess.State()); got != want {
		t.Fatalf("transcript:\n%s\nwant:\n%s", got, want)
	}
}

func TestQueuePush(t *testing.T) {
	q := &steer.Queue{}
	for _, bad := range []steer.Message{
		{Msg: ai.UserText("no id")},
		{ID: "a", Msg: ai.AssistantText("not user")},
		{ID: "a"},
		{ID: "a", Msg: ai.UserText("x"), Mode: session.Mode(9)},
	} {
		if err := q.Push(bad); err == nil {
			t.Errorf("Push(%+v) accepted", bad)
		}
	}
	select {
	case <-q.Ready():
		t.Fatal("ready without a message")
	default:
	}
	push(t, q, msg("a", "x", session.ModePrompt), msg("a", "dup", session.ModeSteer), msg("b", "y", session.ModeSteer))
	got := q.Pending()
	if len(got) != 2 || got[0].Msg.Text() != "x" || got[0].Mode != session.ModeFollowUp {
		t.Fatalf("pending = %+v", got)
	}
	select {
	case <-q.Ready():
	default:
		t.Fatal("no ready signal")
	}
}

// A conversation already holding a message is not written twice when the
// application pushes it again after a restart.
func TestRecoveryEquivalence(t *testing.T) {
	CheckRecovery(t, Scenario{
		Extensions: func() []session.Extension {
			q := &steer.Queue{}
			// The application pushes every message not marked done.
			for _, m := range []steer.Message{msg("s", "steer", session.ModeSteer), msg("f", "follow", session.ModeFollowUp)} {
				if err := q.Push(m); err != nil {
					panic(err)
				}
			}
			m := Script(Calls("", Call("c1", "work", `{}`)), Reply("r1"), Reply("r2"))
			return []session.Extension{agentExt(m, work(func() {})), q}
		},
		Inputs: []session.Command{session.Send{ID: "u", Msg: ai.UserText("go")}},
	})
}
