package uncertain_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/uncertain"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

var object = json.RawMessage(`{"type":"object"}`)

// unsure is a replay-safe tool whose outcome is always unknown.
func unsure(name string, isReadOnly bool) Tool {
	return Tool{
		ToolSpec: agent.ToolSpec{
			Name:        name,
			Schema:      object,
			Annotations: agent.Annotations{ReadOnly: isReadOnly},
			Replay:      agent.ReplaySafe,
		},
		Fn: func(context.Context, json.RawMessage) agent.Result {
			return agent.ResultFromError(fmt.Errorf("send: timeout: %w", agent.ErrOutcomeUnknown))
		},
	}
}

// counter is a replay-safe tool counting its runs.
func counter(name string, isReadOnly bool, runs *atomic.Int32) Tool {
	return Tool{
		ToolSpec: agent.ToolSpec{
			Name:        name,
			Schema:      object,
			Annotations: agent.Annotations{ReadOnly: isReadOnly},
			Replay:      agent.ReplaySafe,
		},
		Fn: func(context.Context, json.RawMessage) agent.Result {
			runs.Add(1)
			return agent.TextResult("ok")
		},
	}
}

// setup registers a model and tools.
func setup(m *Model, tools ...agent.Tool) session.Extension {
	return ext(func(b *session.Builder) error {
		b.AddModel("m", m)
		for _, t := range tools {
			b.AddTool(t)
		}
		return nil
	})
}

