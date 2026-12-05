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
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/limit"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

// counted returns a read-only, replay-safe tool named name that adds one to
// *runs each time it runs; sequential tools are not read-only.
func counted(name string, runs *atomic.Int32, isSequential bool) Tool {
	t := Echo(name)
	t.ToolSpec.Annotations.ReadOnly = !isSequential
	echo := t.Fn
	t.Fn = func(ctx context.Context, args json.RawMessage) agent.Result {
		runs.Add(1)
		return echo(ctx, args)
	}
	return t
}

func echo(id string) ai.ToolCall { return Call(id, "echo", `{"text":"hi"}`) }

func exts(m *Model, l limit.Limit, runs *atomic.Int32, more ...session.Extension) []session.Extension {
	base := ext(func(b *session.Builder) error {
		b.AddModel("m", m)
		b.AddTool(counted("echo", runs, false))
		return nil
	})
	return append(append([]session.Extension{base}, more...), l)
}

func open(t *testing.T, xs []session.Extension) *session.Session {
	t.Helper()
	sess, err := session.Open(t.Context(), memstore.New(), "", xs...)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

// turn sends a message and runs the turn; it returns the Done event and
// the error of the run.
func turn(t *testing.T, sess *session.Session, id string) (agent.Event, error) {
	t.Helper()
	if err := sess.Do(t.Context(), session.Send{ID: id, Msg: ai.UserText("go")}); err != nil {
		t.Fatal(err)
	}
	evs, err := Drain(t.Context(), sess)
	if len(evs) == 0 || evs[len(evs)-1].Kind != agent.EventDone {
		t.Fatalf("run did not end with Done: %v", err)
	}
	return evs[len(evs)-1], err
}

// isFinal reports whether req is a last call: no tool may be called and
// the final prompt ends the request, while the tools stay declared.
func isFinal(t *testing.T, req ai.ChatRequest) bool {
	t.Helper()
	last := req.Messages[len(req.Messages)-1]
	isToolChoiceNone := req.ToolChoice.Mode == ai.ToolChoiceNone
	if isPrompted := last.Role == ai.RoleUser && last.Text() == limit.DefaultFinalPrompt; isPrompted != isToolChoiceNone {
		t.Fatalf("tool choice %q, final prompt %v", req.ToolChoice.Mode, isPrompted)
	}
	if len(req.Tools) == 0 {
		t.Fatal("tool declarations dropped")
	}
	return isToolChoiceNone
}

// finals returns which requests were last calls.
func finals(t *testing.T, m *Model) []bool {
	t.Helper()
	var out []bool
	for _, req := range m.Requests() {
		out = append(out, isFinal(t, req))
	}
	return out
}

func blocked(st session.State) int {
	var n int
	for _, r := range st.ToolResults() {
		if r.Result.IsError && strings.HasPrefix(r.Result.Text(), "Tool call blocked") {
			n++
		}
	}
	return n
}

func TestLimits(t *testing.T) {
	usage := ai.Usage{Input: 90, Output: 10, CostUSD: 0.01} // 100 tokens
	tests := []struct {
		name      string
		l         limit.Limit
		responses []Response
		reason    string
		finals    []bool
		runs      int32
		blocked   int
	}{
		{
			name:      "model calls",
			l:         limit.Limit{MaxModelCalls: 3},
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
			name:      "one model call",
			l:         limit.Limit{MaxModelCalls: 1},
			responses: []Response{Reply("done")},
			reason:    limit.ReasonModelCalls, finals: []bool{true},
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
			name:      "tool calls reaching the limit",
			l:         limit.Limit{MaxToolCalls: 2},
			responses: []Response{Calls("", echo("c1"), echo("c2")), Reply("done")},
			reason:    limit.ReasonToolCalls, finals: []bool{false, true}, runs: 2,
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
			name:      "conversation tokens",
			l:         limit.Limit{MaxTokens: 100},
			responses: []Response{Calls("", echo("c1")), Reply("done")},
			reason:    limit.ReasonTokens, finals: []bool{false, true}, runs: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := Script(tt.responses...)
			m.Usage = usage
			var runs atomic.Int32
			sess := open(t, exts(m, tt.l, &runs))
			done, err := turn(t, sess, "u")
			if err != nil {
				t.Fatal(err)
			}
			if done.Reason != tt.reason {
				t.Fatalf("reason = %q, want %q", done.Reason, tt.reason)
			}
			if got := finals(t, m); !slices.Equal(got, tt.finals) {
				t.Fatalf("last calls = %v, want %v", got, tt.finals)
			}
			if runs.Load() != tt.runs {
				t.Fatalf("tool ran %d times, want %d", runs.Load(), tt.runs)
			}
			if n := blocked(sess.State()); n != tt.blocked {
				t.Fatalf("%d calls blocked, want %d", n, tt.blocked)
			}
		})
	}
}

