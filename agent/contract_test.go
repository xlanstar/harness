package agent_test

// Tests that pin the Loop contract (docs/design.md §10.1) where agent_test.go
// does not; the table there names them.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	. "github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/agent/agenttest"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/aitest"
)

// suspendGate suspends the calls whose arguments are {"suspend":true}.
var suspendGate = NamedGate{Name: "g", Fn: func(_ context.Context, call Call) Verdict {
	if string(call.Args) == `{"suspend":true}` {
		return Verdict{Suspend: &Suspend{Reason: "wait"}}
	}
	return Allow()
}}

// contractTools returns tools named after what they do: "parallel" and
// "sequential" answer "ok", "suspend" suspends, and "cancel" calls cancel.
func contractTools(cancel context.CancelFunc) []Tool {
	ok := func(context.Context, json.RawMessage) Result { return TextResult("ok") }
	return []Tool{
		funcTool{spec: ToolSpec{Name: "parallel", Annotations: Annotations{ReadOnly: true}}, fn: ok},
		funcTool{spec: ToolSpec{Name: "sequential"}, fn: ok},
		funcTool{spec: ToolSpec{Name: "suspend"}, fn: func(context.Context, json.RawMessage) Result {
			return Result{Suspend: &Suspend{Reason: "wait"}}
		}},
		funcTool{spec: ToolSpec{Name: "cancel"}, fn: func(context.Context, json.RawMessage) Result {
			cancel()
			return TextResult("cancelled")
		}},
	}
}

// scripted returns a model answering with responses by call count, for the
// model field of the tests below.
func scripted(responses ...aitest.Response) func(context.CancelFunc) ModelFunc {
	return func(context.CancelFunc) ModelFunc {
		m := aitest.Script(responses...)
		m.ByCall = true // the hooks send an empty request every time
		return m.Stream
	}
}

// newBatch returns a batch of calls whose assistant message holds them.
func newBatch(calls ...BatchCall) Batch {
	parts := make([]ai.Part, 0, len(calls))
	for _, bc := range calls {
		parts = append(parts, ai.Part{Type: ai.PartToolCall, ToolCall: &bc.Call})
	}
	return Batch{Assistant: ai.Message{Role: ai.RoleAssistant, Content: parts}, AssistantID: "a", Calls: calls}
}

func newCall(id, name, args string) BatchCall {
	return BatchCall{Call: aitest.Call(id, name, args)}
}

// funcHooks are Hooks whose AfterIteration is a function; nil answers
// Control{}.
type funcHooks struct {
	model          ModelFunc
	afterIteration func(context.Context, Iteration) (Control, error)
}

func (h funcHooks) PrepareModel(context.Context, error) (Prepared, error) {
	return Prepared{Request: ai.ChatRequest{}, Model: h.model}, nil
}

func (h funcHooks) AfterIteration(ctx context.Context, it Iteration) (Control, error) {
	if h.afterIteration == nil {
		return Control{}, nil
	}
	return h.afterIteration(ctx, it)
}

func (funcHooks) BeforeSettle(context.Context) (Control, error) { return Control{}, nil }

// checkStopsAtFailedCommit runs run with a Recorder that never fails and
// checks the facts against outline, then once per fact with the Recorder
// failing at it: run must end with ErrCommitFailed and call Commit no more
// (Loop contract item 1).
func checkStopsAtFailedCommit(t *testing.T, outline string, run func(rec *agenttest.Recorder) error) {
	t.Helper()
	baseline := &agenttest.Recorder{}
	if err := run(baseline); err != nil {
		t.Fatalf("run without failure: %v", err)
	}
	if got := agenttest.Outline(baseline.Facts()); got != outline {
		t.Fatalf("facts without failure = %q, want %q", got, outline)
	}
	total := len(baseline.Commits())
	for failAt := 1; failAt <= total; failAt++ {
		rec := &agenttest.Recorder{FailAt: failAt}
		if err := run(rec); !errors.Is(err, agenttest.ErrCommitFailed) {
			t.Errorf("commit %d of %d failing: error = %v, want ErrCommitFailed", failAt, total, err)
		}
		if calls := len(rec.Commits()); calls != failAt {
			t.Errorf("commit %d of %d failing: Commit called %d times, want %d (facts %q)",
				failAt, total, calls, failAt, agenttest.Outline(rec.Facts()))
		}
	}
}

