package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/xlanstar/harness/ai"
)

// Hooks are the safe points the loop calls back into. session implements
// them: applying queued Commands, Loadout and extension hooks. A turn
// executor implements its own (design doc chapter 3).
type Hooks interface {
	// PrepareModel is safe point ①. overflow is non-nil when the previous
	// call failed with ai.ErrContextOverflow: the hooks get one chance to
	// shrink the context before the call is retried once. PrepareModel
	// fails the turn (FailTurn) when they did not.
	PrepareModel(ctx context.Context, overflow error) (Prepared, error)
	// AfterIteration runs after all results of an iteration are recorded,
	// followed by safe point ②.
	AfterIteration(ctx context.Context, it Iteration) (Control, error)
	// BeforeSettle is safe point ③ followed by the BeforeSettle hooks.
	BeforeSettle(ctx context.Context) (Control, error)
}

// Prepared is a model call ready to stream.
type Prepared struct {
	Request ai.ChatRequest
	Model   ModelFunc // wrapped with model middleware
}

// Control is what a safe point decided.
type Control struct {
	Continue bool   // call the model again
	End      bool   // end the turn
	Reason   string // End only; empty means ReasonEnd
	Batch    *Batch // calls resumed while running: execute them
}

// Start tells the loop where to begin, derived from the end of the Path.
type Start struct {
	Batch     *Batch     // unfinished tool calls
	Iteration *Iteration // finished iteration whose AfterIteration has not run
	Settle    bool       // go straight to safe point ③
}

// Status is how a run ended.
type Status int

// Statuses of an Outcome. They start at 1 so that a zero Outcome is not
// mistaken for a settled one.
const (
	StatusSettled Status = iota + 1
	StatusSuspended
	StatusAborted
	StatusFailed
)

// Outcome is how Loop.Run ended; each field after Status is set only for the
// statuses noted on it.
type Outcome struct {
	Status  Status
	Reason  string   // StatusSettled
	Pending []string // StatusSuspended
	// Err is, for StatusFailed, the error that ended the turn. For
	// StatusAborted it is the model error observed when cancelled, if any:
	// the error the interrupted model call ended with, as is (often the
	// provider's context.Canceled, or ai.ErrIncomplete when the stream just
	// stopped). It is nil when the cancellation came at any other point.
	Err error
}

type failTurnError struct{ err error }

func (f failTurnError) Error() string { return f.err.Error() }
func (f failTurnError) Unwrap() error { return f.err }

// FailTurn marks a hook error as ending the turn (like a model error)
// rather than aborting the run as a failure to record.
func FailTurn(err error) error { return failTurnError{err: err} }

// Loop is the agent loop. It records facts through Commit and only advances
// once they are recorded.
type Loop struct {
	Exec          *Executor
	Hooks         Hooks
	Commit        CommitFunc
	Emit          func(Event)                           // must be safe for concurrent use
	Active        func(string) bool                     // tools the model may call
	ToolContext   func(context.Context) context.Context // nil: tools get the run context
	MaxIterations int                                   // model calls per run; 0 = unlimited
	// MaxParallelTools limits tool calls running at once (see
	// BatchEnv.MaxParallel); 0 = unlimited.
	MaxParallelTools int
}

// Reasons for StatusSettled.
const (
	ReasonStop          = "stop"
	ReasonEnd           = "end"
	ReasonTerminate     = "terminate"
	ReasonMaxIterations = "max_iterations"
)

type phase int

const (
	phaseModel phase = iota
	phaseTools
	phaseAfter
	phaseSettle
)

// Run runs until the turn settles, suspends, is aborted or fails. A non-nil
// error means a fact could not be recorded; the caller must stop without
// recording anything else (recovery resumes from the Path).
func (l *Loop) Run(ctx context.Context, start Start) (Outcome, error) {
	r := newLoopRun(l, start)
	for ctx.Err() == nil {
		outcome, err := r.runPhase(ctx)
		if err != nil || outcome.Status != 0 {
			return outcome, err
		}
	}
	return Outcome{Status: StatusAborted}, nil
}

// loopRun is the working state of one Loop.Run. A phase that does not end
// the run returns a zero Outcome, and next says how to go on.
type loopRun struct {
	loop       *Loop
	next       phase
	batch      *Batch
	it         Iteration
	iterations int
	overflow   error // the context overflow being recovered from
	// Each model call is retried once after an overflow: a second
	// overflow of the same call fails the turn.
	hasRetriedOverflow bool
}

func newLoopRun(l *Loop, start Start) *loopRun {
	r := &loopRun{loop: l, next: phaseModel}
	switch {
	case start.Batch != nil:
		r.batch, r.next = start.Batch, phaseTools
	case start.Iteration != nil:
		r.it, r.next = *start.Iteration, phaseAfter
	case start.Settle:
		r.next = phaseSettle
	}
	return r
}

func (r *loopRun) emit(ev Event) {
	ev.Iteration = r.iterations
	r.loop.Emit(ev)
}

