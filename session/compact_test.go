package session_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

func hasEvent(evs []agent.Event, kind agent.EventKind) bool {
	return slices.ContainsFunc(evs, func(e agent.Event) bool { return e.Kind == kind })
}

// compactAll summarizes the whole conversation.
func compactAll(st session.State, summary string) session.Compact {
	return session.Compact{Base: st.CompactionID(), Summary: summary, Usage: ai.Usage{Output: 3}}
}

// compactKeepLast keeps the last entry of the conversation that is not a
// tool result.
func compactKeepLast(st session.State, summary string) session.Compact {
	c := compactAll(st, summary)
	conv := st.Conversation()
	for i := len(conv) - 1; i > 0; i-- {
		if conv[i].Message.Role != ai.RoleTool {
			c.FirstKeptID = conv[i].StepID
			break
		}
	}
	return c
}

// beforeModel registers a BeforeModel hook.
func beforeModel(fn session.BeforeModelFunc) session.Extension {
	return ext(func(b *session.Builder) error { b.BeforeModel(fn); return nil })
}

func TestCompact(t *testing.T) {
	m := Script(Reply("a1"), Reply("a2"))
	m.ByCall = true
	st := memstore.New()
	sess := open(t, st, model(m))
	do(t, sess, send("u1", "one"))
	drain(t, sess)
	conv := sess.State().Conversation()
	if len(conv) != 2 || conv[0].Message.Text() != "one" || conv[1].Message.Text() != "a1" {
		t.Fatalf("conversation = %+v", conv)
	}

	do(t, sess, compactKeepLast(sess.State(), "S1"))
	s := sess.State()
	if roles(s.Messages) != "system,user,assistant" ||
		!strings.Contains(s.Messages[1].Text(), "S1") ||
		s.Messages[2].Text() != "a1" {
		t.Fatalf("after compact: %s %+v", roles(s.Messages), s.Messages)
	}
	if s.Summary() != "S1" || s.CompactionID() != s.Head || s.Usage.Output != 3 || !s.Settled {
		t.Fatalf(
			"summary=%q id=%q head=%q usage=%+v settled=%v",
			s.Summary(),
			s.CompactionID(),
			s.Head,
			s.Usage,
			s.Settled,
		)
	}
	if conv := s.Conversation(); len(conv) != 1 || conv[0].Message.Text() != "a1" {
		t.Fatalf("conversation after compact = %+v", conv)
	}
	if Snapshot(open(t, st, model(m)).State()) != Snapshot(s) {
		t.Fatal("reopened state differs")
	}

	// A compaction built on an older one is stale.
	err := sess.Do(context.Background(), session.Compact{Summary: "late"})
	if !errors.Is(err, session.ErrStaleCompaction) {
		t.Fatalf("stale compact: %v", err)
	}
	// Iterative: the next one builds on the last.
	do(t, sess, send("u2", "two"))
	drain(t, sess)
	do(t, sess, compactAll(sess.State(), "S2"))
	if s := sess.State(); s.Summary() != "S2" || len(s.Conversation()) != 0 || roles(s.Messages) != "system,user" {
		t.Fatalf("second compact: %q %s", s.Summary(), roles(s.Messages))
	}
	if err := sess.Do(context.Background(), compactAll(sess.State(), "S3")); err == nil {
		t.Fatal("compacting an empty conversation succeeded")
	}
}