// TestLoop_Run_commitFailed pins Loop contract item 1: once Commit returns
// an error, Run ends with it and calls Commit no more, whichever fact
// failed.
func TestLoop_Run_commitFailed(t *testing.T) {
	twoCalls, err := aitest.Calls("", aitest.Call("c0", "parallel", `{}`), aitest.Call("c1", "parallel", `{}`))(
		ai.ChatRequest{},
	)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name  string
		model func(cancel context.CancelFunc) ModelFunc
		// expected
		outline string // facts when no commit fails
	}{
		{
			name: "sequential tools then a reply",
			model: scripted(
				aitest.Calls("", aitest.Call("c0", "sequential", `{}`), aitest.Call("c1", "sequential", `{}`)),
				aitest.Reply("done"),
			),
			outline: "A S0 R0 S1 R1 A",
		},
		{
			name: "parallel tools then a reply",
			model: scripted(
				aitest.Calls("", aitest.Call("c0", "parallel", `{}`), aitest.Call("c1", "parallel", `{}`)),
				aitest.Reply("done"),
			),
			outline: "A S0 S1 R0 R1 A",
		},
		{
			name: "suspended at a gate and at a tool",
			model: scripted(aitest.Calls("",
				aitest.Call("c0", "parallel", `{"suspend":true}`),
				aitest.Call("c1", "suspend", `{}`),
				aitest.Call("c2", "sequential", `{}`),
			)),
			outline: "A P0 S1 P1 S2 R2",
		},
		{
			name:    "model failed after text",
			model:   scripted(aitest.FailAfter(ai.AssistantText("partial"), errors.New("boom"))),
			outline: "A",
		},
		{
			name: "cancelled while streaming tool calls",
			model: func(cancel context.CancelFunc) ModelFunc {
				return cancellingModel(twoCalls, cancel, false)
			},
			outline: "A R0 R1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkStopsAtFailedCommit(t, tt.outline, func(rec *agenttest.Recorder) error {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				exec, err := NewExecutor(contractTools(cancel), []NamedGate{suspendGate}, nil)
				if err != nil {
					t.Fatal(err)
				}
				loop := Loop{Exec: exec, Hooks: funcHooks{model: tt.model(cancel)}, Commit: rec.Commit, Emit: func(Event) {}}
				_, err = loop.Run(ctx, Start{})
				return err
			})
		})
	}
}

// TestExecutor_RunBatch_commitFailed pins Loop contract item 1 for
// RunBatch called directly.
func TestExecutor_RunBatch_commitFailed(t *testing.T) {
	tests := []struct {
		name  string
		batch Batch
		// expected
		outline string // facts when no commit fails
	}{
		{name: "parallel", batch: toolBatch("parallel", 3), outline: "S0 S1 S2 R0 R1 R2"},
		{name: "sequential", batch: toolBatch("sequential", 2), outline: "S0 R0 S1 R1"},
		{
			name: "suspended at a gate and at a tool",
			batch: newBatch(
				newCall("c0", "parallel", `{"suspend":true}`),
				newCall("c1", "suspend", `{}`),
				newCall("c2", "parallel", `{}`),
			),
			outline: "P0 S1 P1 S2 R2",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exec, err := NewExecutor(contractTools(func() {}), []NamedGate{suspendGate}, nil)
			if err != nil {
				t.Fatal(err)
			}
			checkStopsAtFailedCommit(t, tt.outline, func(rec *agenttest.Recorder) error {
				_, _, err := exec.RunBatch(t.Context(), tt.batch, BatchEnv{Commit: rec.Commit, Emit: func(Event) {}})
				return err
			})
		})
	}
}

