package limit_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/agent/agenttest"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/limit"
	. "github.com/xlanstar/harness/session/sessiontest"
)

// budgetHooks are the agent.Hooks of a turn executor using a Budget,
// without package session.
type budgetHooks struct {
	model  agent.ModelFunc
	budget *limit.Budget
	tools  []ai.ToolDecl
	// afterDecide, if set, runs in AfterIteration after Decide.
	afterDecide func(agent.Iteration)
}

func (h budgetHooks) PrepareModel(context.Context, error) (agent.Prepared, error) {
	return agent.Prepared{
		Request: ai.ChatRequest{Messages: []ai.Message{ai.UserText("go")}, Tools: h.tools},
		Model:   agent.ChainModel(h.model, h.budget.ModelMiddleware()),
	}, nil
}

func (h budgetHooks) AfterIteration(_ context.Context, it agent.Iteration) (agent.Control, error) {
	control := h.budget.Decide()
	if h.afterDecide != nil {
		h.afterDecide(it)
	}
	return control, nil
}

func (budgetHooks) BeforeSettle(context.Context) (agent.Control, error) {
	return agent.Control{}, nil
}

// budgetTurn is one agent.Loop run of a turn executor using a Budget.
type budgetTurn struct {
	limit   limit.Limit
	model   *Model
	tools   []agent.Tool
	earlier ai.Usage
	budget  *limit.Budget // nil: a new one, from limit and earlier
	start   agent.Start
	// afterDecide, if set, runs in AfterIteration after Decide, with the
	// Budget.
	afterDecide func(*limit.Budget, agent.Iteration)
}

// run runs the turn, recording its facts in a Recorder and counting them in
// the Budget.
func (bt budgetTurn) run(t *testing.T) (agent.Outcome, *agenttest.Recorder) {
	t.Helper()
	budget := bt.budget
	if budget == nil {
		var err error
		if budget, err = limit.NewBudget(bt.limit, bt.earlier); err != nil {
			t.Fatal(err)
		}
	}
	exec, err := agent.NewExecutor(
		bt.tools,
		[]agent.NamedGate{{Name: limit.Name, Fn: budget.Gate}},
		[]agent.ToolMiddleware{bt.limit.ToolMiddleware()},
	)
	if err != nil {
		t.Fatal(err)
	}
	var decls []ai.ToolDecl
	for _, spec := range exec.Specs() {
		decls = append(decls, spec.Decl())
	}
	hooks := budgetHooks{model: bt.model.Stream, budget: budget, tools: decls}
	if bt.afterDecide != nil {
		hooks.afterDecide = func(it agent.Iteration) { bt.afterDecide(budget, it) }
	}
	bt.model.ByCall = true // the hooks send the same request every time
	rec := &agenttest.Recorder{}
	loop := agent.Loop{
		Exec:  exec,
		Hooks: hooks,
		Commit: func(ctx context.Context, f agent.Fact) (string, error) {
			id, err := rec.Commit(ctx, f)
			if err == nil {
				budget.Record(f)
			}
			return id, err
		},
		Emit: func(agent.Event) {},
	}
	outcome, err := loop.Run(t.Context(), bt.start)
	if err != nil {
		t.Fatal(err)
	}
	return outcome, rec
}

// lastCalls returns which requests were last calls, checking that each is
// made as lastCall says: a last call ends with the final prompt and asks
// for no tool call, or has no tools; the others keep their tools.
func lastCalls(t *testing.T, m *Model, lastCall limit.LastCall) []bool {
	t.Helper()
	var out []bool
	for i, req := range m.Requests() {
		msgs := req.Messages
		isLast := msgs[len(msgs)-1].Text() == limit.DefaultFinalPrompt
		isToolChoiceNone := req.ToolChoice.Mode == ai.ToolChoiceNone
		hasTools := len(req.Tools) > 0
		var isShaped bool
		switch {
		case !isLast:
			isShaped = hasTools && !isToolChoiceNone
		case lastCall == limit.LastCallRemoveTools:
			isShaped = !hasTools && req.ToolChoice == ai.ToolChoice{}
		default:
			isShaped = hasTools && isToolChoiceNone
		}
		if !isShaped {
			t.Fatalf("request %d: last call %v, %d tools, tool choice %q", i, isLast, len(req.Tools), req.ToolChoice.Mode)
		}
		out = append(out, isLast)
	}
	return out
}