func TestCompactChecks(t *testing.T) {
	m := Script(Calls("", Call("c1", "echo", `{"text":"x"}`)), Reply("done"), Calls("", Call("c2", "ask", `{}`)))
	st := memstore.New()
	sess := open(t, st, model(m), tools(Echo("echo"), ask))
	do(t, sess, send("u1", "one"))
	drain(t, sess)
	s := sess.State()
	conv := s.Conversation() // user, assistant (call), tool, assistant
	if roles(messagesOf(conv)) != "user,assistant,tool,assistant" {
		t.Fatalf("conversation = %s", roles(messagesOf(conv)))
	}
	n := st.Len()
	for name, c := range map[string]session.Compact{
		"tool result":   {FirstKeptID: conv[2].StepID, Summary: "s"},
		"unknown step":  {FirstKeptID: "nope", Summary: "s"},
		"nothing":       {FirstKeptID: conv[0].StepID, Summary: "s"},
		"empty summary": {FirstKeptID: conv[1].StepID},
	} {
		if err := sess.Do(context.Background(), c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if st.Len() != n {
		t.Fatal("a rejected compaction was written")
	}
	// Keeping from the assistant that made the call keeps the call and its result together.
	do(t, sess, session.Compact{FirstKeptID: conv[1].StepID, Summary: "s"})
	if got := roles(sess.State().Messages); got != "system,user,assistant,tool,assistant" {
		t.Fatalf("after compact: %s", got)
	}

	// No compaction while calls wait for Resume.
	do(t, sess, send("u2", "two"))
	drain(t, sess)
	if err := sess.Do(context.Background(), compactAll(sess.State(), "s")); !errors.Is(err, session.ErrPending) {
		t.Fatalf("while suspended: %v", err)
	}
}

func messagesOf(conv []session.ContextEntry) []ai.Message {
	var msgs []ai.Message
	for _, e := range conv {
		msgs = append(msgs, e.Message)
	}
	return msgs
}

func TestBeforeModel(t *testing.T) {
	m := Script(Calls("", Call("c1", "echo", `{"text":"x"}`)), Reply("done"))
	var points []session.ModelPoint
	hook := beforeModel(func(ctx context.Context, p session.ModelPoint) []session.Command {
		if session.StateFrom(ctx).Head != p.State.Head {
			t.Error("StateFrom differs from ModelPoint.State")
		}
		points = append(points, p)
		note := agent.Text("note " + strconv.Itoa(len(points)))
		return []session.Command{session.AppendCustom{Type: "note", Content: note}}
	})
	sess := open(t, memstore.New(), model(m), tools(Echo("echo")), hook)
	do(t, sess, send("u", "go"))
	drain(t, sess)
	if len(points) != 2 {
		t.Fatalf("BeforeModel ran %d times for 2 model calls", len(points))
	}
	if roles(points[1].State.Messages) != "system,user,user,assistant,tool" {
		t.Fatalf("second call saw %s", roles(points[1].State.Messages))
	}
	// What it returns is written before the call.
	if req := m.Requests()[1]; req.Messages[len(req.Messages)-1].Text() != "note 2" {
		t.Fatalf("second request ends with %q", req.Messages[len(req.Messages)-1].Text())
	}

	// Continue and End are not allowed before a model call.
	bad := beforeModel(func(context.Context, session.ModelPoint) []session.Command {
		return []session.Command{session.Continue{}}
	})
	sess = open(t, memstore.New(), model(Script(Reply("x"))), bad)
	do(t, sess, send("u", "go"))
	if _, err := Drain(context.Background(), sess); !errors.Is(err, session.ErrNotAllowed) {
		t.Fatalf("Continue from BeforeModel: %v", err)
	}
}

func TestOverflowRecovery(t *testing.T) {
	overflow := fmt.Errorf("prompt too long: %w", ai.ErrContextOverflow)
	var overflows []error
	compactOnOverflow := beforeModel(func(_ context.Context, p session.ModelPoint) []session.Command {
		if p.Overflow == nil {
			return nil
		}
		overflows = append(overflows, p.Overflow)
		return []session.Command{compactAll(p.State, "S")}
	})
	m := Script(Reply("a1"), Fail(overflow), Reply("a2"))
	m.ByCall = true
	sess := open(t, memstore.New(), model(m), compactOnOverflow)
	do(t, sess, send("u1", "one"))
	drain(t, sess)
	do(t, sess, send("u2", "two"))
	evs := drain(t, sess)
	if e := last(evs); e.Text != "a2" || !hasEvent(evs, agent.EventCompacted) {
		t.Fatalf("last = %+v", e)
	}
	if len(overflows) != 1 || !errors.Is(overflows[0], ai.ErrContextOverflow) {
		t.Fatalf("overflows = %v", overflows)
	}
	if req := m.Requests()[2]; roles(req.Messages) != "system,user" || !strings.Contains(req.Messages[1].Text(), "S") {
		t.Fatalf("retry request = %s", roles(req.Messages))
	}

	// Each model call gets its own retry: a later call in the same run may
	// recover from an overflow too.
	overflows = nil
	m = Script(Fail(overflow), Calls("", Call("c1", "echo", `{"text":"x"}`)), Fail(overflow), Reply("done"))
	m.ByCall = true
	sess = open(t, memstore.New(), model(m), tools(Echo("echo")), compactOnOverflow)
	do(t, sess, send("u1", "one"))
	if e := last(drain(t, sess)); e.Text != "done" || len(overflows) != 2 {
		t.Fatalf("last = %+v, overflows = %d", e, len(overflows))
	}

	// Only one retry per call: a second overflow ends the turn.
	m = Script(Fail(overflow), Fail(overflow))
	m.ByCall = true
	sess = open(t, memstore.New(), model(m), compactOnOverflow)
	do(t, sess, send("u1", "one"))
	if done := last(drain(t, sess)); done.Reason != session.ReasonError || !errors.Is(done.Err, ai.ErrContextOverflow) {
		t.Fatalf("second overflow: %+v", done)
	}

	// Without a compaction there is no retry.
	for name, exts := range map[string][]session.Extension{
		"no hook": {model(Script(Fail(overflow), Reply("never")))},
		"hook not acting": {
			model(Script(Fail(overflow), Reply("never"))),
			beforeModel(func(context.Context, session.ModelPoint) []session.Command { return nil }),
		},
	} {
		sess := open(t, memstore.New(), exts...)
		do(t, sess, send("u1", "one"))
		done := last(drain(t, sess))
		if done.Reason != session.ReasonError || !errors.Is(done.Err, ai.ErrContextOverflow) {
			t.Fatalf("%s: done = %+v", name, done)
		}
	}
}

func TestQueuedCompact(t *testing.T) {
	m := Script(Reply("a1"), Reply("a2"))
	m.ByCall = true
	sess := open(t, memstore.New(), model(m))
	do(t, sess, send("u1", "one"))
	drain(t, sess)
	do(t, sess, send("u2", "two"))
	var evs []agent.Event
	for ev, err := range sess.Run(context.Background()) {
		if err != nil {
			t.Fatal(err)
		}
		if ev.Kind == agent.EventRunStart {
			// Queued for safe point ①; the second builds on the same base,
			// so it is stale by then and dropped.
			c := compactKeepLast(sess.State(), "S")
			do(t, sess, c, c)
		}
		evs = append(evs, ev)
	}
	var compactions int
	for _, e := range evs {
		if e.Kind == agent.EventCompacted {
			compactions++
		}
	}
	if compactions != 1 || last(evs).Text != "a2" {
		t.Fatalf("compacted %d times, last = %+v", compactions, last(evs))
	}
	if req := m.Requests()[1]; roles(req.Messages) != "system,user,user" || req.Messages[2].Text() != "two" {
		t.Fatalf("request = %s", roles(req.Messages))
	}
}

// halfCompactor compacts at every model call while the conversation has
// more than four entries, keeping the second half: deterministic, so a
// recovered run compacts the same way.
func halfCompactor() session.Extension {
	return beforeModel(func(_ context.Context, p session.ModelPoint) []session.Command {
		conv := p.State.Conversation()
		if len(conv) <= 4 {
			return nil
		}
		cut := len(conv) / 2
		for cut > 0 && conv[cut].Message.Role == ai.RoleTool {
			cut--
		}
		return []session.Command{session.Compact{
			Base:        p.State.CompactionID(),
			FirstKeptID: conv[cut].StepID,
			Summary:     fmt.Sprintf("%s+%d", p.State.Summary(), cut),
			Usage:       ai.Usage{Output: 3},
		}}
	})
}

func TestRecoveryEquivalenceWithCompaction(t *testing.T) {
	// Answer from the last message, not from how many replies the
	// request holds: compaction removes replies.
	next := func(req ai.ChatRequest) (ai.Message, error) {
		var n int
		if last := req.Messages[len(req.Messages)-1]; last.Role == ai.RoleTool {
			n, _ = strconv.Atoi(strings.TrimPrefix(last.ToolCallID, "c"))
		}
		if n == 4 {
			return ai.AssistantText("done"), nil
		}
		return Calls("", Call("c"+strconv.Itoa(n+1), "echo", `{"text":"x"}`))(req)
	}
	extensions := func() []session.Extension {
		return []session.Extension{model(Script(next, next, next, next, next)), tools(Echo("echo")), halfCompactor()}
	}
	sess := open(t, memstore.New(), extensions()...)
	do(t, sess, send("u", "go"))
	if drain(t, sess); !strings.Contains(sess.State().Summary(), "+") || sess.State().LastAnswer() != "done" {
		t.Fatalf("summary = %q, answer = %q", sess.State().Summary(), sess.State().LastAnswer())
	}
	CheckRecovery(t, Scenario{Extensions: extensions, Inputs: []session.Command{send("u", "go")}})
}
