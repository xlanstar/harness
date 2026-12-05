// Package uncertain ends a turn as soon as a tool call's outcome is
// unknown, so the model does not act on a guess or repeat an effect that
// may already have happened.
//
// A result is uncertain when agent.IsAmbiguous reports true: a tool
// returned an error wrapping agent.ErrOutcomeUnknown (a request that timed
// out after it was sent), or recovery found a call that had started and
// cannot be replayed. Stop then skips the calls of the same batch that have
// not started, and ends the turn with Reason once the batch is recorded,
// without calling the model again. The application tells the user, who can
// check what happened before going on.
//
//	sess, err := session.Open(ctx, store, head, uncertain.Stop{}, assistant, tools)
//	for ev, err := range sess.Run(ctx) {
//		if ev.Kind == agent.EventDone && ev.Reason == uncertain.Reason {
//			fmt.Println("a tool's outcome is unknown; check it before going on")
//		}
//	}
//
// # Without session
//
// A turn executor, which runs agent.Loop itself (design doc chapter 3),
// uses the parts Stop installs: a Skipper skips the calls, and Decide tells
// its AfterIteration how the turn ends. With ModeFailTurn the turn fails
// instead: Loop.Run ends with agent.StatusFailed and an Outcome.Err
// wrapping agent.ErrOutcomeUnknown.
//
//	skipper := &uncertain.Skipper{} // one per Loop.Run
//	exec, err := agent.NewExecutor(tools, gates, []agent.ToolMiddleware{skipper.Middleware()})
//	loop := agent.Loop{
//		Exec: exec,
//		Emit: func(ev agent.Event) {
//			skipper.Observe(ctx, ev)
//			// ...
//		},
//		// ...
//	}
//
//	// in its agent.Hooks:
//	func (h *hooks) AfterIteration(ctx context.Context, it agent.Iteration) (agent.Control, error) {
//		h.skipper.Reset()
//		return uncertain.Decide(it, uncertain.ModeFailTurn)
//	}
package uncertain

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/session"
)

// Name is the extension name.
const Name = "uncertain"

// Reason is the reason of the Done event of a turn Stop ended, and of the
// agent.Control Decide returns with ModeEndTurn.
const Reason = "outcome_unknown"

// skippedResult is the result of a call Skipper did not run. It is not
// ambiguous: the call certainly did not happen.
const skippedResult = "not run: another call of this batch has an unknown outcome, so the turn ends here."

// Mode is how Decide ends a turn with an uncertain result. The zero value
// is ModeEndTurn. Stop has no Mode: it always ends the turn.
type Mode int

// Modes of Decide.
const (
	// ModeEndTurn ends the turn with Reason, as Stop does.
	ModeEndTurn Mode = iota
	// ModeFailTurn fails the turn with an error wrapping
	// agent.ErrOutcomeUnknown, for a turn executor whose upstream treats an
	// unknown outcome as a failed turn.
	ModeFailTurn
)

// Find returns the first uncertain result of the iteration, in the order
// of its calls.
func Find(it agent.Iteration) (agent.ToolResult, bool) {
	i := slices.IndexFunc(it.Results, func(r agent.ToolResult) bool { return agent.IsAmbiguous(r.Result) })
	if i < 0 {
		return agent.ToolResult{}, false
	}
	return it.Results[i], true
}

// Decide returns what an agent.Hooks AfterIteration returns for it under
// mode. For an iteration with an uncertain result, that is Control{End: true,
// Reason: Reason} with ModeEndTurn, and an agent.FailTurn error wrapping
// agent.ErrOutcomeUnknown with ModeFailTurn; for other iterations, the zero
// Control and no error. It depends only on the recorded results, so the
// decision is the same for a turn rebuilt from its record.
//
// While calls of the iteration are suspended (Iteration.Pending), it
// returns the End control in either mode, so the turn suspends: a failed
// turn would leave those calls without a result, which the Loop does not
// record. Once they are resumed, the batch's iteration holds the uncertain
// result again and Decide fails the turn then.
func Decide(it agent.Iteration, mode Mode) (agent.Control, error) {
	r, ok := Find(it)
	switch {
	case !ok:
		return agent.Control{}, nil
	case mode == ModeEndTurn || len(it.Pending) > 0:
		return agent.Control{End: true, Reason: Reason}, nil
	default:
		return agent.Control{}, agent.FailTurn(
			fmt.Errorf("%w: tool call %s (%s)", agent.ErrOutcomeUnknown, r.CallID, r.Name))
	}
}

// Skipper skips the calls of a batch that have not reached their tool once
// a call of the batch has an uncertain result: in a sequential batch the
// calls after the uncertain one, in a parallel batch those still waiting
// for a slot of the parallel limit. Each gets an error result, so the call
// still has a ToolStarted but certainly did not run. It is the part of
// Stop that needs no session.
//
// Calls already running are not cancelled: cancelling a call that is not
// idempotent would make its outcome unknown too. Nested calls
// (agent.ExecuteTool) and the calls of sub-agents belong to the call that
// made them and are never skipped.
//
// Install Middleware as tool middleware, and call Observe with every event
// synchronously, as agent.Loop's Emit or a session observer does: it learns
// of the batch's results from EventToolDone, which comes before the next
// call of the batch starts or a waiting one gets its slot. Call Reset after
// each batch (in AfterIteration) and before each run, since a run that
// ended inside a batch leaves the batch tripped; or use a new Skipper for
// each run.
//
// The zero value is ready to use. A Skipper serves one run at a time, and
// its methods may be called concurrently by the calls of a parallel batch.
// It must not be copied after first use.
type Skipper struct {
	// HasRecordedUncertain, if set, reports whether a result recorded for
	// the running batch before it started is uncertain: after a crash, or
	// for a batch resumed after a pause. The first call of each batch that
	// reaches Middleware asks it once, with its ctx; nil means none is. The
	// other calls of the batch wait for its answer, so it must be quick and
	// must not call the Skipper's methods.
	HasRecordedUncertain func(ctx context.Context) bool

	mu                 sync.Mutex
	hasCheckedRecorded bool
	hasTripped         bool
}

