package policy_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xlanstar/harness/agent"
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
