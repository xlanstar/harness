package policy_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/agent/agenttest"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/policy"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

func isReadOnly(s agent.ToolSpec) bool { return s.Annotations.ReadOnly }

func TestAllows(t *testing.T) {
	read := agent.ToolSpec{Name: "mcp__fs__read", Annotations: agent.Annotations{ReadOnly: true}}
	write := agent.ToolSpec{Name: "mcp__fs__write"}
	del := agent.ToolSpec{Name: "mcp__github__delete_repo", Annotations: agent.Annotations{Destructive: true}}
	issue := agent.ToolSpec{Name: "mcp__github__create_issue"}
	tests := []struct {
		name string
		gate policy.Gate
		spec agent.ToolSpec
		want bool
	}{
		{name: "zero value denies", gate: policy.Gate{}, spec: read, want: false},
		{name: "fallback allows", gate: policy.Gate{Fallback: policy.DecisionAllow}, spec: write, want: true},
		{
			name: "exact name",
			gate: policy.Gate{Rules: []policy.Rule{{Tool: "mcp__fs__write", Decision: policy.DecisionAllow}}},
			spec: write,
			want: true,
		},
		{
			name: "glob",
			gate: policy.Gate{Rules: []policy.Rule{{Tool: "mcp__fs__*", Decision: policy.DecisionAllow}}},
			spec: write,
			want: true,
		},
		{
			name: "glob does not match",
			gate: policy.Gate{Rules: []policy.Rule{{Tool: "mcp__fs__*", Decision: policy.DecisionAllow}}},
			spec: issue,
			want: false,
		},
		{
			name: "first match wins",
			gate: policy.Gate{Rules: []policy.Rule{
				{Tool: "mcp__github__delete_*", Decision: policy.DecisionDeny},
				{Tool: "mcp__github__*", Decision: policy.DecisionAllow},
			}},
			spec: del,
			want: false,
		},
		{
			name: "later rule when the first does not match",
			gate: policy.Gate{Rules: []policy.Rule{
				{Tool: "mcp__github__delete_*", Decision: policy.DecisionDeny},
				{Tool: "mcp__github__*", Decision: policy.DecisionAllow},
			}},
			spec: issue,
			want: true,
		},
		{
			name: "rule without decision denies",
			gate: policy.Gate{Rules: []policy.Rule{{Tool: "mcp__fs__write"}}, Fallback: policy.DecisionAllow},
			spec: write,
			want: false,
		},
		{
			name: "if matches",
			gate: policy.Gate{Rules: []policy.Rule{{If: isReadOnly, Decision: policy.DecisionAllow}}},
			spec: read,
			want: true,
		},
		{
			name: "if does not match",
			gate: policy.Gate{Rules: []policy.Rule{{If: isReadOnly, Decision: policy.DecisionAllow}}},
			spec: write,
			want: false,
		},
		{
			name: "pattern and if both needed",
			gate: policy.Gate{Rules: []policy.Rule{{Tool: "mcp__github__*", If: isReadOnly, Decision: policy.DecisionAllow}}},
			spec: read,
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.gate.Allows(tt.spec); got != tt.want {
				t.Fatalf("Allows(%s) = %v, want %v", tt.spec.Name, got, tt.want)
			}
		})
	}
}

func TestBadPattern(t *testing.T) {
	gate := policy.Gate{Rules: []policy.Rule{{Tool: "mcp__["}}}
	_, err := session.Open(t.Context(), memstore.New(), "", ext(func(b *session.Builder) error {
		b.AddModel("m", Script())
		return nil
	}), gate)
	if err == nil || !strings.Contains(err.Error(), "mcp__[") {
		t.Fatalf("Open = %v, want a pattern error", err)
	}
}

// rm is a destructive tool counting its runs.
func rm(runs *atomic.Int32) Tool {
	return Tool{
		ToolSpec: agent.ToolSpec{
			Name:        "rm",
			Schema:      json.RawMessage(`{"type":"object"}`),
			Annotations: agent.Annotations{Destructive: true},
			Replay:      agent.ReplaySafe,
		},
		Fn: func(context.Context, json.RawMessage) agent.Result {
			runs.Add(1)
			return agent.TextResult("removed")
		},
	}
}

// exts deny rm and allow the rest; the model calls rm, echo, and nested,
// which calls rm.
func exts(runs *atomic.Int32) []session.Extension {
	m := Script(
		Calls("", Call("c1", "rm", `{}`), Call("c2", "echo", `{"text":"hi"}`), Call("c3", "nested", `{}`)),
		Reply("done"),
	)
	nested := Tool{
		ToolSpec: agent.ToolSpec{Name: "nested", Schema: json.RawMessage(`{"type":"object"}`), Replay: agent.ReplaySafe},
		Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
			return agent.ExecuteTool(ctx, "rm", json.RawMessage(`{}`))
		},
	}
	return []session.Extension{
		ext(func(b *session.Builder) error {
			b.AddModel("m", m)
			b.AddTool(Echo("echo"))
			b.AddTool(rm(runs))
			b.AddTool(nested)
			return nil
		}),
		policy.Gate{Rules: []policy.Rule{{Tool: "rm", Decision: policy.DecisionDeny}}, Fallback: policy.DecisionAllow},
	}
}