// TestLoop_Run_commitAfterCancel pins Loop contract item 2: the facts
// recorded after the run was cancelled (the reply and its aborted results,
// the results of tools already running) reach Commit with a cancelled ctx.
func TestLoop_Run_commitAfterCancel(t *testing.T) {
	twoCalls, err := aitest.Calls("", aitest.Call("c0", "sequential", `{}`), aitest.Call("c1", "sequential", `{}`))(
		ai.ChatRequest{},
	)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name  string
		model func(cancel context.CancelFunc) ModelFunc
		// expected
		commits string // Outline of each call, with * when its ctx was cancelled
		results []string
	}{
		{
			name: "reply completed at cancel",
			model: func(cancel context.CancelFunc) ModelFunc {
				return cancellingModel(twoCalls, cancel, true)
			},
			commits: "A* R0* R1*",
			results: []string{AbortedResult().Text(), AbortedResult().Text()},
		},
		{
			name: "reply cut short",
			model: func(cancel context.CancelFunc) ModelFunc {
				return cancellingModel(twoCalls, cancel, false)
			},
			commits: "A* R0* R1*",
			results: []string{AbortedResult().Text(), AbortedResult().Text()},
		},
		{
			name:    "sequential tool cancels",
			model:   scripted(aitest.Calls("", aitest.Call("c0", "cancel", `{}`), aitest.Call("c1", "sequential", `{}`))),
			commits: "A S0 R0* R1*",
			results: []string{"cancelled", AbortedResult().Text()},
		},
		{
			name: "parallel tool running at cancel",
			model: scripted(aitest.Calls("",
				aitest.Call("c0", "cancelOthers", `{}`),
				aitest.Call("c1", "waitCancel", `{}`),
			)),
			commits: "A S0 S1 R0* R1*",
			results: []string{"cancelled", "finished after cancel"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			waiting := make(chan struct{})
			tools := append(contractTools(cancel),
				funcTool{
					spec: ToolSpec{Name: "cancelOthers", Parallel: true},
					fn: func(context.Context, json.RawMessage) Result {
						<-waiting // the other call has started: cancel while it runs
						cancel()
						return TextResult("cancelled")
					},
				},
				funcTool{
					spec: ToolSpec{Name: "waitCancel", Parallel: true},
					fn: func(ctx context.Context, _ json.RawMessage) Result {
						close(waiting)
						<-ctx.Done()
						return TextResult("finished after cancel")
					},
				},
			)
			exec, err := NewExecutor(tools, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			rec := &agenttest.Recorder{}
			loop := Loop{Exec: exec, Hooks: funcHooks{model: tt.model(cancel)}, Commit: rec.Commit, Emit: func(Event) {}}

			out, err := loop.Run(ctx, Start{})

			if err != nil || out.Status != StatusAborted {
				t.Fatalf("Run = %+v, %v; want StatusAborted", out, err)
			}
			var commits, results []string
			for _, c := range rec.Commits() {
				word := agenttest.Outline([]Fact{c.Fact})
				if c.CtxErr != nil {
					word += "*"
				}
				commits = append(commits, word)
				if c.Fact.Kind == FactToolResult {
					results = append(results, c.Fact.Message.Text())
				}
			}
			if got := strings.Join(commits, " "); got != tt.commits {
				t.Errorf("commits = %q, want %q", got, tt.commits)
			}
			if !slices.Equal(results, tt.results) {
				t.Errorf("results = %q, want %q", results, tt.results)
			}
		})
	}
}

