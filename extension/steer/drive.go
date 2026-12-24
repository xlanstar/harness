package steer

import (
	"context"
	"iter"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/session"
)

// Drive answers the messages in q: it flushes q and runs sess, again while
// messages are left waiting after a Run (pushed too late for its last safe
// point) or a message was written after the turn settled, and yields the
// events of every Run, each Run's Done included.
//
// It stops after a Run that ends suspended, aborted or with a model error
// (Done.Reason ReasonSuspended, ReasonAborted, ReasonError), since another
// Run would not answer the messages left, and after an error, which it
// yields last. Breaking out of the loop aborts the Run in progress, as with
// Run. To stop it otherwise, abort the session or Clear q.
//
// delivered, if not nil, receives the messages that entered the
// conversation, each once and in order: those Flush wrote, and those
// taken at a safe point, as soon as their step is written. It is called
// from the goroutine ranging over Drive.
//
// Call it when no Run is in progress; one Drive per session at a time.
func Drive(
	ctx context.Context,
	q *Queue,
	sess *session.Session,
	delivered func([]Message),
) iter.Seq2[agent.Event, error] {
	report := func(msgs []Message) {
		if delivered != nil && len(msgs) > 0 {
			delivered(msgs)
		}
	}
	return func(yield func(agent.Event, error) bool) {
		shouldRunAgain := true
		for shouldRunAgain {
			shouldRunAgain = flushAndRun(ctx, q, sess, report, yield)
		}
	}
}

// flushAndRun flushes q, runs sess once and yields the events of the Run. It
// reports whether another Run must follow.
func flushAndRun(
	ctx context.Context,
	q *Queue,
	sess *session.Session,
	report func([]Message),
	yield func(agent.Event, error) bool,
) bool {
	flushed, err := q.Flush(ctx, sess)
	report(flushed)
	if err != nil {
		yield(agent.Event{}, err)
		return false
	}
	var last agent.Event
	for ev, err := range sess.Run(ctx) {
		if err != nil {
			yield(agent.Event{}, err)
			return false
		}
		if ev.Kind == agent.EventStepAppended && ev.StepKind == string(session.KindMessage) {
			report(q.Delivered(sess.State()))
		}
		if !yield(ev, nil) {
			return false
		}
		last = ev
	}
	switch last.Reason {
	case session.ReasonSuspended, session.ReasonAborted, session.ReasonError, session.ReasonIdle:
		return false
	}
	// A message taken at the safe point where another hook's End settled the
	// turn is written after the Settled: only another Run answers it.
	return q.Len() > 0 || !sess.State().Settled
}