func TestBlocks(t *testing.T) {
	var runs atomic.Int32
	sess, err := session.Open(t.Context(), memstore.New(), "", exts(&runs)...)
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Do(t.Context(), session.Send{ID: "u", Msg: ai.UserText("go")}); err != nil {
		t.Fatal(err)
	}
	if _, err := Drain(t.Context(), sess); err != nil {
		t.Fatal(err)
	}
	if runs.Load() != 0 {
		t.Fatalf("rm ran %d times", runs.Load())
	}
	res := map[string]agent.Result{}
	for _, r := range sess.State().ToolResults() {
		res[r.CallID] = r.Result
	}
	if r := res["c1"]; !r.IsError || !strings.Contains(r.Text(), "rm is not allowed") {
		t.Fatalf("c1 = %+v", r)
	}
	if r := res["c2"]; r.IsError {
		t.Fatalf("c2 = %+v", r)
	}
	if r := res["c3"]; !r.IsError || !strings.Contains(r.Text(), "rm is not allowed") {
		t.Fatalf("nested call = %+v", r)
	}
}

func TestRecoveryEquivalence(t *testing.T) {
	CheckRecovery(t, Scenario{
		Extensions: func() []session.Extension { return exts(new(atomic.Int32)) },
		Inputs:     []session.Command{session.Send{ID: "u", Msg: ai.UserText("go")}},
	})
}

func TestGate_Func(t *testing.T) {
	tests := []struct {
		name string
		gate policy.Gate
		// expected
		errText string // non-empty: Func fails with an error containing it
	}{
		{name: "zero value", gate: policy.Gate{}},
		{name: "valid patterns", gate: policy.Gate{Rules: []policy.Rule{{Tool: "mcp__*"}, {Tool: "rm"}, {}}}},
		{
			name:    "malformed pattern",
			gate:    policy.Gate{Rules: []policy.Rule{{Tool: "rm"}, {Tool: "mcp__["}}},
			errText: `policy: rule 1: pattern "mcp__["`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fn, err := tt.gate.Func()
			if tt.errText == "" {
				if err != nil || fn == nil {
					t.Fatalf("Func = %v, %v; want a gate", fn != nil, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.errText) || fn != nil {
				t.Fatalf("Func = %v, %v; want an error containing %q", fn != nil, err, tt.errText)
			}
		})
	}
}

// executorHooks are the agent.Hooks of a turn executor that only calls its
// model, without package session.
type executorHooks struct{ model agent.ModelFunc }

func (h executorHooks) PrepareModel(context.Context, error) (agent.Prepared, error) {
	return agent.Prepared{Model: h.model}, nil
}

func (executorHooks) AfterIteration(context.Context, agent.Iteration) (agent.Control, error) {
	return agent.Control{}, nil
}

func (executorHooks) BeforeSettle(context.Context) (agent.Control, error) {
	return agent.Control{}, nil
}

// TestGate_Func_turnExecutor runs TestBlocks's turn through agent.Loop with
// the gate of Func, without package session.
func TestGate_Func_turnExecutor(t *testing.T) {
	var runs atomic.Int32
	nested := Tool{
		ToolSpec: agent.ToolSpec{Name: "nested", Schema: json.RawMessage(`{"type":"object"}`), Replay: agent.ReplaySafe},
		Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
			return agent.ExecuteTool(ctx, "rm", json.RawMessage(`{}`))
		},
	}
	gate, err := policy.Gate{
		Rules:    []policy.Rule{{Tool: "rm", Decision: policy.DecisionDeny}},
		Fallback: policy.DecisionAllow,
	}.Func()
	if err != nil {
		t.Fatal(err)
	}
	exec, err := agent.NewExecutor(
		[]agent.Tool{Echo("echo"), rm(&runs), nested},
		[]agent.NamedGate{{Name: policy.Name, Fn: gate}},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	m := Script(
		Calls("", Call("c1", "rm", `{}`), Call("c2", "echo", `{"text":"hi"}`), Call("c3", "nested", `{}`)),
		Reply("done"),
	)
	m.ByCall = true // the hooks send an empty request every time
	rec := &agenttest.Recorder{}
	loop := agent.Loop{
		Exec:   exec,
		Hooks:  executorHooks{model: m.Stream},
		Commit: rec.Commit,
		Emit:   func(agent.Event) {},
	}
	outcome, err := loop.Run(t.Context(), agent.Start{})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Status != agent.StatusSettled || runs.Load() != 0 {
		t.Fatalf("outcome = %+v, rm ran %d times", outcome, runs.Load())
	}
	// A blocked call is recorded without a ToolStarted: gates run before it.
	if got := agenttest.Outline(rec.Facts()); got != "A R0 S1 R1 S2 R2 A" {
		t.Fatalf("facts = %q", got)
	}
	res := map[string]ai.Message{}
	for _, f := range rec.Facts() {
		if f.Kind == agent.FactToolResult {
			res[f.CallID] = f.Message
		}
	}
	for _, id := range []string{"c1", "c3"} {
		if r := res[id]; !r.IsError || !strings.Contains(ai.PartsText(r.Content), "rm is not allowed") {
			t.Fatalf("%s = %+v", id, r)
		}
	}
	if r := res["c2"]; r.IsError {
		t.Fatalf("c2 = %+v", r)
	}
}