func TestLimitsStartAgainEachTurn(t *testing.T) {
	m := Script(Calls("", echo("c1")), Reply("one"), Calls("", echo("c2")), Reply("two"))
	var runs atomic.Int32
	sess := open(t, exts(m, limit.Limit{MaxModelCalls: 2}, &runs))
	for _, id := range []string{"u1", "u2"} {
		if done, err := turn(t, sess, id); err != nil || done.Reason != limit.ReasonModelCalls {
			t.Fatalf("%s: reason %q, err %v", id, done.Reason, err)
		}
	}
	if got := finals(t, m); !slices.Equal(got, []bool{false, true, false, true}) {
		t.Fatalf("last calls = %v", got)
	}
}

func TestConversationBudgetSpent(t *testing.T) {
	m := Script(Calls("", echo("c1")), Reply("one"), Reply("two"))
	m.Usage = ai.Usage{CostUSD: 0.01}
	var runs atomic.Int32
	sess := open(t, exts(m, limit.Limit{MaxUSD: 0.01}, &runs))
	if done, err := turn(t, sess, "u1"); err != nil || done.Reason != limit.ReasonCost {
		t.Fatalf("first turn: reason %q, err %v", done.Reason, err)
	}
	done, err := turn(t, sess, "u2")
	if err != nil || done.Reason != session.ReasonError || !errors.Is(done.Err, limit.ErrExhausted) {
		t.Fatalf("second turn: done %+v, err %v", done, err)
	}
	if n := len(m.Requests()); n != 2 {
		t.Fatalf("%d model calls, want 2", n)
	}
}

// summarizeBeforeModel calls aux through session.AuxModel before each model
// call, as a compaction does, and records the error of each aux call.
func summarizeBeforeModel(aux *Model, errs *[]error) session.Extension {
	return ext(func(b *session.Builder) error {
		b.BeforeModel(func(ctx context.Context, _ session.ModelPoint) []session.Command {
			req := ai.ChatRequest{
				Messages: []ai.Message{ai.UserText("summarize")},
				Tools:    []ai.ToolDecl{{Name: "echo"}},
			}
			_, err := ai.Collect(session.AuxModel(ctx, "summary", aux).Stream(ctx, req))
			*errs = append(*errs, err)
			return nil
		})
		return nil
	})
}

// TestAuxiliaryCallBeforeLastCall: an aux call before the last call of the
// turn, which may be the compaction that call needs, is not made a last
// call itself.
func TestAuxiliaryCallBeforeLastCall(t *testing.T) {
	m := Script(Reply("done"))
	aux := Script(Reply("summary"))
	var errs []error
	var runs atomic.Int32
	sess := open(t, exts(m, limit.Limit{MaxModelCalls: 1}, &runs, summarizeBeforeModel(aux, &errs)))
	if done, err := turn(t, sess, "u"); err != nil || done.Reason != limit.ReasonModelCalls {
		t.Fatalf("reason %q, err %v", done.Reason, err)
	}
	if got := finals(t, m); !slices.Equal(got, []bool{true}) {
		t.Fatalf("last calls = %v", got)
	}
	if len(errs) != 1 || errs[0] != nil {
		t.Fatalf("aux call errors = %v", errs)
	}
	req := aux.Requests()[0]
	if req.ToolChoice.Mode == ai.ToolChoiceNone || len(req.Messages) != 1 {
		t.Fatalf("aux request changed: tool choice %q, messages %v", req.ToolChoice.Mode, req.Messages)
	}
}