// Middleware is the tool middleware that skips the calls. It marks the
// ctx of the calls it runs, so the nested calls they make pass through.
func (s *Skipper) Middleware() agent.ToolMiddleware {
	return func(next agent.ToolFunc) agent.ToolFunc {
		return func(ctx context.Context, call agent.Call) agent.Result {
			if ctx.Value(s) != nil { // inside a call of the batch
				return next(ctx, call)
			}
			if s.isTripped(ctx) {
				return agent.ErrorResult(skippedResult)
			}
			return next(context.WithValue(ctx, s, true), call)
		}
	}
}

// Observe is an agent.Observer that trips the batch at the first uncertain
// result of its calls. EventToolDone carries the final result of every
// call of the batch, including those recorded without running (a call
// recovery finds uncertain); nested calls have a ParentCallID.
func (s *Skipper) Observe(_ context.Context, ev agent.Event) {
	isTopLevelResult := ev.Kind == agent.EventToolDone && ev.ParentCallID == "" && ev.Result != nil
	if isTopLevelResult && agent.IsAmbiguous(*ev.Result) {
		s.mu.Lock()
		s.hasTripped = true
		s.mu.Unlock()
	}
}

// Reset forgets the batch, so the next one starts untripped and asks
// HasRecordedUncertain again.
func (s *Skipper) Reset() {
	s.mu.Lock()
	s.hasCheckedRecorded, s.hasTripped = false, false
	s.mu.Unlock()
}

func (s *Skipper) isTripped(ctx context.Context) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.hasCheckedRecorded {
		s.hasCheckedRecorded = true
		s.hasTripped = s.hasTripped || (s.HasRecordedUncertain != nil && s.HasRecordedUncertain(ctx))
	}
	return s.hasTripped
}

// Stop is the extension that ends a turn at the first uncertain result. It
// installs a Skipper and ends the turn as Decide does with ModeEndTurn.
//
// It has no Mode and cannot fail the turn: a session hook ends a turn only
// with End, which records a Reason and no error, while a failed turn
// (Settled with session.ReasonError and its error) comes only from the
// Loop, for a model error. Failing the next model call instead would first
// run safe point ② and BeforeModel (writing queued messages, maybe
// compacting), and End{Reason: session.ReasonError} would report a failure
// without its error; a hook that fails the turn would need a new Command
// (design doc chapter 10).
//
// Ending the turn depends only on the Path: AfterIteration looks at the
// recorded results, so a turn recovered after a crash ends too. Register
// Stop before the extensions whose AfterIteration hooks write steps (such
// as validate.Reply, codemode.Tool and steer.Queue): a crash after one of
// them wrote a step would lose Stop's End (design doc 6.1). That is its
// only constraint: skipping works wherever its tool middleware is, and
// extension/otelsession registered before it traces the skipped calls too.
//
// Each Open installs its own Skipper, reset when a Run starts and after
// each batch; results recorded before the batch started (before a crash or
// a pause) are read from the Path. Two limits: after a crash, a call
// recovery finds uncertain in a parallel batch is recorded after the other
// calls ran, so they are not skipped; and a crash right after a skipped
// call started makes recovery record it as uncertain if it cannot be
// replayed, since the kernel cannot tell it never ran.
type Stop struct{}

var _ session.Extension = Stop{}

// Name implements the optional extension name.
func (Stop) Name() string { return Name }

// Install implements session.Extension.
func (Stop) Install(b *session.Builder) error {
	skipper := &Skipper{HasRecordedUncertain: func(ctx context.Context) bool {
		return hasRecordedUncertain(session.StateFrom(ctx))
	}}
	b.BeforeRun(func(context.Context, session.RunInfo) []session.Command {
		skipper.Reset()
		return nil
	})
	b.WrapTool(skipper.Middleware())
	b.Observe(skipper.Observe)
	b.AfterIteration(func(_ context.Context, it session.Iteration) []session.Command {
		skipper.Reset()
		if _, ok := Find(it); ok {
			return []session.Command{session.End{Reason: Reason}}
		}
		return nil
	})
	return nil
}

// hasRecordedUncertain reports whether a result already recorded for the
// last batch is uncertain. The results of a batch follow its assistant
// message.
func hasRecordedUncertain(st session.State) bool {
	// Conversation copies the whole context, and this runs for every batch.
	// Most batches have no result recorded yet, which Messages shows
	// without a copy: the entries it leaves out (omitted by ContextEdit)
	// are never results.
	if !hasResultAfterReply(st.Messages) {
		return false
	}
	ids := map[string]bool{}
	for _, e := range slices.Backward(st.Conversation()) {
		if e.Message.Role == ai.RoleAssistant {
			break
		}
		if e.Message.Role == ai.RoleTool {
			ids[e.StepID] = true
		}
	}
	if len(ids) == 0 {
		return false
	}
	return slices.ContainsFunc(st.ToolResults(), func(r agent.ToolResult) bool {
		return ids[r.StepID] && agent.IsAmbiguous(r.Result)
	})
}

// hasResultAfterReply reports whether a tool result follows the last
// assistant message.
func hasResultAfterReply(msgs []ai.Message) bool {
	for _, m := range slices.Backward(msgs) {
		switch m.Role {
		case ai.RoleAssistant:
			return false
		case ai.RoleTool:
			return true
		}
	}
	return false
}