// TestExecutor_RunBatch_startedID pins Loop contract item 3: a tool call
// sees as StepFrom(ctx).StepID the ID Commit returned for its ToolStarted,
// or BatchCall.StartedID for a recovered call that already started,
// whether the batch runs in parallel or sequentially.
func TestExecutor_RunBatch_startedID(t *testing.T) {
	stepID := func(ctx context.Context, _ json.RawMessage) Result { return TextResult(StepFrom(ctx).StepID) }
	tools := []Tool{
		funcTool{spec: ToolSpec{Name: "parallel", Annotations: Annotations{ReadOnly: true}, Replay: ReplaySafe}, fn: stepID},
		funcTool{spec: ToolSpec{Name: "sequential", Replay: ReplaySafe}, fn: stepID},
	}
	exec, err := NewExecutor(tools, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"parallel", "sequential"} {
		t.Run(tool, func(t *testing.T) {
			started := newCall("c0", tool, `{}`)
			started.Status, started.StartedID = CallStarted, "old-0"
			resumedAtTool := newCall("c2", tool, `{}`)
			resumedAtTool.Status, resumedAtTool.StartedID = CallStarted, "old-2"
			resumedAtTool.Resumed, resumedAtTool.Layer, resumedAtTool.Payload = true, LayerTool, json.RawMessage(`"p"`)
			rec := &agenttest.Recorder{}

			it, _, err := exec.RunBatch(
				t.Context(),
				newBatch(started, newCall("c1", tool, `{}`), resumedAtTool),
				BatchEnv{Commit: rec.Commit, Emit: func(Event) {}},
			)
			if err != nil {
				t.Fatalf("RunBatch: %v", err)
			}
			var newStartedID string
			for _, c := range rec.Commits() {
				if c.Fact.Kind == FactToolStarted {
					if newStartedID != "" || c.Fact.Index != 1 {
						t.Fatalf("facts = %q, want one ToolStarted, for call 1", agenttest.Outline(rec.Facts()))
					}
					newStartedID = c.ID
				}
			}
			expected := []string{"old-0", newStartedID, "old-2"}
			if got := resultTexts(it); !slices.Equal(got, expected) {
				t.Errorf("StepIDs seen = %q, want %q", got, expected)
			}
		})
	}
}

// TestExecutor_RunBatch_gateOrder pins Loop contract item 5: the gates of
// a batch run one call at a time, in the original order, each call through
// its gates in registration order (from the suspending one for a call
// resumed there), and all of them before any ToolStarted.
func TestExecutor_RunBatch_gateOrder(t *testing.T) {
	tests := []struct {
		name string
		tool string
		// expected
		trace string
	}{
		{
			name:  "parallel",
			tool:  "parallel",
			trace: "g@c0 h@c0 g@c1 h@c1 h@c2 g@c4 P4 S0 S1 S2 R0 R1 R2",
		},
		{
			name:  "sequential",
			tool:  "sequential",
			trace: "g@c0 h@c0 g@c1 h@c1 h@c2 g@c4 P4 S0 R0 S1 R1 S2 R2",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var trace []string
			var inGate atomic.Int32
			traced := func(gate NamedGate) NamedGate {
				return NamedGate{Name: gate.Name, Fn: func(ctx context.Context, call Call) Verdict {
					if inGate.Add(1) > 1 {
						t.Errorf("gate %s for %s runs while another gate runs", gate.Name, call.ID)
					}
					defer inGate.Add(-1)
					trace = append(trace, gate.Name+"@"+call.ID)
					return gate.Fn(ctx, call)
				}}
			}
			allow := NamedGate{Name: "h", Fn: func(context.Context, Call) Verdict { return Allow() }}
			exec, err := NewExecutor(contractTools(func() {}), []NamedGate{traced(suspendGate), traced(allow)}, nil)
			if err != nil {
				t.Fatal(err)
			}
			resumedAtSecondGate := newCall("c2", tt.tool, `{}`)
			resumedAtSecondGate.Status, resumedAtSecondGate.Layer = CallResumed, "h"
			suspended := newCall("c3", tt.tool, `{}`)
			suspended.Status, suspended.Layer = CallSuspended, "g"
			done := newCall("c5", tt.tool, `{}`)
			done.Status, done.Result = CallDone, &ToolResult{CallID: "c5", Result: TextResult("earlier")}
			batch := newBatch(
				newCall("c0", tt.tool, `{}`),
				newCall("c1", tt.tool, `{}`),
				resumedAtSecondGate,
				suspended,
				newCall("c4", tt.tool, `{"suspend":true}`),
				done,
			)
			rec := &agenttest.Recorder{OnCommit: func(f Fact) { trace = append(trace, agenttest.Outline([]Fact{f})) }}

			_, _, err = exec.RunBatch(t.Context(), batch, BatchEnv{Commit: rec.Commit, Emit: func(Event) {}})
			if err != nil {
				t.Fatalf("RunBatch: %v", err)
			}
			if got := strings.Join(trace, " "); got != tt.trace {
				t.Errorf("trace = %q, want %q", got, tt.trace)
			}
		})
	}
}

