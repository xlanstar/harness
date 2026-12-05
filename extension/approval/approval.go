// Package approval pauses tool calls until a person decides whether they
// run.
//
// Gate is a ToolGate that suspends every call needing approval. The pause is
// a step on the Path, so it survives restarts: a program can quit while a
// call waits and ask about it when it starts again. The application answers
// with Answer, which asks a function of its own (a terminal prompt, a
// message to a reviewer), or with the Commands of RespondTo when the
// decision arrives elsewhere (an HTTP request naming the call):
//
//	sess, err := session.Open(ctx, store, head, assistant, tools, approval.Gate{})
//	for {
//		done := run(ctx, sess) // the Done event that ends the run
//		if done.Reason != session.ReasonSuspended || len(approval.Waiting(sess.State())) == 0 {
//			break // the turn ended, or only calls of other extensions wait
//		}
//		if err := approval.Answer(ctx, sess, askUser); err != nil {
//			return err // the calls stay waiting; they are asked again later
//		}
//	}
//
// A Decision may allow the tool for the rest of the conversation. The
// allowance is a Custom step on the Path, so it survives restarts and
// follows the branch.
package approval

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/session"
)

// Name is the extension name, and the Layer of the calls Gate suspends.
const Name = "approval"

// AllowType is the type of the Custom step that allows a tool for the rest
// of the conversation.
const AllowType = "approval.allow"

// ErrNotWaiting is returned by RespondTo for a call that is not waiting
// for approval.
var ErrNotWaiting = errors.New("approval: call is not waiting for approval")

type allowance struct {
	Tool string `json:"tool"`
}

// Decision answers a call waiting for approval. It is the Resume payload.
type Decision struct {
	Approved bool `json:"approved"`
	// Always allows the tool for the rest of the conversation; it implies
	// Approved.
	Always bool `json:"always,omitempty"`
	// Reason tells the model why the call was declined.
	Reason string `json:"reason,omitempty"`
}

// MayChange reports whether a call to the tool may change something or reach
// outside: what its annotations allow, with the MCP defaults when it has
// none. It is the default of Gate.Needs.
func MayChange(spec agent.ToolSpec) bool {
	return spec.Annotations.MayDestroy() || spec.Annotations.IsOpenWorld()
}

// Gate is the extension that pauses calls for approval. Register it before
// extensions whose gates should only see approved calls.
type Gate struct {
	// Needs reports whether calls to the tool need approval; nil means
	// MayChange.
	Needs func(agent.ToolSpec) bool
}

// Name implements the optional extension name.
func (Gate) Name() string { return Name }

// Requires reports whether calls to the tool need approval, applying the
// Needs default.
func (g Gate) Requires(spec agent.ToolSpec) bool {
	if g.Needs == nil {
		return MayChange(spec)
	}
	return g.Needs(spec)
}

// Rules implements rules.Provider.
func (Gate) Rules() []string {
	return []string{
		"The user approves tool calls that may change something before they run: " +
			"do not make calls you do not need, and prefer one clear call over many small ones.",
		"If the user declines a call, follow their reason instead of retrying it.",
	}
}

// Install implements session.Extension.
func (g Gate) Install(b *session.Builder) error {
	b.ToolGate(func(ctx context.Context, call agent.Call) agent.Verdict {
		if !g.Requires(call.Spec) || IsAllowed(session.StateFrom(ctx), call.Name) {
			return agent.Allow()
		}
		payload, isResumed := agent.ResumeFrom(ctx)
		if !isResumed {
			return agent.Verdict{Suspend: &agent.Suspend{Reason: "needs approval"}}
		}
		var d Decision
		if err := json.Unmarshal(payload, &d); err != nil {
			return agent.Block("invalid approval payload")
		}
		if !d.Approved && !d.Always {
			return agent.Block("the user declined: " + cmp.Or(d.Reason, "no reason given"))
		}
		return agent.Allow()
	})
	return nil
}

// IsAllowed reports whether the tool is allowed for the rest of the
// conversation.
func IsAllowed(st session.State, tool string) bool {
	for _, raw := range st.Custom(AllowType) {
		var a allowance
		if json.Unmarshal(raw, &a) == nil && a.Tool == tool {
			return true
		}
	}
	return false
}

// Allow returns the Command allowing the tool for the rest of the
// conversation.
func Allow(tool string) session.Command {
	return session.AppendCustom{Type: AllowType, Data: agent.JSON(allowance{Tool: tool})}
}

// Waiting returns the calls Gate suspended that have not been answered yet.
func Waiting(st session.State) []session.PendingCall {
	var out []session.PendingCall
	for _, p := range st.Pending {
		if p.Layer == Name && !p.Resumed {
			out = append(out, p)
		}
	}
	return out
}

// Respond returns the Commands answering call with d, to apply in order. A
// decision that always allows the tool records the allowance before the
// Resume, so that after a crash in between the call is approved without
// asking again.
func Respond(call session.PendingCall, d Decision) []session.Command {
	var cmds []session.Command
	if d.Always {
		d.Approved = true
		cmds = append(cmds, Allow(call.Name))
	}
	return append(cmds, session.Resume{CallID: call.CallID, Payload: agent.JSON(d)})
}

// RespondTo returns the Commands answering the call callID with d, as
// Respond does. It fails, wrapping ErrNotWaiting, unless callID is a call
// waiting for approval (see Waiting): a decision that arrives with a call
// ID, from an HTTP request for example, cannot resume a call another
// extension suspended, and an Always allows the tool the call really uses.
func RespondTo(st session.State, callID string, d Decision) ([]session.Command, error) {
	waiting := Waiting(st)
	i := slices.IndexFunc(waiting, func(call session.PendingCall) bool { return call.CallID == callID })
	if i < 0 {
		return nil, fmt.Errorf("%w: %q", ErrNotWaiting, callID)
	}
	return Respond(waiting[i], d), nil
}

// AskFunc asks the user about one call.
type AskFunc func(ctx context.Context, call session.PendingCall) (Decision, error)

// Answer answers every call waiting for approval: calls to a tool allowed
// meanwhile (by an earlier answer of the same batch, or before a crash) are
// approved without asking; ask decides the others. The next Run continues
// the turn. An error from ask or from the session stops Answer; the calls
// not answered keep waiting.
func Answer(ctx context.Context, sess *session.Session, ask AskFunc) error {
	for _, call := range Waiting(sess.State()) {
		d := Decision{Approved: true}
		if !IsAllowed(sess.State(), call.Name) {
			var err error
			if d, err = ask(ctx, call); err != nil {
				return err
			}
		}
		for _, cmd := range Respond(call, d) {
			if err := sess.Do(ctx, cmd); err != nil {
				return err
			}
		}
	}
	return nil
}
