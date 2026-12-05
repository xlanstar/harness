package uncertain_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/agent/agenttest"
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

// executorHooks are the agent.Hooks of a turn executor using a Skipper and
// Decide, without package session.
type executorHooks struct {
	model   agent.ModelFunc
	skipper *uncertain.Skipper
	mode    uncertain.Mode
}

func (h executorHooks) PrepareModel(context.Context, error) (agent.Prepared, error) {
	return agent.Prepared{Model: h.model}, nil
}

func (h executorHooks) AfterIteration(_ context.Context, it agent.Iteration) (agent.Control, error) {
	h.skipper.Reset()
	return uncertain.Decide(it, h.mode)
}

func (executorHooks) BeforeSettle(context.Context) (agent.Control, error) {
	return agent.Control{}, nil
}

// executorTurn is one agent.Loop run of a turn executor.
type executorTurn struct {
	model       *Model
	tools       []agent.Tool
	skipper     *uncertain.Skipper // nil: a new one
	mode        uncertain.Mode
	gates       []agent.NamedGate
	start       agent.Start
	maxParallel int
}

// run runs the turn, recording its facts in a Recorder.
func (e executorTurn) run(t *testing.T) (agent.Outcome, *agenttest.Recorder) {
	t.Helper()
	skipper := e.skipper
	if skipper == nil {
		skipper = &uncertain.Skipper{}
	}
	exec, err := agent.NewExecutor(e.tools, e.gates, []agent.ToolMiddleware{skipper.Middleware()})
	if err != nil {
		t.Fatal(err)
	}
	e.model.ByCall = true // the hooks send an empty request every time
	rec := &agenttest.Recorder{}
	loop := agent.Loop{
		Exec:             exec,
		Hooks:            executorHooks{model: e.model.Stream, skipper: skipper, mode: e.mode},
		Commit:           rec.Commit,
		Emit:             func(ev agent.Event) { skipper.Observe(t.Context(), ev) },
		MaxParallelTools: e.maxParallel,
	}
	outcome, err := loop.Run(t.Context(), e.start)
	if err != nil {
		t.Fatal(err)
	}
	return outcome, rec
}

// recordedResults returns the tool results a Recorder recorded, by call ID.
func recordedResults(rec *agenttest.Recorder) map[string]agent.Result {
	out := map[string]agent.Result{}
	for _, f := range rec.Facts() {
		if f.Kind == agent.FactToolResult {
			out[f.CallID] = agent.Result{Content: f.Message.Content, IsError: f.Message.IsError, Detail: f.Detail}
		}
	}
	return out
}

func TestFind(t *testing.T) {
	certain := agent.ToolResult{CallID: "c1", Result: agent.TextResult("ok")}
	first := agent.ToolResult{CallID: "c2", Result: agent.AmbiguousResult()}
	second := agent.ToolResult{CallID: "c3", Result: agent.AmbiguousResult()}
	tests := []struct {
		name    string
		results []agent.ToolResult
		// expected
		callID string // empty: none found
	}{
		{name: "no results"},
		{name: "certain results", results: []agent.ToolResult{certain}},
		{name: "first uncertain one", results: []agent.ToolResult{certain, first, second}, callID: "c2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, ok := uncertain.Find(agent.Iteration{Results: tt.results})
			if ok != (tt.callID != "") || r.CallID != tt.callID {
				t.Fatalf("Find = %q, %v; want %q", r.CallID, ok, tt.callID)
			}
		})
	}
}

func TestDecide(t *testing.T) {
	uncertainIt := agent.Iteration{Results: []agent.ToolResult{
		{CallID: "c1", Name: "read", Result: agent.TextResult("ok")},
		{CallID: "c2", Name: "send", Result: agent.AmbiguousResult()},
	}}
	certainIt := agent.Iteration{Results: []agent.ToolResult{{CallID: "c1", Result: agent.TextResult("ok")}}}
	tests := []struct {
		name string
		it   agent.Iteration
		mode uncertain.Mode
		// expected
		ctrl     agent.Control
		failText string // non-empty: Decide fails the turn with this text
	}{
		{name: "certain, end mode", it: certainIt, mode: uncertain.ModeEndTurn},
		{name: "certain, fail mode", it: certainIt, mode: uncertain.ModeFailTurn},
		{
			name: "uncertain, end mode",
			it:   uncertainIt,
			mode: uncertain.ModeEndTurn,
			ctrl: agent.Control{End: true, Reason: uncertain.Reason},
		},
		{
			name:     "uncertain, fail mode",
			it:       uncertainIt,
			mode:     uncertain.ModeFailTurn,
			failText: "agent: outcome unknown: tool call c2 (send)",
		},
		{
			name: "uncertain with a suspended call, fail mode",
			it:   agent.Iteration{Results: uncertainIt.Results, Pending: []string{"c3"}},
			mode: uncertain.ModeFailTurn,
			ctrl: agent.Control{End: true, Reason: uncertain.Reason},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, err := uncertain.Decide(tt.it, tt.mode)
			if ctrl != tt.ctrl {
				t.Errorf("Control = %+v, want %+v", ctrl, tt.ctrl)
			}
			if tt.failText == "" {
				if err != nil {
					t.Errorf("error = %v, want none", err)
				}
				return
			}
			if err == nil || err.Error() != tt.failText || !errors.Is(err, agent.ErrOutcomeUnknown) {
				t.Errorf("error = %v, want %q wrapping agent.ErrOutcomeUnknown", err, tt.failText)
			}
		})
	}
}