// TestAuxiliaryCallWithBudgetSpent: once the conversation's budget is spent
// before a turn, its aux calls fail like the agent's call, without calling
// the model.
func TestAuxiliaryCallWithBudgetSpent(t *testing.T) {
	m := Script(Reply("one"), Reply("two"))
	m.Usage = ai.Usage{CostUSD: 0.01}
	aux := Script(Reply("summary"), Reply("summary"))
	var errs []error
	var runs atomic.Int32
	sess := open(t, exts(m, limit.Limit{MaxUSD: 0.01}, &runs, summarizeBeforeModel(aux, &errs)))
	if done, err := turn(t, sess, "u1"); err != nil || done.Reason != agent.ReasonStop {
		t.Fatalf("first turn: reason %q, err %v", done.Reason, err)
	}
	done, err := turn(t, sess, "u2")
	if err != nil || !errors.Is(done.Err, limit.ErrExhausted) {
		t.Fatalf("second turn: done %+v, err %v", done, err)
	}
	if len(errs) != 2 || errs[0] != nil || !errors.Is(errs[1], limit.ErrExhausted) {
		t.Fatalf("aux call errors = %v, want nil then ErrExhausted", errs)
	}
	if n := len(aux.Requests()); n != 1 {
		t.Fatalf("aux model called %d times, want 1", n)
	}
}

// TestCustomUsage: usage that an extension registered after Limit records
// after a call counts toward the next call, without making the call just
// made a last one that was not told so.
func TestCustomUsage(t *testing.T) {
	m := Script(Calls("", echo("c1")), Calls("", echo("c2")), Reply("done"))
	m.Usage = ai.Usage{Input: 90, Output: 10} // 100 tokens
	bill := ext(func(b *session.Builder) error {
		b.AfterIteration(func(_ context.Context, it session.Iteration) []session.Command {
			if !it.HasCalled("echo") {
				return nil
			}
			return []session.Command{session.AppendCustom{Type: "bill", Usage: ai.Usage{Input: 100}}}
		})
		return nil
	})
	var runs atomic.Int32
	sess := open(t, append(exts(m, limit.Limit{MaxTurnTokens: 250}, &runs), bill))
	done, err := turn(t, sess, "u")
	if err != nil || done.Reason != limit.ReasonTokens {
		t.Fatalf("reason %q, err %v", done.Reason, err)
	}
	if got := finals(t, m); !slices.Equal(got, []bool{false, false, true}) {
		t.Fatalf("last calls = %v", got)
	}
}

// hold suspends calls to tool until they are resumed.
func hold(tool string) session.Extension {
	return ext(func(b *session.Builder) error {
		b.ToolGate(func(ctx context.Context, call agent.Call) agent.Verdict {
			if _, isResumed := agent.ResumeFrom(ctx); isResumed || call.Name != tool {
				return agent.Allow()
			}
			return agent.Verdict{Suspend: &agent.Suspend{Reason: "hold"}}
		})
		return nil
	})
}

func TestResume(t *testing.T) {
	tests := []struct {
		name            string
		maxTools        int
		reason          string
		blocked         int
		isLastCallFinal bool
	}{
		// c2 counts c1 ahead of it; after the Resume, a new turn, c1 is
		// counted once.
		{name: "within the limit", maxTools: 3, reason: agent.ReasonStop},
		{name: "counted once", maxTools: 2, reason: agent.ReasonStop},
		{name: "past the limit", maxTools: 1, reason: limit.ReasonToolCalls, blocked: 1, isLastCallFinal: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := Script(Calls("", Call("c1", "held", `{"text":"a"}`), echo("c2")), Reply("done"))
			var runs atomic.Int32
			xs := exts(m, limit.Limit{MaxToolCalls: tt.maxTools}, &runs, hold("held"), ext(func(b *session.Builder) error {
				b.AddTool(counted("held", &runs, true))
				return nil
			}))
			sess := open(t, xs)
			if err := sess.Do(t.Context(), session.Send{ID: "u", Msg: ai.UserText("go")}); err != nil {
				t.Fatal(err)
			}
			if _, err := Drain(t.Context(), sess); err != nil || len(sess.State().Pending) != 1 {
				t.Fatalf("not suspended: %v", err)
			}
			if err := sess.Do(t.Context(), session.Resume{CallID: "c1"}); err != nil {
				t.Fatal(err)
			}
			evs, err := Drain(t.Context(), sess)
			if err != nil {
				t.Fatal(err)
			}
			if done := evs[len(evs)-1]; done.Reason != tt.reason {
				t.Fatalf("reason = %q, want %q", done.Reason, tt.reason)
			}
			if n := blocked(sess.State()); n != tt.blocked {
				t.Fatalf("%d calls blocked, want %d", n, tt.blocked)
			}
			if got := finals(t, m); !slices.Equal(got, []bool{false, tt.isLastCallFinal}) {
				t.Fatalf("last calls = %v", got)
			}
		})
	}
}