func (r *loopRun) runPhase(ctx context.Context) (Outcome, error) {
	switch r.next {
	case phaseTools:
		return r.runTools(ctx)
	case phaseAfter:
		return r.afterIteration(ctx)
	case phaseSettle:
		return r.settle(ctx)
	default:
		return r.callModel(ctx)
	}
}

func (r *loopRun) callModel(ctx context.Context) (Outcome, error) {
	l := r.loop
	if r.overflow == nil {
		r.iterations++
		if l.MaxIterations > 0 && r.iterations > l.MaxIterations {
			return Outcome{Status: StatusSettled, Reason: ReasonMaxIterations}, nil
		}
		r.emit(Event{Kind: EventIterationStart})
	}
	prepared, err := l.Hooks.PrepareModel(ctx, r.overflow)
	r.overflow = nil
	if err != nil {
		return l.outcomeOfHookError(ctx, err)
	}
	// A reply that completed is recorded as it is even when the run
	// was cancelled meanwhile: the cancellation is handled after it.
	msg, err := l.stream(ctx, prepared, r.emit)
	if err != nil {
		return r.recoverModelError(ctx, msg, err)
	}
	r.hasRetriedOverflow = false
	id, err := l.Commit(ctx, Fact{Kind: FactAssistant, Message: msg})
	if err != nil {
		return Outcome{}, err
	}
	r.emit(Event{Kind: EventModelDone, Message: new(msg)})
	if len(msg.ToolCalls()) == 0 {
		r.it, r.next = Iteration{Assistant: msg, AssistantID: id}, phaseAfter
		return Outcome{}, nil
	}
	r.batch = NewBatch(msg, id)
	// Called here, past the cancellation check of Run: after a
	// cancellation the batch still records an aborted result for each
	// call (invariant 1).
	return r.runTools(ctx)
}

// recoverModelError has the call retried after its first context overflow;
// any other error ends the run.
func (r *loopRun) recoverModelError(ctx context.Context, msg ai.Message, err error) (Outcome, error) {
	if ctx.Err() != nil {
		return r.loop.abortModel(ctx, msg, err)
	}
	if errors.Is(err, ai.ErrContextOverflow) && !r.hasRetriedOverflow {
		r.hasRetriedOverflow, r.overflow, r.next = true, err, phaseModel
		return Outcome{}, nil
	}
	return r.loop.failModel(ctx, msg, err)
}

func (r *loopRun) runTools(ctx context.Context) (Outcome, error) {
	it, wasAborted, err := r.loop.runBatch(ctx, r.batch, r.iterations)
	if err != nil {
		return Outcome{}, err
	}
	if wasAborted {
		return Outcome{Status: StatusAborted}, nil
	}
	r.it, r.next = it, phaseAfter
	return Outcome{}, nil
}

func (r *loopRun) afterIteration(ctx context.Context) (Outcome, error) {
	ctrl, err := r.loop.Hooks.AfterIteration(ctx, r.it)
	if err != nil {
		return r.loop.outcomeOfHookError(ctx, err)
	}
	if ctx.Err() != nil {
		return Outcome{Status: StatusAborted}, nil
	}
	hasResultsForModel := len(r.it.Results) > 0 && !r.it.IsTerminated()
	switch {
	case ctrl.Batch != nil:
		r.batch, r.next = ctrl.Batch, phaseTools
	case len(r.it.Pending) > 0:
		return Outcome{Status: StatusSuspended, Pending: r.it.Pending}, nil
	case ctrl.End:
		return Outcome{Status: StatusSettled, Reason: cmp.Or(ctrl.Reason, ReasonEnd)}, nil
	case ctrl.Continue || hasResultsForModel:
		r.next = phaseModel
	default:
		r.next = phaseSettle
	}
	return Outcome{}, nil
}

func (r *loopRun) settle(ctx context.Context) (Outcome, error) {
	ctrl, err := r.loop.Hooks.BeforeSettle(ctx)
	if err != nil {
		return r.loop.outcomeOfHookError(ctx, err)
	}
	if ctx.Err() != nil {
		return Outcome{Status: StatusAborted}, nil
	}
	if ctrl.End {
		return Outcome{Status: StatusSettled, Reason: cmp.Or(ctrl.Reason, ReasonEnd)}, nil
	}
	if ctrl.Continue {
		r.next = phaseModel
		return Outcome{}, nil
	}
	reason := ReasonStop
	if r.it.IsTerminated() {
		reason = ReasonTerminate
	}
	return Outcome{Status: StatusSettled, Reason: reason}, nil
}

func (l *Loop) outcomeOfHookError(ctx context.Context, err error) (Outcome, error) {
	if ft, ok := errors.AsType[failTurnError](err); ok {
		if ctx.Err() != nil {
			return Outcome{Status: StatusAborted}, nil
		}
		return Outcome{Status: StatusFailed, Err: ft.err}, nil
	}
	return Outcome{}, err
}