// TestSkipper_sequentialBatch runs Stop's sequential case through agent.Loop
// without session, in both modes.
func TestSkipper_sequentialBatch(t *testing.T) {
	tests := []struct {
		name string
		mode uncertain.Mode
		// expected
		status agent.Status
		reason string
	}{
		{name: "end turn", mode: uncertain.ModeEndTurn, status: agent.StatusSettled, reason: uncertain.Reason},
		{name: "fail turn", mode: uncertain.ModeFailTurn, status: agent.StatusFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var reads, writes atomic.Int32
			m := Script(
				Calls("", Call("c1", "read", `{}`), Call("c2", "send", `{}`), Call("c3", "write", `{}`)),
				Reply("never"),
			)
			outcome, rec := executorTurn{
				model: m,
				tools: []agent.Tool{counter("read", true, &reads), unsure("send", false), counter("write", false, &writes)},
				mode:  tt.mode,
			}.run(t)
			if outcome.Status != tt.status || outcome.Reason != tt.reason {
				t.Fatalf("outcome = %+v, want status %v reason %q", outcome, tt.status, tt.reason)
			}
			if tt.status == agent.StatusFailed && !errors.Is(outcome.Err, agent.ErrOutcomeUnknown) {
				t.Fatalf("outcome error = %v, want agent.ErrOutcomeUnknown", outcome.Err)
			}
			// The skipped call still has its ToolStarted: middleware runs after it.
			if got := agenttest.Outline(rec.Facts()); got != "A S0 R0 S1 R1 S2 R2" {
				t.Fatalf("facts = %q", got)
			}
			res := recordedResults(rec)
			if reads.Load() != 1 || !agent.IsAmbiguous(res["c2"]) || writes.Load() != 0 || !isSkipped(res["c3"]) {
				t.Fatalf("reads = %d, writes = %d, results = %+v", reads.Load(), writes.Load(), res)
			}
			if n := len(m.Requests()); n != 1 {
				t.Fatalf("model called %d times", n)
			}
		})
	}
}

func TestSkipper_certainBatchGoesOn(t *testing.T) {
	var runs atomic.Int32
	m := Script(Calls("", Call("c1", "write", `{}`)), Reply("done"))
	outcome, _ := executorTurn{
		model: m,
		tools: []agent.Tool{counter("write", false, &runs)},
		mode:  uncertain.ModeFailTurn,
	}.run(t)
	if outcome.Status != agent.StatusSettled || outcome.Reason != agent.ReasonStop || runs.Load() != 1 {
		t.Fatalf("outcome = %+v, runs = %d", outcome, runs.Load())
	}
	if n := len(m.Requests()); n != 2 {
		t.Fatalf("model called %d times", n)
	}
}

func TestSkipper_parallelWaitingCalls(t *testing.T) {
	var runs atomic.Int32
	m := Script(Calls("", Call("c1", "probe", `{}`), Call("c2", "read", `{}`), Call("c3", "read", `{}`)), Reply("never"))
	outcome, rec := executorTurn{
		model:       m,
		tools:       []agent.Tool{unsure("probe", true), counter("read", true, &runs)},
		maxParallel: 1,
	}.run(t)
	if outcome.Reason != uncertain.Reason {
		t.Fatalf("outcome = %+v", outcome)
	}
	res := recordedResults(rec)
	if runs.Load() != 0 || !isSkipped(res["c2"]) || !isSkipped(res["c3"]) {
		t.Fatalf("runs = %d, results = %+v", runs.Load(), res)
	}
}