func TestNestedCallsAreNotCounted(t *testing.T) {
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
	sess := open(t, exts(m, limit.Limit{MaxToolCalls: 1}, &runs, ext(func(b *session.Builder) error {
		b.AddTool(outer)
		return nil
	})))
	done, err := turn(t, sess, "u")
	if err != nil || done.Reason != limit.ReasonToolCalls {
		t.Fatalf("reason %q, err %v", done.Reason, err)
	}
	if runs.Load() != 2 || blocked(sess.State()) != 0 {
		t.Fatalf("nested calls ran %d times, %d blocked", runs.Load(), blocked(sess.State()))
	}
}

func TestFinalCallWithoutTools(t *testing.T) {
	m := Script(Reply("done"))
	l := limit.Limit{MaxModelCalls: 1, FinalPrompt: "Answer."}
	sess := open(t, []session.Extension{ext(func(b *session.Builder) error {
		b.AddModel("m", m)
		return nil
	}), l})
	if _, err := turn(t, sess, "u"); err != nil {
		t.Fatal(err)
	}
	req := m.Requests()[0]
	if req.ToolChoice.Mode != ai.ToolChoiceAuto || req.Messages[len(req.Messages)-1].Text() != "Answer." {
		t.Fatalf("tool choice %q, messages %v", req.ToolChoice.Mode, req.Messages)
	}
	if strings.Contains(Snapshot(sess.State()), "Answer.") {
		t.Fatal("the final prompt was recorded")
	}
}

func TestLastCallRemoveTools(t *testing.T) {
	m := Script(Calls("", echo("c1")), Calls("", echo("c2")))
	var runs atomic.Int32
	sess := open(t, exts(m, limit.Limit{MaxModelCalls: 2, LastCall: limit.LastCallRemoveTools}, &runs))
	done, err := turn(t, sess, "u")
	if err != nil || done.Reason != limit.ReasonModelCalls {
		t.Fatalf("reason %q, err %v", done.Reason, err)
	}
	reqs := m.Requests()
	if first := reqs[0]; len(first.Tools) == 0 || first.ToolChoice != (ai.ToolChoice{}) {
		t.Fatalf("first call: %d tools, tool choice %q", len(first.Tools), first.ToolChoice.Mode)
	}
	last := reqs[1]
	isPrompted := last.Messages[len(last.Messages)-1].Text() == limit.DefaultFinalPrompt
	if len(last.Tools) != 0 || last.ToolChoice != (ai.ToolChoice{}) || !isPrompted {
		t.Fatalf("last call: %d tools, tool choice %q, final prompt %v", len(last.Tools), last.ToolChoice.Mode, isPrompted)
	}
	if runs.Load() != 1 || blocked(sess.State()) != 1 {
		t.Fatalf("tool ran %d times, %d calls blocked", runs.Load(), blocked(sess.State()))
	}
}

