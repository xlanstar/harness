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
package uncertain

import (
	"context"
	"slices"
	"sync"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/session"
)

// Name is the extension name.
const Name = "uncertain"

// Reason is the reason of the Done event of a turn Stop ended.
const Reason = "outcome_unknown"

// skippedResult is the result of a call Stop did not run. It is not
// ambiguous: the call certainly did not happen.
const skippedResult = "not run: another call of this batch has an unknown outcome, so the turn ends here."

// Stop is the extension that ends a turn at the first uncertain result.
//
// Calls already running are not cancelled: cancelling a call that is not
// idempotent would make its outcome unknown too. Only calls that have not
// reached their tool yet are skipped, with an error result: in a
// sequential batch the calls after the uncertain one, in a parallel batch
// those still waiting for a slot of SetMaxParallelTools. Nested calls
// (agent.ExecuteTool) and the calls of sub-agents belong to the call that
// made them and are never skipped.
//
// Ending the turn depends only on the Path: AfterIteration looks at the
// recorded results, so a turn recovered after a crash ends too. Register
// Stop before the extensions whose AfterIteration hooks write steps (such
// as validate.Reply, codemode.Tool and steer.Queue): a crash after one of
// them wrote a step would lose Stop's End (design doc 6.1). That is its
// only constraint: skipping works wherever its tool middleware is, and
// extension/otelsession registered before it traces the skipped calls too.
//
// Skipping needs the results of the running batch too. Stop learns of
// them from EventToolDone events and keeps that in memory, per session (each
// Open installs its own) and reset when a Run starts and after each batch;
// results recorded before the batch started (before a crash or a pause)
// are read from the Path. Two limits: after a crash, a call recovery finds
// uncertain in a parallel batch is recorded after the other calls ran, so
// they are not skipped; and a crash right after a skipped call started
// makes recovery record it as uncertain if it cannot be replayed, since
// the kernel cannot tell it never ran.
type Stop struct{}

var _ session.Extension = Stop{}

// Name implements the optional extension name.
func (Stop) Name() string { return Name }

// Install implements session.Extension.
func (Stop) Install(b *session.Builder) error {
	running := &batch{}
	b.BeforeRun(func(context.Context, session.RunInfo) []session.Command {
		running.reset()
		return nil
	})
	b.WrapTool(func(next agent.ToolFunc) agent.ToolFunc {
		return func(ctx context.Context, call agent.Call) agent.Result {
			if ctx.Value(running) != nil { // inside a call of the batch
				return next(ctx, call)
			}
			if running.isTripped(ctx) {
				return agent.ErrorResult(skippedResult)
			}
			return next(context.WithValue(ctx, running, true), call)
		}
	})
	// EventToolDone carries the final result of every call of the batch,
	// including those the kernel records without running them (a call
	// recovery finds uncertain). Observers get it before the next call
	// starts or a waiting one gets its slot.
	b.Observe(func(_ context.Context, ev agent.Event) {
		isTopLevelResult := ev.Kind == agent.EventToolDone && ev.ParentCallID == "" && ev.Result != nil
		if isTopLevelResult && agent.IsAmbiguous(*ev.Result) {
			running.trip()
		}
	})
	b.AfterIteration(func(_ context.Context, it session.Iteration) []session.Command {
		running.reset()
		if slices.ContainsFunc(it.Results, func(r agent.ToolResult) bool { return agent.IsAmbiguous(r.Result) }) {
			return []session.Command{session.End{Reason: Reason}}
		}
		return nil
	})
	return nil
}

// batch is what Stop knows about the batch running in its session. One
// session runs at most one batch at a time, and each Open installs a new
// Stop, so a batch value is never shared between sessions. Its address
// is also the context key marking calls made inside a call it wraps.
type batch struct {
	mu                 sync.Mutex
	hasCheckedRecorded bool
	hasTripped         bool
}

func (b *batch) reset() {
	b.mu.Lock()
	b.hasCheckedRecorded, b.hasTripped = false, false
	b.mu.Unlock()
}

func (b *batch) trip() {
	b.mu.Lock()
	b.hasTripped = true
	b.mu.Unlock()
}

// isTripped reports whether a call of the batch is uncertain. The first
// call reads the results recorded before the batch started (after a crash
// or a pause) from the state in ctx.
func (b *batch) isTripped(ctx context.Context) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.hasCheckedRecorded {
		b.hasCheckedRecorded = true
		b.hasTripped = b.hasTripped || hasRecordedUncertain(session.StateFrom(ctx))
	}
	return b.hasTripped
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