// blockedResults returns how many results a Recorder recorded for calls a
// gate blocked over a limit.
func blockedResults(rec *agenttest.Recorder) int {
	var n int
	for _, f := range rec.Facts() {
		if f.Kind == agent.FactToolResult && strings.HasPrefix(f.Message.Text(), "Tool call blocked") {
			n++
		}
	}
	return n
}

func TestNewBudget(t *testing.T) {
	tests := []struct {
		name    string
		l       limit.Limit
		errText string // non-empty: NewBudget fails with an error containing it
	}{
		{name: "zero value", l: limit.Limit{}},
		{name: "remove tools", l: limit.Limit{MaxModelCalls: 3, LastCall: limit.LastCallRemoveTools}},
		{name: "negative limit", l: limit.Limit{MaxTurnUSD: -1}, errText: "limit: negative limit"},
		{name: "unknown last call", l: limit.Limit{LastCall: 7}, errText: "limit: unknown last call 7"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			budget, err := limit.NewBudget(tt.l, ai.Usage{})
			if tt.errText == "" {
				if err != nil || budget == nil {
					t.Fatalf("NewBudget = %v, %v; want a budget", budget, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.errText) || budget != nil {
				t.Fatalf("NewBudget = %v, %v; want an error containing %q", budget, err, tt.errText)
			}
		})
	}
}

// TestBudget runs TestLimits's turns through agent.Loop with a Budget,
// without package session, with both ways of making the last call.
func TestBudget(t *testing.T) {
	usage := ai.Usage{Input: 90, Output: 10, CostUSD: 0.01} // 100 tokens
	tests := []struct {
		name      string
		l         limit.Limit
		earlier   ai.Usage
		responses []Response
		// expected
		reason  string
		finals  []bool
		runs    int32
		blocked int
	}{
		{
			name:      "model calls",
			l:         limit.Limit{MaxModelCalls: 3},
			responses: []Response{Calls("", echo("c1")), Calls("", echo("c2")), Reply("done")},
			reason:    limit.ReasonModelCalls, finals: []bool{false, false, true}, runs: 2,
		},
		{
			name:      "model calls without tools on the last",
			l:         limit.Limit{MaxModelCalls: 3, LastCall: limit.LastCallRemoveTools},
			responses: []Response{Calls("", echo("c1")), Calls("", echo("c2")), Reply("done")},
			reason:    limit.ReasonModelCalls, finals: []bool{false, false, true}, runs: 2,
		},
		{
			name:      "last call still calls a tool",
			l:         limit.Limit{MaxModelCalls: 2},
			responses: []Response{Calls("", echo("c1")), Calls("", echo("c2"))},
			reason:    limit.ReasonModelCalls, finals: []bool{false, true}, runs: 1, blocked: 1,
		},
		{
			name:      "last call without tools still calls a tool",
			l:         limit.Limit{MaxModelCalls: 2, LastCall: limit.LastCallRemoveTools},
			responses: []Response{Calls("", echo("c1")), Calls("", echo("c2"))},
			reason:    limit.ReasonModelCalls, finals: []bool{false, true}, runs: 1, blocked: 1,
		},
		{
			name:      "answered before the limit",
			l:         limit.Limit{MaxModelCalls: 3},
			responses: []Response{Calls("", echo("c1")), Reply("done")},
			reason:    agent.ReasonStop, finals: []bool{false, false}, runs: 1,
		},
		{
			name:      "tool calls past the limit in a batch",
			l:         limit.Limit{MaxToolCalls: 2},
			responses: []Response{Calls("", echo("c1"), echo("c2"), echo("c3")), Reply("done")},
			reason:    limit.ReasonToolCalls, finals: []bool{false, true}, runs: 2, blocked: 1,
		},
		{
			name:      "tool calls across iterations",
			l:         limit.Limit{MaxToolCalls: 2},
			responses: []Response{Calls("", echo("c1")), Calls("", echo("c2")), Calls("", echo("c3"))},
			reason:    limit.ReasonToolCalls, finals: []bool{false, false, true}, runs: 2, blocked: 1,
		},
		{
			name:      "turn tokens",
			l:         limit.Limit{MaxTurnTokens: 150},
			responses: []Response{Calls("", echo("c1")), Calls("", echo("c2")), Reply("done")},
			reason:    limit.ReasonTokens, finals: []bool{false, false, true}, runs: 2,
		},
		{
			name:      "turn cost",
			l:         limit.Limit{MaxTurnUSD: 0.015},
			responses: []Response{Calls("", echo("c1")), Calls("", echo("c2")), Reply("done")},
			reason:    limit.ReasonCost, finals: []bool{false, false, true}, runs: 2,
		},
		{
			name:      "conversation cost",
			l:         limit.Limit{MaxUSD: 0.02},
			earlier:   ai.Usage{CostUSD: 0.01},
			responses: []Response{Calls("", echo("c1")), Calls("", echo("c2")), Reply("done")},
			reason:    limit.ReasonCost, finals: []bool{false, true}, runs: 1, blocked: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := Script(tt.responses...)
			m.Usage = usage
			var runs atomic.Int32
			outcome, rec := budgetTurn{
				limit:   tt.l,
				model:   m,
				tools:   []agent.Tool{counted("echo", &runs, false)},
				earlier: tt.earlier,
			}.run(t)
			if outcome.Status != agent.StatusSettled || outcome.Reason != tt.reason {
				t.Fatalf("outcome = %+v, want settled with reason %q", outcome, tt.reason)
			}
			if got := lastCalls(t, m, tt.l.LastCall); !slices.Equal(got, tt.finals) {
				t.Fatalf("last calls = %v, want %v", got, tt.finals)
			}
			if runs.Load() != tt.runs {
				t.Fatalf("tool ran %d times, want %d", runs.Load(), tt.runs)
			}
			if n := blockedResults(rec); n != tt.blocked {
				t.Fatalf("%d calls blocked, want %d", n, tt.blocked)
			}
		})
	}
}