func open(t *testing.T, st session.Store, exts ...session.Extension) *session.Session {
	t.Helper()
	sess, err := session.Open(t.Context(), st, "", exts...)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

// turn sends text if not empty and runs until the turn ends or pauses.
func turn(t *testing.T, sess *session.Session, text string) agent.Event {
	t.Helper()
	if text != "" {
		if err := sess.Do(t.Context(), session.Send{ID: text, Msg: ai.UserText(text)}); err != nil {
			t.Fatal(err)
		}
	}
	evs, err := Drain(t.Context(), sess)
	if err != nil {
		t.Fatal(err)
	}
	return evs[len(evs)-1]
}

func results(st session.State) map[string]agent.Result {
	out := map[string]agent.Result{}
	for _, r := range st.ToolResults() {
		out[r.CallID] = r.Result
	}
	return out
}

func isSkipped(r agent.Result) bool {
	return r.IsError && !agent.IsAmbiguous(r) && strings.HasPrefix(r.Text(), "not run:")
}

func wantEnded(t *testing.T, ev agent.Event) {
	t.Helper()
	if ev.Kind != agent.EventDone || ev.Reason != uncertain.Reason {
		t.Fatalf("last event = %v %q, want Done %q", ev.Kind, ev.Reason, uncertain.Reason)
	}
}

func TestSequentialBatchStops(t *testing.T) {
	var reads, writes atomic.Int32
	m := Script(
		Calls("", Call("c1", "read", `{}`), Call("c2", "send", `{}`), Call("c3", "write", `{}`)),
		Reply("never"),
	)
	sess := open(t, memstore.New(), uncertain.Stop{},
		setup(m, counter("read", true, &reads), unsure("send", false), counter("write", false, &writes)))
	wantEnded(t, turn(t, sess, "go"))

	res := results(sess.State())
	if reads.Load() != 1 || res["c1"].IsError {
		t.Fatalf("c1 = %+v, runs = %d", res["c1"], reads.Load())
	}
	if !agent.IsAmbiguous(res["c2"]) {
		t.Fatalf("c2 = %+v", res["c2"])
	}
	if writes.Load() != 0 || !isSkipped(res["c3"]) {
		t.Fatalf("c3 = %+v, runs = %d", res["c3"], writes.Load())
	}
	if n := len(m.Requests()); n != 1 {
		t.Fatalf("model called %d times", n)
	}
}

func TestCertainBatchGoesOn(t *testing.T) {
	var runs atomic.Int32
	m := Script(Calls("", Call("c1", "write", `{}`)), Reply("done"))
	sess := open(t, memstore.New(), uncertain.Stop{}, setup(m, counter("write", false, &runs)))
	if ev := turn(t, sess, "go"); ev.Kind != agent.EventDone || ev.Reason == uncertain.Reason {
		t.Fatalf("last event = %v %q", ev.Kind, ev.Reason)
	}
	if n := len(m.Requests()); n != 2 {
		t.Fatalf("model called %d times", n)
	}
}

func TestParallelWaitingCallsSkipped(t *testing.T) {
	var runs atomic.Int32
	m := Script(Calls("", Call("c1", "probe", `{}`), Call("c2", "read", `{}`), Call("c3", "read", `{}`)), Reply("never"))
	limit := ext(func(b *session.Builder) error { b.SetMaxParallelTools(1); return nil })
	sess := open(t, memstore.New(), uncertain.Stop{}, limit, setup(m, unsure("probe", true), counter("read", true, &runs)))
	wantEnded(t, turn(t, sess, "go"))
	res := results(sess.State())
	if runs.Load() != 0 || !isSkipped(res["c2"]) || !isSkipped(res["c3"]) {
		t.Fatalf("runs = %d, results = %+v", runs.Load(), res)
	}
}

// started is a read-only tool that reports it started, then waits until
// the uncertain result of the batch was delivered.
func started(name string, start chan<- string, delivered <-chan struct{}, fn agent.ToolFunc) Tool {
	return Tool{
		ToolSpec: agent.ToolSpec{
			Name:        name,
			Schema:      object,
			Annotations: agent.Annotations{ReadOnly: true},
			Replay:      agent.ReplaySafe,
		},
		Fn: func(ctx context.Context, args json.RawMessage) agent.Result {
			start <- name
			<-delivered
			if ctx.Err() != nil {
				return agent.ErrorResult("cancelled")
			}
			return fn(ctx, agent.Call{Name: name, Args: args})
		},
	}
}

// gatedUnsure is an uncertain read-only tool that returns once n calls have
// started.
func gatedUnsure(start <-chan string, n int) Tool {
	t := unsure("probe", true)
	fn := t.Fn
	t.Fn = func(ctx context.Context, args json.RawMessage) agent.Result {
		for range n {
			<-start
		}
		return fn(ctx, args)
	}
	return t
}

// onUncertain closes ch when an uncertain result is delivered. It is
// installed after Stop, so Stop has seen the result by then.
func onUncertain(ch chan struct{}) session.Extension {
	var once sync.Once
	return ext(func(b *session.Builder) error {
		b.Observe(func(_ context.Context, ev agent.Event) {
			if ev.Kind == agent.EventToolDone && ev.Result != nil && agent.IsAmbiguous(*ev.Result) {
				once.Do(func() { close(ch) })
			}
		})
		return nil
	})
}

func TestRunningCallsNotCancelled(t *testing.T) {
	start, delivered := make(chan string, 2), make(chan struct{})
	ok := func(context.Context, agent.Call) agent.Result { return agent.TextResult("ok") }
	m := Script(Calls("", Call("c1", "probe", `{}`), Call("c2", "a", `{}`), Call("c3", "b", `{}`)), Reply("never"))
	sess := open(t, memstore.New(), uncertain.Stop{}, onUncertain(delivered),
		setup(m, gatedUnsure(start, 2), started("a", start, delivered, ok), started("b", start, delivered, ok)))
	wantEnded(t, turn(t, sess, "go"))
	res := results(sess.State())
	if res["c2"].IsError || res["c3"].IsError {
		t.Fatalf("running calls did not finish: %+v", res)
	}
}

func TestNextTurnAfterAbort(t *testing.T) {
	start, delivered := make(chan string, 1), make(chan struct{})
	var sess *session.Session
	var runs atomic.Int32
	abort := func(ctx context.Context, _ agent.Call) agent.Result {
		if err := sess.Do(ctx, session.Abort{Reason: "user"}); err != nil {
			return agent.ErrorResult(err.Error())
		}
		<-ctx.Done()
		return agent.AbortedResult()
	}
	m := Script(
		Calls("", Call("c1", "probe", `{}`), Call("c2", "work", `{}`)),
		Calls("", Call("c3", "write", `{}`)),
		Reply("done"),
	)
	sess = open(t, memstore.New(), uncertain.Stop{}, onUncertain(delivered),
		setup(m, gatedUnsure(start, 1), started("work", start, delivered, abort), counter("write", false, &runs)))
	if ev := turn(t, sess, "go"); ev.Reason != session.ReasonAborted {
		t.Fatalf("last event = %v %q, want aborted", ev.Kind, ev.Reason)
	}
	// The run ended inside the batch; the next one starts afresh.
	if ev := turn(t, sess, "again"); ev.Kind != agent.EventDone || ev.Reason == uncertain.Reason || runs.Load() != 1 {
		t.Fatalf("last event = %v %q, write runs = %d", ev.Kind, ev.Reason, runs.Load())
	}
}

func TestNestedAndOtherSessionsNotSkipped(t *testing.T) {
	start, delivered := make(chan string, 1), make(chan struct{})
	var subRuns, otherRuns atomic.Int32
	// After the uncertain result, the running call makes a nested call,
	// runs a sub-agent and another session, each with its own Stop.
	work := func(ctx context.Context, _ agent.Call) agent.Result {
		if r := agent.ExecuteTool(ctx, "echo", json.RawMessage(`{"text":"nested"}`)); r.IsError {
			return r
		}
		sub, err := session.Sub(ctx, uncertain.Stop{},
			setup(Script(Calls("", Call("s1", "count", `{}`)), Reply("sub done")), counter("count", false, &subRuns)))
		if err != nil {
			return agent.ErrorResult(err.Error())
		}
		if err := sub.Do(ctx, session.Send{ID: "task", Msg: ai.UserText("task")}); err != nil {
			return agent.ErrorResult(err.Error())
		}
		if _, err := Drain(ctx, sub); err != nil {
			return agent.ErrorResult(err.Error())
		}
		other, err := session.Open(ctx, memstore.New(), "", uncertain.Stop{},
			setup(Script(Calls("", Call("o1", "count", `{}`)), Reply("other done")), counter("count", false, &otherRuns)))
		if err != nil {
			return agent.ErrorResult(err.Error())
		}
		if err := other.Do(ctx, session.Send{ID: "task", Msg: ai.UserText("task")}); err != nil {
			return agent.ErrorResult(err.Error())
		}
		if _, err := Drain(ctx, other); err != nil {
			return agent.ErrorResult(err.Error())
		}
		return agent.TextResult("worked")
	}
	m := Script(Calls("", Call("c1", "probe", `{}`), Call("c2", "work", `{}`)), Reply("never"))
	sess := open(t, memstore.New(), uncertain.Stop{}, onUncertain(delivered),
		setup(m, gatedUnsure(start, 1), started("work", start, delivered, work), Echo("echo")))
	wantEnded(t, turn(t, sess, "go"))
	if r := results(sess.State())["c2"]; r.IsError || subRuns.Load() != 1 || otherRuns.Load() != 1 {
		t.Fatalf("c2 = %+v, sub runs = %d, other runs = %d", r, subRuns.Load(), otherRuns.Load())
	}
}

func TestNestedUncertainBelongsToCaller(t *testing.T) {
	script := Tool{
		ToolSpec: agent.ToolSpec{Name: "script", Schema: object, Replay: agent.ReplaySafe},
		Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
			first := agent.ExecuteTool(ctx, "send", nil)
			second := agent.ExecuteTool(ctx, "echo", json.RawMessage(`{"text":"after"}`))
			return agent.TextResult(first.Text() + " / " + second.Text())
		},
	}
	var runs atomic.Int32
	m := Script(Calls("", Call("c1", "script", `{}`), Call("c2", "write", `{}`)), Reply("done"))
	sess := open(t, memstore.New(), uncertain.Stop{},
		setup(m, script, unsure("send", false), Echo("echo"), counter("write", false, &runs)))
	if ev := turn(t, sess, "go"); ev.Kind != agent.EventDone || ev.Reason == uncertain.Reason {
		t.Fatalf("last event = %v %q", ev.Kind, ev.Reason)
	}
	if r := results(sess.State())["c1"]; !strings.HasSuffix(r.Text(), " / after") || runs.Load() != 1 {
		t.Fatalf("c1 = %+v, write runs = %d", r, runs.Load())
	}
}