// TestSkipper_suspendedCall checks that ModeFailTurn suspends a turn whose
// batch has a suspended call, rather than failing it with that call left
// without a result.
func TestSkipper_suspendedCall(t *testing.T) {
	approve := agent.NamedGate{Name: "approve", Fn: func(_ context.Context, call agent.Call) agent.Verdict {
		if call.Name == "write" {
			return agent.Verdict{Suspend: &agent.Suspend{Reason: "approve"}}
		}
		return agent.Allow()
	}}
	var writes atomic.Int32
	m := Script(Calls("", Call("c1", "send", `{}`), Call("c2", "write", `{}`)), Reply("never"))
	outcome, rec := executorTurn{
		model: m,
		tools: []agent.Tool{unsure("send", false), counter("write", false, &writes)},
		gates: []agent.NamedGate{approve},
		mode:  uncertain.ModeFailTurn,
	}.run(t)
	if outcome.Status != agent.StatusSuspended || !slices.Equal(outcome.Pending, []string{"c2"}) {
		t.Fatalf("outcome = %+v, want suspended on c2", outcome)
	}
	if got := agenttest.Outline(rec.Facts()); got != "A P1 S0 R0" || writes.Load() != 0 {
		t.Fatalf("facts = %q, writes = %d", got, writes.Load())
	}
}

// TestSkipper_HasRecordedUncertain resumes a batch whose recorded result is
// uncertain, as a turn executor does from its own record.
func TestSkipper_HasRecordedUncertain(t *testing.T) {
	msg := ai.Message{Role: ai.RoleAssistant, Content: []ai.Part{
		{Type: ai.PartToolCall, ToolCall: new(Call("c1", "send", `{}`))},
		{Type: ai.PartToolCall, ToolCall: new(Call("c2", "write", `{}`))},
	}}
	tests := []struct {
		name        string
		hasRecorded bool // the turn executor sets HasRecordedUncertain
		// expected
		writes int32
	}{
		{name: "asked", hasRecorded: true, writes: 0},
		{name: "not asked", hasRecorded: false, writes: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			batch := agent.NewBatch(msg, "a")
			batch.Calls[0].Status = agent.CallDone
			batch.Calls[0].Result = &agent.ToolResult{StepID: "r1", CallID: "c1", Name: "send", Result: agent.AmbiguousResult()}
			skipper := &uncertain.Skipper{}
			if tt.hasRecorded {
				skipper.HasRecordedUncertain = func(context.Context) bool {
					return slices.ContainsFunc(batch.Calls, func(bc agent.BatchCall) bool {
						return bc.Result != nil && agent.IsAmbiguous(bc.Result.Result)
					})
				}
			}
			var writes atomic.Int32
			m := Script(Reply("never"))
			outcome, rec := executorTurn{
				model:   m,
				tools:   []agent.Tool{unsure("send", false), counter("write", false, &writes)},
				skipper: skipper,
				start:   agent.Start{Batch: batch},
			}.run(t)
			// Decide sees the recorded result either way.
			if outcome.Reason != uncertain.Reason || len(m.Requests()) != 0 {
				t.Fatalf("outcome = %+v, model calls = %d", outcome, len(m.Requests()))
			}
			if writes.Load() != tt.writes || isSkipped(recordedResults(rec)["c2"]) != tt.hasRecorded {
				t.Fatalf("writes = %d, c2 = %+v", writes.Load(), recordedResults(rec)["c2"])
			}
		})
	}
}

func TestSkipper_Observe(t *testing.T) {
	ran := func(context.Context, agent.Call) agent.Result { return agent.TextResult("ran") }
	ambiguous := agent.AmbiguousResult()
	tests := []struct {
		name   string
		events []agent.Event
		reset  bool
		// expected
		skipped bool
	}{
		{name: "nothing observed"},
		{
			name:    "uncertain result",
			events:  []agent.Event{{Kind: agent.EventToolDone, CallID: "c1", Result: &ambiguous}},
			skipped: true,
		},
		{
			name:   "uncertain result, then reset",
			events: []agent.Event{{Kind: agent.EventToolDone, CallID: "c1", Result: &ambiguous}},
			reset:  true,
		},
		{
			name:   "uncertain nested result",
			events: []agent.Event{{Kind: agent.EventToolDone, CallID: "n1", ParentCallID: "c1", Result: &ambiguous}},
		},
		{
			name:   "progress snapshot",
			events: []agent.Event{{Kind: agent.EventToolUpdate, CallID: "c1", Result: &ambiguous}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			skipper := &uncertain.Skipper{}
			for _, ev := range tt.events {
				skipper.Observe(t.Context(), ev)
			}
			if tt.reset {
				skipper.Reset()
			}
			res := skipper.Middleware()(ran)(t.Context(), agent.Call{ID: "c2", Name: "write"})
			if isSkipped(res) != tt.skipped {
				t.Fatalf("result = %+v, want skipped = %v", res, tt.skipped)
			}
		})
	}
}
