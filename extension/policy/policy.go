// Package policy allows or denies tools by rules.
//
// Gate is a ToolGate that checks every call, nested calls (codemode) and
// calls of sub-agents included, against an ordered list of rules: the first
// rule that matches decides, and Fallback decides when none does. A denied
// call is blocked with a message telling the model not to call the tool
// again.
//
//	// Everything but deleting on GitHub, and only read-only tools elsewhere.
//	gate := policy.Gate{
//		Rules: []policy.Rule{
//			{Tool: "mcp__github__delete_*", Decision: policy.DecisionDeny},
//			{Tool: "mcp__github__*", Decision: policy.DecisionAllow},
//			{If: func(s agent.ToolSpec) bool { return s.Annotations.ReadOnly }, Decision: policy.DecisionAllow},
//		},
//	}
//	sess, err := session.Open(ctx, store, head, assistant, tools, gate)
//
// The rules live in the Gate value, not on the Path: the application
// decides them when it opens the session, like the tools themselves.
// Denied tools are still declared to the model; to keep them out of its
// tool list, do not register them (Allows tells which ones).
//
// # Without session
//
// A turn executor, which runs agent.Loop itself (design doc chapter 3),
// registers the gate Install registers: Func checks the patterns and
// returns it, and Name is the gate name. The gate never suspends a call,
// so the name only has to differ from the executor's other gates.
//
//	fn, err := gate.Func()
//	if err != nil {
//		return err
//	}
//	exec, err := agent.NewExecutor(tools, []agent.NamedGate{{Name: policy.Name, Fn: fn}}, nil)
package policy

import (
	"context"
	"fmt"
	"path"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/session"
)

// Name is the extension name.
const Name = "policy"

// Decision is what a rule decides. The zero value denies, so a rule or a
// Gate that forgets its decision fails closed.
type Decision int

// Decisions.
const (
	DecisionDeny Decision = iota
	DecisionAllow
)

// Rule matches tools and decides about their calls. A rule with neither
// Tool nor If matches every tool.
type Rule struct {
	// Tool is a pattern on the tool name, in path.Match syntax
	// ("mcp__github__*"); empty matches every name.
	Tool string
	// If, when set, must also report true for the rule to match: for
	// example a check of the tool's annotations.
	If       func(agent.ToolSpec) bool
	Decision Decision
}

func (r Rule) matches(spec agent.ToolSpec) bool {
	if r.Tool != "" && r.Tool != spec.Name {
		// Func checked the pattern, so the error is always nil.
		if ok, _ := path.Match(r.Tool, spec.Name); !ok {
			return false
		}
	}
	return r.If == nil || r.If(spec)
}

// Gate is the extension that blocks the calls its rules deny. The zero
// value denies every tool. Register it before gates that ask a person (such
// as approval), so denied calls are not asked about.
type Gate struct {
	// Rules are checked in order; the first that matches decides.
	Rules []Rule
	// Fallback decides when no rule matches.
	Fallback Decision
}

var _ session.Extension = Gate{}

// Name implements the optional extension name.
func (Gate) Name() string { return Name }

// Allows reports whether calls to the tool may run.
func (g Gate) Allows(spec agent.ToolSpec) bool {
	for _, r := range g.Rules {
		if r.matches(spec) {
			return r.Decision == DecisionAllow
		}
	}
	return g.Fallback == DecisionAllow
}

// Func returns the gate Install registers: it blocks the calls Allows
// rejects, telling the model not to call the tool again, and allows the
// others. It fails on a malformed pattern. The gate reads only the call's
// spec, so it needs no session.
func (g Gate) Func() (agent.GateFunc, error) {
	for i, r := range g.Rules {
		if _, err := path.Match(r.Tool, ""); err != nil {
			return nil, fmt.Errorf("policy: rule %d: pattern %q: %w", i, r.Tool, err)
		}
	}
	return func(_ context.Context, call agent.Call) agent.Verdict {
		if g.Allows(call.Spec) {
			return agent.Allow()
		}
		return agent.Block(fmt.Sprintf(
			"the tool %s is not allowed in this conversation. Do not call it again; use another tool or tell the user.",
			call.Name,
		))
	}, nil
}

// Install implements session.Extension: it registers the gate of Func,
// under Name. It fails on a malformed pattern.
func (g Gate) Install(b *session.Builder) error {
	fn, err := g.Func()
	if err != nil {
		return err
	}
	b.ToolGate(fn)
	return nil
}