// crashAfter runs a turn that crashes right after the first step of kind
// written for callID, and returns the store holding what was written.
func crashAfter(t *testing.T, exts func() []session.Extension, kind session.StepKind, callID string) *memstore.Store {
	t.Helper()
	base := memstore.New()
	turn(t, open(t, base, exts()...), "go")
	steps, err := base.Steps(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	limit := slices.IndexFunc(steps, func(s session.Step) bool {
		var body struct {
			CallID string     `json:"callId"`
			Msg    ai.Message `json:"msg"`
		}
		_ = json.Unmarshal(s.Body, &body)
		return s.Kind == kind && (body.CallID == callID || body.Msg.ToolCallID == callID)
	})
	if limit < 0 {
		t.Fatalf("no %s step for %s", kind, callID)
	}
	st := memstore.New()
	sess := open(t, &CrashStore{Store: st, Limit: limit + 1}, exts()...)
	if err := sess.Do(t.Context(), session.Send{ID: "go", Msg: ai.UserText("go")}); err != nil {
		t.Fatal(err)
	}
	if _, err := Drain(t.Context(), sess); err == nil {
		t.Fatal("no crash")
	}
	return st
}

func TestRecovery(t *testing.T) {
	// send is not replay-safe and succeeds: only a crash makes it uncertain.
	send := Tool{
		ToolSpec: agent.ToolSpec{Name: "send", Schema: object},
		Fn:       func(context.Context, json.RawMessage) agent.Result { return agent.TextResult("sent") },
	}
	tests := []struct {
		name string
		send agent.Tool
		kind session.StepKind
	}{
		// The kernel records an uncertain result for the started call.
		{name: "started, not replayable", send: send, kind: session.KindToolStarted},
		// The uncertain result is on the Path before the batch goes on.
		{name: "uncertain result recorded", send: unsure("send", false), kind: session.KindMessage},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var runs atomic.Int32
			m := Script(Calls("", Call("c1", "send", `{}`), Call("c2", "write", `{}`)), Reply("never"))
			exts := func() []session.Extension {
				return []session.Extension{uncertain.Stop{}, setup(m, tt.send, counter("write", false, &runs))}
			}
			st := crashAfter(t, exts, tt.kind, "c1")
			runs.Store(0)
			sess := open(t, st, exts()...)
			wantEnded(t, turn(t, sess, ""))
			res := results(sess.State())
			if !agent.IsAmbiguous(res["c1"]) || !isSkipped(res["c2"]) || runs.Load() != 0 {
				t.Fatalf("runs = %d, results = %+v", runs.Load(), res)
			}
		})
	}
}