// TestLoop_Run_cancelLeavesCallsOpen pins the exceptions of Loop contract
// item 8: the Loop gives no result to calls suspended at a gate or a tool
// before the cancellation, nor to a Start.Batch or Control.Batch whose ctx
// was cancelled before it ran, and Outcome does not list them.
func TestLoop_Run_cancelLeavesCallsOpen(t *testing.T) {
	tests := []struct {
		name                 string
		isCancelledBeforeRun bool
		model                func(cancel context.CancelFunc) ModelFunc
		start                Start
		// afterIteration cancels the run and returns a Control.Batch when set.
		afterIteration *Batch
		// expected
		outline string
	}{
		{
			name: "suspended at a gate",
			model: scripted(aitest.Calls("",
				aitest.Call("c0", "cancel", `{}`),
				aitest.Call("c1", "parallel", `{"suspend":true}`),
			)),
			outline: "A P1 S0 R0",
		},
		{
			name:    "suspended at a tool",
			model:   scripted(aitest.Calls("", aitest.Call("c0", "suspend", `{}`), aitest.Call("c1", "cancel", `{}`))),
			outline: "A S0 P0 S1 R1",
		},
		{
			name:  "suspended in an earlier run",
			model: scripted(),
			start: Start{Batch: new(newBatch(
				newCall("c0", "cancel", `{}`),
				BatchCall{Call: aitest.Call("c1", "parallel", `{"suspend":true}`), Status: CallSuspended, Layer: "g"},
			))},
			outline: "S0 R0",
		},
		{
			name:                 "Start.Batch cancelled before the run",
			isCancelledBeforeRun: true,
			model:                scripted(),
			start:                Start{Batch: new(newBatch(newCall("c0", "sequential", `{}`), newCall("c1", "parallel", `{}`)))},
			outline:              "",
		},
		{
			name:           "Control.Batch cancelled before it runs",
			model:          scripted(aitest.Reply("done")),
			afterIteration: new(newBatch(newCall("c0", "sequential", `{}`))),
			outline:        "A",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.isCancelledBeforeRun {
				cancel()
			}
			exec, err := NewExecutor(contractTools(cancel), []NamedGate{suspendGate}, nil)
			if err != nil {
				t.Fatal(err)
			}
			h := funcHooks{model: tt.model(cancel)}
			if tt.afterIteration != nil {
				h.afterIteration = func(context.Context, Iteration) (Control, error) {
					cancel()
					return Control{Batch: tt.afterIteration}, nil
				}
			}
			rec := &agenttest.Recorder{}
			loop := Loop{Exec: exec, Hooks: h, Commit: rec.Commit, Emit: func(Event) {}}

			out, err := loop.Run(ctx, tt.start)

			if err != nil || out.Status != StatusAborted || len(out.Pending) != 0 {
				t.Fatalf("Run = %+v, %v; want StatusAborted without Pending", out, err)
			}
			if got := agenttest.Outline(rec.Facts()); got != tt.outline {
				t.Errorf("facts = %q, want %q", got, tt.outline)
			}
		})
	}
}