func (l *Loop) runBatch(ctx context.Context, batch *Batch, iteration int) (it Iteration, isAborted bool, err error) {
	if l.ToolContext != nil {
		ctx = l.ToolContext(ctx)
	}
	return l.Exec.RunBatch(ctx, *batch, BatchEnv{
		Commit:      l.Commit,
		Emit:        l.Emit,
		Active:      l.Active,
		Iteration:   iteration,
		MaxParallel: l.MaxParallelTools,
	})
}

// stream returns what the model produced even when it fails, so the caller
// can record it. It fails with ai.ErrIncomplete unless the final chunk was
// seen, so a nil error means the reply completed.
func (l *Loop) stream(ctx context.Context, prepared Prepared, emit func(Event)) (ai.Message, error) {
	var acc ai.Accumulator
	err := accumulate(ctx, prepared, &acc, emit)
	if err == nil && !acc.IsComplete() {
		err = ai.ErrIncomplete
	}
	return acc.Message(), err
}

// ErrModelPanicked is wrapped by the error that ends a turn because the
// model panicked, which breaks the Model contract. Only the live error
// (Outcome.Err, EventDone.Err) wraps it: the Path records its text.
var ErrModelPanicked = errors.New("agent: model panicked")

// modelPanicError keeps the text "model panicked: <value>" that predates
// ErrModelPanicked: the Path records it, so new text would change the IDs
// of the Steps that record a model panic.
type modelPanicError struct{ text string }

func (e modelPanicError) Error() string { return e.text }
func (modelPanicError) Unwrap() error   { return ErrModelPanicked }

// accumulate turns a panic, which breaks the Model contract, into an error:
// it fails the turn instead of the process.
func accumulate(ctx context.Context, prepared Prepared, acc *ai.Accumulator, emit func(Event)) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = modelPanicError{text: fmt.Sprintf("model panicked: %v", r)}
		}
	}()
	// By chunk index: only some chunks of a part may carry the flag. Nil
	// until one does, which most streams never do.
	var isRedacted map[int]bool
	for chunk, streamErr := range prepared.Model(ctx, prepared.Request) {
		if streamErr != nil {
			return streamErr
		}
		acc.Add(chunk)
		if chunk.Redacted {
			if isRedacted == nil {
				isRedacted = map[int]bool{}
			}
			isRedacted[chunk.Index] = true
		}
		if chunk.Text == "" {
			continue
		}
		switch partType := acc.TypeAt(chunk.Index); partType {
		case ai.PartText, ai.PartThinking:
			emit(Event{
				Kind:     EventTextDelta,
				Text:     chunk.Text,
				Thinking: partType == ai.PartThinking,
				Redacted: isRedacted[chunk.Index],
				Part:     chunk.Index,
			})
		}
	}
	return nil
}

// failModel ends the turn after a model error. The text the model already
// produced is recorded with StopError, so what the user saw is kept.
func (l *Loop) failModel(ctx context.Context, msg ai.Message, err error) (Outcome, error) {
	failed := Outcome{Status: StatusFailed, Err: err}
	partial, ok := partialReply(msg)
	if !ok {
		return failed, nil
	}
	if _, cerr := l.Commit(ctx, Fact{Kind: FactAssistant, Message: partial, Err: err}); cerr != nil {
		return Outcome{}, cerr
	}
	return failed, nil
}

// partialReply keeps only the non-blank text of a reply cut short by an
// error. Tool calls are dropped so they never run (their arguments may be
// truncated), and so is thinking, which may lack the signature providers
// require to replay it. Text signatures (provider item IDs) are dropped
// too: the item never completed. It reports false when no text is left.
func partialReply(msg ai.Message) (ai.Message, bool) {
	var text []ai.Part
	for _, p := range msg.Content {
		if p.Type == ai.PartText && strings.TrimSpace(p.Text) != "" {
			text = append(text, ai.TextPart(p.Text))
		}
	}
	if len(text) == 0 {
		return ai.Message{}, false
	}
	msg.Content = text
	msg.StopReason = ai.StopError
	return msg, true
}

// abortModel records what the model produced before the cancellation and
// gives each of its tool calls an aborted result. modelErr is reported in the
// Outcome only: the Path records a cancellation, not a model failure.
func (l *Loop) abortModel(ctx context.Context, msg ai.Message, modelErr error) (Outcome, error) {
	aborted := Outcome{Status: StatusAborted, Err: modelErr}
	if len(msg.Content) == 0 {
		return aborted, nil
	}
	msg.StopReason = ai.StopAborted
	if _, err := l.Commit(ctx, Fact{Kind: FactAssistant, Message: msg}); err != nil {
		return Outcome{}, err
	}
	for i, call := range msg.ToolCalls() {
		if _, err := l.Commit(ctx, toolResultFact(call.ID, call.Name, i, AbortedResult())); err != nil {
			return Outcome{}, err
		}
	}
	return aborted, nil
}