func TestToolTimeout(t *testing.T) {
	waits := func(ctx context.Context, _ json.RawMessage) agent.Result {
		<-ctx.Done()
		return agent.ErrorResult(ctx.Err().Error())
	}
	late := func(context.Context, json.RawMessage) agent.Result {
		time.Sleep(30 * time.Millisecond)
		return agent.TextResult("late but done")
	}
	tests := []struct {
		name        string
		isReadOnly  bool
		fn          func(context.Context, json.RawMessage) agent.Result
		text        string
		isError     bool
		isAmbiguous bool
	}{
		{name: "read-only", isReadOnly: true, fn: waits, text: "slow timed out after 10ms", isError: true},
		{
			name:        "may change something",
			fn:          waits,
			text:        "slow timed out after 10ms; it may or may not have taken effect",
			isError:     true,
			isAmbiguous: true,
		},
		{name: "finished after the timeout", fn: late, text: "late but done"},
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
			m := Script(Calls("", Call("c1", "slow", `{}`)), Reply("done"))
			sess := open(t, []session.Extension{ext(func(b *session.Builder) error {
				b.AddModel("m", m)
				b.AddTool(slow)
				return nil
			}), limit.Limit{ToolTimeout: 10 * time.Millisecond}})
			if _, err := turn(t, sess, "u"); err != nil {
				t.Fatal(err)
			}
			r := sess.State().ToolResults("slow")[0].Result
			if !strings.HasPrefix(r.Text(), tt.text) || r.IsError != tt.isError || agent.IsAmbiguous(r) != tt.isAmbiguous {
				t.Fatalf("result = %q, error %v, ambiguous %v", r.Text(), r.IsError, agent.IsAmbiguous(r))
			}
		})
	}
}

func TestUnknownLastCall(t *testing.T) {
	var runs atomic.Int32
	_, err := session.Open(t.Context(), memstore.New(), "", exts(Script(), limit.Limit{LastCall: 7}, &runs)...)
	if err == nil {
		t.Fatal("Open accepted an unknown last call")
	}
}

func TestNegativeLimit(t *testing.T) {
	var runs atomic.Int32
	_, err := session.Open(t.Context(), memstore.New(), "", exts(Script(), limit.Limit{MaxToolCalls: -1}, &runs)...)
	if err == nil {
		t.Fatal("Open accepted a negative limit")
	}
}

func TestRecoveryEquivalence(t *testing.T) {
	scenarios := map[string]struct {
		l            limit.Limit
		responses    []Response
		isSequential bool
	}{
		"model calls": {
			l:         limit.Limit{MaxModelCalls: 3},
			responses: []Response{Calls("", echo("c1")), Calls("", echo("c2")), Calls("", echo("c3"))},
		},
		"tool calls in parallel": {
			l:         limit.Limit{MaxToolCalls: 2},
			responses: []Response{Calls("", echo("c1"), echo("c2"), echo("c3")), Calls("", echo("c4"))},
		},
		"tool calls in sequence": {
			l:            limit.Limit{MaxToolCalls: 3},
			responses:    []Response{Calls("", echo("c1"), echo("c2")), Calls("", echo("c3"), echo("c4")), Reply("done")},
			isSequential: true,
		},
		"tokens": {
			l:         limit.Limit{MaxTurnTokens: 150},
			responses: []Response{Calls("", echo("c1")), Calls("", echo("c2")), Calls("", echo("c3"))},
		},
	}
	for name, sc := range scenarios {
		t.Run(name, func(t *testing.T) {
			CheckRecovery(t, Scenario{
				Extensions: func() []session.Extension {
					m := Script(sc.responses...)
					m.Usage = ai.Usage{Input: 100}
					var runs atomic.Int32
					return []session.Extension{ext(func(b *session.Builder) error {
						b.AddModel("m", m)
						b.AddTool(counted("echo", &runs, sc.isSequential))
						return nil
					}), sc.l}
				},
				Inputs: []session.Command{session.Send{ID: "u", Msg: ai.UserText("go")}},
			})
		})
	}
}

func TestRecoveryEquivalence_lastCallRemoveTools(t *testing.T) {
	CheckRecovery(t, Scenario{
		Extensions: func() []session.Extension {
			m := Script(Calls("", echo("c1")), Calls("", echo("c2")), Calls("", echo("c3")))
			m.Usage = ai.Usage{Input: 100}
			var runs atomic.Int32
			return []session.Extension{ext(func(b *session.Builder) error {
				b.AddModel("m", m)
				b.AddTool(counted("echo", &runs, false))
				return nil
			}), limit.Limit{MaxModelCalls: 3, LastCall: limit.LastCallRemoveTools}}
		},
		Inputs: []session.Command{session.Send{ID: "u", Msg: ai.UserText("go")}},
	})
}