// TestLoop_Run_modelPanickedWhenCancelled pins Loop contract item 10 when
// cancelled: a model panic ends the run as aborted (items 8 and 9) with
// Outcome.Err wrapping ErrModelPanicked, and the Path records a
// cancellation, not the panic.
func TestLoop_Run_modelPanickedWhenCancelled(t *testing.T) {
	tests := []struct {
		name string
		text string // streamed before the cancellation
		// expected
		outline string
	}{
		{name: "after text", text: "partial", outline: "A"},
		{name: "before any output", outline: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			model := func(context.Context, ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
				return func(yield func(ai.Chunk, error) bool) {
					if tt.text != "" && !yield(ai.Chunk{Type: ai.PartText, Text: tt.text}, nil) {
						return
					}
					cancel()
					panic("kaboom")
				}
			}
			exec, err := NewExecutor(nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			rec := &agenttest.Recorder{}
			loop := Loop{Exec: exec, Hooks: funcHooks{model: model}, Commit: rec.Commit, Emit: func(Event) {}}

			out, err := loop.Run(ctx, Start{})

			if err != nil || out.Status != StatusAborted {
				t.Fatalf("Run = %+v, %v; want StatusAborted", out, err)
			}
			const expected = "model panicked: kaboom"
			if !errors.Is(out.Err, ErrModelPanicked) || out.Err.Error() != expected {
				t.Errorf("Outcome.Err = %v, want %q wrapping ErrModelPanicked", out.Err, expected)
			}
			facts := rec.Facts()
			if got := agenttest.Outline(facts); got != tt.outline {
				t.Fatalf("facts = %q, want %q", got, tt.outline)
			}
			for _, f := range facts {
				if f.Err != nil || f.Message.StopReason != ai.StopAborted || f.Message.Text() != tt.text {
					t.Errorf("reply = %q (stop %q, err %v), want %q (stop %q, no err)",
						f.Message.Text(), f.Message.StopReason, f.Err, tt.text, ai.StopAborted)
				}
			}
		})
	}
}

// TestLoop_Run_textDeltaSynchronous pins Loop contract item 12: each
// EventTextDelta is emitted inside the yield of its chunk, before the model
// produces the next one, and all deltas of a call precede its assistant
// Commit and EventModelDone.
func TestLoop_Run_textDeltaSynchronous(t *testing.T) {
	chunks := []ai.Chunk{
		{Index: 0, Type: ai.PartThinking, Text: "th"},
		{Index: 0, Text: "ink"},
		{Index: 1, Type: ai.PartText, Text: "he"},
		{Index: 1}, // no text: no delta
		{Index: 1, Text: "llo"},
		{StopReason: ai.StopEnd},
	}
	var trace []string // the run is on one goroutine
	model := func(context.Context, ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
		return func(yield func(ai.Chunk, error) bool) {
			for i, chunk := range chunks {
				trace = append(trace, fmt.Sprint("yield ", i))
				if !yield(chunk, nil) {
					return
				}
				trace = append(trace, fmt.Sprint("yielded ", i))
			}
		}
	}
	exec, err := NewExecutor(nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rec := &agenttest.Recorder{OnCommit: func(f Fact) { trace = append(trace, "commit "+agenttest.Outline([]Fact{f})) }}
	loop := Loop{
		Exec:   exec,
		Hooks:  funcHooks{model: model},
		Commit: rec.Commit,
		Emit: func(e Event) {
			switch e.Kind {
			case EventTextDelta:
				trace = append(trace, fmt.Sprintf("delta %q thinking=%v", e.Text, e.Thinking))
			case EventModelDone:
				trace = append(trace, "model done")
			}
		},
	}

	out, err := loop.Run(t.Context(), Start{})

	if err != nil || out.Status != StatusSettled {
		t.Fatalf("Run = %+v, %v; want StatusSettled", out, err)
	}
	expected := []string{
		"yield 0", `delta "th" thinking=true`, "yielded 0",
		"yield 1", `delta "ink" thinking=true`, "yielded 1",
		"yield 2", `delta "he" thinking=false`, "yielded 2",
		"yield 3", "yielded 3",
		"yield 4", `delta "llo" thinking=false`, "yielded 4",
		"yield 5", "yielded 5",
		"commit A", "model done",
	}
	if !slices.Equal(trace, expected) {
		t.Errorf("trace =\n%q\nwant\n%q", trace, expected)
	}
}