// TestBudget_conversationBudgetSpent: a turn that starts with the
// conversation's budget spent fails without calling the model.
func TestBudget_conversationBudgetSpent(t *testing.T) {
	m := Script(Reply("done"))
	outcome, rec := budgetTurn{
		limit:   limit.Limit{MaxUSD: 0.01},
		model:   m,
		earlier: ai.Usage{CostUSD: 0.01},
	}.run(t)
	if outcome.Status != agent.StatusFailed || !errors.Is(outcome.Err, limit.ErrExhausted) {
		t.Fatalf("outcome = %+v, want failed with ErrExhausted", outcome)
	}
	if n := len(m.Requests()); n != 0 || len(rec.Facts()) != 0 {
		t.Fatalf("%d model calls, facts %q; want none", n, agenttest.Outline(rec.Facts()))
	}
}

// TestBudget_AddUsage runs TestCustomUsage's turn with the usage added
// after Decide: it counts toward the next call, without making the call just
// made a last one that was not told so.
func TestBudget_AddUsage(t *testing.T) {
	m := Script(Calls("", echo("c1")), Calls("", echo("c2")), Reply("done"))
	m.Usage = ai.Usage{Input: 90, Output: 10} // 100 tokens
	var runs atomic.Int32
	outcome, _ := budgetTurn{
		limit: limit.Limit{MaxTurnTokens: 250},
		model: m,
		tools: []agent.Tool{counted("echo", &runs, false)},
		afterDecide: func(b *limit.Budget, it agent.Iteration) {
			if it.HasCalled("echo") {
				b.AddUsage(ai.Usage{Input: 100})
			}
		},
	}.run(t)
	if outcome.Reason != limit.ReasonTokens {
		t.Fatalf("outcome = %+v", outcome)
	}
	if got := lastCalls(t, m, limit.LastCallToolChoiceNone); !slices.Equal(got, []bool{false, false, true}) {
		t.Fatalf("last calls = %v", got)
	}
}