func TestResumedCallSkipped(t *testing.T) {
	var runs atomic.Int32
	m := Script(Calls("", Call("c1", "send", `{}`), Call("c2", "write", `{}`)), Reply("never"))
	pause := ext(func(b *session.Builder) error {
		b.ToolGate(func(ctx context.Context, call agent.Call) agent.Verdict {
			if _, isResumed := agent.ResumeFrom(ctx); call.Name != "write" || isResumed {
				return agent.Allow()
			}
			return agent.Verdict{Suspend: &agent.Suspend{Reason: "approve"}}
		})
		return nil
	})
	sess := open(t, memstore.New(), uncertain.Stop{}, pause,
		setup(m, unsure("send", false), counter("write", false, &runs)))
	if ev := turn(t, sess, "go"); ev.Reason != session.ReasonSuspended {
		t.Fatalf("last event = %v, want suspended", ev.Reason)
	}
	if err := sess.Do(t.Context(), session.Resume{CallID: "c2"}); err != nil {
		t.Fatal(err)
	}
	wantEnded(t, turn(t, sess, ""))
	if r := results(sess.State())["c2"]; !isSkipped(r) || runs.Load() != 0 {
		t.Fatalf("c2 = %+v, runs = %d", r, runs.Load())
	}
}

func TestRecoveryEquivalence(t *testing.T) {
	newExts := func() []session.Extension {
		m := Script(
			Calls("", Call("c1", "read", `{}`), Call("c2", "send", `{}`), Call("c3", "write", `{}`)),
			Reply("never"),
		)
		return []session.Extension{
			uncertain.Stop{},
			setup(m,
				counter("read", true, new(atomic.Int32)),
				unsure("send", false),
				counter("write", false, new(atomic.Int32)),
			),
		}
	}
	CheckRecovery(t, Scenario{
		Extensions: newExts,
		Inputs:     []session.Command{session.Send{ID: "go", Msg: ai.UserText("go")}},
	})

	// From a crash right after a call that cannot be replayed started.
	send := Tool{
		ToolSpec: agent.ToolSpec{Name: "send", Schema: object},
		Fn:       func(context.Context, json.RawMessage) agent.Result { return agent.TextResult("sent") },
	}
	crashedExts := func() []session.Extension {
		m := Script(Calls("", Call("c1", "send", `{}`), Call("c2", "write", `{}`)), Reply("never"))
		return []session.Extension{uncertain.Stop{}, setup(m, send, counter("write", false, new(atomic.Int32)))}
	}
	seed, err := crashAfter(t, crashedExts, session.KindToolStarted, "c1").Steps(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	CheckRecovery(t, Scenario{
		Extensions: crashedExts,
		Seed:       seed,
	})
}