// TestBudget_ModelMiddleware_auxiliary: auxiliary calls, which parallel
// tools make here while adding their usage, are never made last calls,
// and fail once the conversation's budget was spent before the turn.
func TestBudget_ModelMiddleware_auxiliary(t *testing.T) {
	aux := Script(Reply("summary"), Reply("summary"), Reply("summary"))
	aux.ByCall = true
	var budget *limit.Budget
	var auxErrs atomic.Int32
	summarize := Tool{
		ToolSpec: agent.ToolSpec{
			Name: "summarize", Schema: json.RawMessage(`{"type":"object"}`),
			Annotations: agent.Annotations{ReadOnly: true},
		},
		Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
			req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("summarize")}, Tools: []ai.ToolDecl{{Name: "echo"}}}
			stream := agent.ChainModel(aux.Stream, budget.ModelMiddleware())
			_, err := ai.Collect(stream(agent.WithStep(ctx, agent.StepInfo{Purpose: "summary"}), req))
			if err != nil {
				auxErrs.Add(1)
				return agent.ResultFromError(err)
			}
			budget.AddUsage(ai.Usage{Input: 10})
			return agent.TextResult("summary")
		},
	}
	l := limit.Limit{MaxModelCalls: 2}
	var err error
	if budget, err = limit.NewBudget(l, ai.Usage{}); err != nil {
		t.Fatal(err)
	}
	calls := []ai.ToolCall{Call("c1", "summarize", `{}`), Call("c2", "summarize", `{}`), Call("c3", "summarize", `{}`)}
	m := Script(Calls("", calls...), Reply("done"))
	outcome, _ := budgetTurn{limit: l, model: m, tools: []agent.Tool{summarize}, budget: budget}.run(t)
	if outcome.Reason != limit.ReasonModelCalls || auxErrs.Load() != 0 {
		t.Fatalf("outcome = %+v, %d aux calls failed", outcome, auxErrs.Load())
	}
	if got := lastCalls(t, m, l.LastCall); !slices.Equal(got, []bool{false, true}) {
		t.Fatalf("last calls = %v", got)
	}
	for i, req := range aux.Requests() {
		if req.ToolChoice.Mode == ai.ToolChoiceNone || len(req.Messages) != 1 {
			t.Fatalf("aux request %d changed: tool choice %q, messages %v", i, req.ToolChoice.Mode, req.Messages)
		}
	}

	spent, err := limit.NewBudget(limit.Limit{MaxTokens: 100}, ai.Usage{Input: 100})
	if err != nil {
		t.Fatal(err)
	}
	stream := agent.ChainModel(aux.Stream, spent.ModelMiddleware())
	ctx := agent.WithStep(t.Context(), agent.StepInfo{Purpose: "summary"})
	if _, err := ai.Collect(stream(ctx, ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}})); !errors.Is(err, limit.ErrExhausted) {
		t.Fatalf("aux call with the budget spent: err = %v, want ErrExhausted", err)
	}
}

// TestBudget_Gate_nestedCalls runs TestNestedCallsAreNotCounted's turn
// with a Budget.
func TestBudget_Gate_nestedCalls(t *testing.T) {
	var runs atomic.Int32
	outer := Tool{
		ToolSpec: agent.ToolSpec{Name: "outer", Schema: json.RawMessage(`{"type":"object"}`), Replay: agent.ReplaySafe},
		Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
			for range 2 {
				if r := agent.ExecuteTool(ctx, "echo", json.RawMessage(`{"text":"x"}`)); r.IsError {
					return r
				}
			}
			return agent.TextResult("ok")
		},
	}
	m := Script(Calls("", Call("c1", "outer", `{}`)), Reply("done"))
	outcome, rec := budgetTurn{
		limit: limit.Limit{MaxToolCalls: 1},
		model: m,
		tools: []agent.Tool{counted("echo", &runs, false), outer},
	}.run(t)
	if outcome.Reason != limit.ReasonToolCalls {
		t.Fatalf("outcome = %+v", outcome)
	}
	if runs.Load() != 2 || blockedResults(rec) != 0 {
		t.Fatalf("nested calls ran %d times, %d blocked", runs.Load(), blockedResults(rec))
	}
}

// TestBudget_Gate_continuedBatch: a run that continues a batch counts its
// calls with a Budget that recorded its assistant message; one that has
// not seen it does not bound the batch.
func TestBudget_Gate_continuedBatch(t *testing.T) {
	msg := ai.Message{Role: ai.RoleAssistant}
	for _, id := range []string{"c1", "c2", "c3"} {
		msg.Content = append(msg.Content, ai.Part{Type: ai.PartToolCall, ToolCall: new(echo(id))})
	}
	tests := []struct {
		name         string
		hasRecorded  bool
		expectedRuns int32
	}{
		{name: "kept budget", hasRecorded: true, expectedRuns: 1},
		{name: "budget that has not seen the batch", expectedRuns: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := limit.Limit{MaxToolCalls: 1}
			budget, err := limit.NewBudget(l, ai.Usage{})
			if err != nil {
				t.Fatal(err)
			}
			if tt.hasRecorded {
				budget.Record(agent.Fact{Kind: agent.FactAssistant, Message: msg})
			}
			var runs atomic.Int32
			_, rec := budgetTurn{
				limit:  l,
				model:  Script(Reply("done")),
				tools:  []agent.Tool{counted("echo", &runs, false)},
				budget: budget,
				start:  agent.Start{Batch: agent.NewBatch(msg, "a1")},
			}.run(t)
			if runs.Load() != tt.expectedRuns || blockedResults(rec) != 3-int(tt.expectedRuns) {
				t.Fatalf("tool ran %d times, %d blocked", runs.Load(), blockedResults(rec))
			}
		})
	}
}

// TestLimit_ToolMiddleware runs TestToolTimeout's calls through agent.Loop
// with the middleware, without package session.
func TestLimit_ToolMiddleware(t *testing.T) {
	waits := func(ctx context.Context, _ json.RawMessage) agent.Result {
		<-ctx.Done()
		return agent.ErrorResult(ctx.Err().Error())
	}
	tests := []struct {
		name       string
		timeout    time.Duration
		isReadOnly bool
		fn         func(context.Context, json.RawMessage) agent.Result
		// expected
		text        string
		isAmbiguous bool
	}{
		{name: "read-only", timeout: 10 * time.Millisecond, isReadOnly: true, fn: waits, text: "slow timed out after 10ms"},
		{
			name:        "may change something",
			timeout:     10 * time.Millisecond,
			fn:          waits,
			text:        "slow timed out after 10ms; it may or may not have taken effect",
			isAmbiguous: true,
		},
		{
			name: "no timeout",
			fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
				if _, hasDeadline := ctx.Deadline(); hasDeadline {
					return agent.ErrorResult("has a deadline")
				}
				return agent.TextResult("no deadline")
			},
			text: "no deadline",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			slow := Tool{
				ToolSpec: agent.ToolSpec{
					Name: "slow", Schema: json.RawMessage(`{"type":"object"}`),
					Annotations: agent.Annotations{ReadOnly: tt.isReadOnly},
				},
				Fn: tt.fn,
			}
			_, rec := budgetTurn{
				limit: limit.Limit{ToolTimeout: tt.timeout},
				model: Script(Calls("", Call("c1", "slow", `{}`)), Reply("done")),
				tools: []agent.Tool{slow},
			}.run(t)
			i := slices.IndexFunc(rec.Facts(), func(f agent.Fact) bool { return f.Kind == agent.FactToolResult })
			if i < 0 {
				t.Fatalf("no result: %q", agenttest.Outline(rec.Facts()))
			}
			f := rec.Facts()[i]
			r := agent.Result{Content: f.Message.Content, IsError: f.Message.IsError, Detail: f.Detail}
			if !strings.HasPrefix(r.Text(), tt.text) || agent.IsAmbiguous(r) != tt.isAmbiguous {
				t.Fatalf("result = %q, ambiguous %v", r.Text(), agent.IsAmbiguous(r))
			}
		})
	}
}
