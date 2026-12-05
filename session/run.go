package session

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"sync"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
)

// Done reasons besides agent.Reason*.
const (
	ReasonSettled   = "settled"   // nothing to do: the Path was already settled
	ReasonIdle      = "idle"      // nothing to do: no input
	ReasonSuspended = "suspended" // calls wait for Resume (Done.Pending); the turn is not settled
	ReasonAborted   = "aborted"
	ReasonError     = "error"
)

var errStopped = errors.New("session: run consumer stopped")

// AbortError is the cancellation cause of an Abort. Cancelling the ctx of
// Run with it as the cause (context.WithCancelCause) aborts the run as
// Abort{Reason} does; the run records the cause's Error in Settled.
type AbortError struct{ Reason string }

func (e AbortError) Error() string {
	if e.Reason == "" {
		return "aborted"
	}
	return "aborted: " + e.Reason
}

// Run runs the agent loop until the turn settles or suspends, yielding
// events. A Run that does not yield an error ends with exactly one Done
// event, its last; Done.Reason says why (agent.Reason* or session.Reason*).
// A model error ends the turn: it is reported only as Done{Reason:
// ReasonError, Err}, never yielded. Run yields an error, as its last
// element and without a Done, only when it stops without settling the
// turn: a failed Store write (*StoreError; recover with Open and Run), an
// invalid command from a hook, or ErrRunning.
//
// Only one Run may be in progress. If the Path is settled and there is no
// new input, it yields Done at once. Breaking out of the loop aborts the
// run. So does cancelling ctx, even before Run starts: a run with work to
// do ends with Done{Reason: ReasonAborted} and records context.Cause(ctx)
// in Settled, so a cause of AbortError{Reason} records what Abort{Reason}
// does.
func (s *Session) Run(ctx context.Context) iter.Seq2[agent.Event, error] {
	return func(yield func(agent.Event, error) bool) {
		r, err := s.beginRun(ctx, yield)
		if err != nil {
			yield(agent.Event{}, err)
			return
		}
		defer s.endRun(ctx, r)
		r.execute() //nolint:contextcheck // r.ctx is derived from ctx in beginRun.
	}
}

// runner is the state of one Run in progress.
type runner struct {
	session *Session
	ctx     context.Context
	cancel  context.CancelCauseFunc
	cause   Cause
	yield   func(agent.Event, error) bool

	emitMu    sync.Mutex
	isStopped bool // the consumer stopped or got an error: yield must not be called again

	endedBy *SettledBody // the Settled an AfterIteration End wrote; the run ends with it
}

func (s *Session) beginRun(ctx context.Context, yield func(agent.Event, error) bool) (*runner, error) {
	s.idleMu.Lock()
	defer s.idleMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeRun != nil {
		return nil, ErrRunning
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	r := &runner{session: s, ctx: runCtx, cancel: cancel, cause: s.nextCause, yield: yield}
	s.nextCause = CauseRecover
	s.activeRun = r
	return r, nil
}

// endRun applies commands that were queued but never reached a safe point, as
// if they had been sent while idle. A Send is written even while calls wait
// for Resume, which an idle Do refuses: Do already accepted it, and nothing
// is left to report the refusal to, so refusing would lose it.
func (s *Session) endRun(ctx context.Context, r *runner) {
	s.idleMu.Lock()
	defer s.idleMu.Unlock()
	ctx = context.WithoutCancel(ctx)
	// activeRun stays set until the queue is empty, so a Do racing with
	// endRun is queued and applied here rather than concurrently.
	for {
		s.mu.Lock()
		leftover := s.queued
		s.queued = nil
		if len(leftover) == 0 {
			s.activeRun = nil
			s.mu.Unlock()
			break
		}
		s.mu.Unlock()
		for _, cmd := range leftover {
			_, _ = s.apply(ctx, nil, cmd, fromApp, atIdle)
		}
	}
	r.cancel(nil)
}

func (r *runner) abort(reason string) { r.cancel(AbortError{Reason: reason}) }

// emit delivers an event to observers and the consumer. It serializes
// delivery, so it may be called from parallel tool goroutines.
func (r *runner) emit(ev agent.Event) {
	r.emitMu.Lock()
	defer r.emitMu.Unlock()
	for _, observe := range r.session.config.observers {
		observe(r.ctx, ev)
	}
	if r.isStopped {
		return
	}
	if !r.yield(ev, nil) {
		r.isStopped = true
		r.cancel(errStopped)
	}
}

func (r *runner) fail(err error) {
	r.emitMu.Lock()
	defer r.emitMu.Unlock()
	if !r.isStopped {
		r.isStopped = true
		r.yield(agent.Event{}, err)
	}
}

// startKind is what planStart found at the end of the Path.
type startKind int

const (
	startRunnable startKind = iota
	startNoInput
	startSettled
	startSuspended
	startFailed // a model error ended the turn; only Settled is missing
)

func hasRunnableCalls(batch *agent.Batch) bool {
	for _, call := range batch.Calls {
		switch call.Status {
		case agent.CallNew, agent.CallStarted, agent.CallResumed:
			return true
		}
	}
	return false
}

// planStart decides where to continue from the end of the Path (chapter 6.1).
func planStart(st State) (agent.Start, startKind) {
	if st.Settled {
		return agent.Start{}, startSettled
	}
	if st.failure != "" {
		return agent.Start{}, startFailed
	}
	if batch := st.batch; batch != nil {
		if !hasRunnableCalls(batch) {
			return agent.Start{}, startSuspended
		}
		return agent.Start{Batch: batch}, startRunnable
	}
	if st.endedIteration != nil {
		return agent.Start{Iteration: st.endedIteration}, startRunnable
	}
	switch st.lastRole {
	case "":
		return agent.Start{}, startNoInput
	case ai.RoleAssistant:
		return agent.Start{Settle: true}, startRunnable
	case ai.RoleTool:
		return agent.Start{Settle: st.isLastBatchTerminated}, startRunnable
	}
	return agent.Start{}, startRunnable
}

func pendingCallIDs(st State) []string {
	var ids []string
	for _, pending := range st.Pending {
		ids = append(ids, pending.CallID)
	}
	return ids
}

func (r *runner) execute() {
	s := r.session
	r.emit(agent.Event{Kind: agent.EventRunStart, Reason: string(r.cause)})
	if r.exitIfNothingToDo(s.State()) {
		return
	}
	for _, hook := range s.config.beforeRunHooks {
		st := s.State()
		cmds := hook(s.withState(r.ctx, st), RunInfo{Cause: r.cause, State: st})
		if _, err := s.applyHookCommands(r.ctx, r, cmds, atBeforeRun); err != nil {
			r.fail(err)
			return
		}
	}
	st := s.State()
	if r.exitIfNothingToDo(st) {
		return
	}
	outcome, err := r.runLoop(st)
	if err != nil {
		r.fail(err)
		return
	}
	if err := r.finish(outcome); err != nil {
		r.fail(err)
	}
}

// runLoop continues the agent loop where the Path ends. A turn a model
// error ended only lacks its Settled, so it fails without calling the model.
func (r *runner) runLoop(st State) (agent.Outcome, error) {
	start, kind := planStart(st)
	if kind == startFailed {
		return agent.Outcome{Status: agent.StatusFailed, Err: errors.New(st.failure)}, nil
	}
	s := r.session
	loop := agent.Loop{
		Exec:             s.config.executor,
		Hooks:            r,
		Commit:           r.commit,
		Emit:             r.emit,
		Active:           r.isToolCallable,
		ToolContext:      r.toolContext,
		MaxIterations:    s.config.maxIterations,
		MaxParallelTools: s.config.maxParallelTools,
	}
	return loop.Run(r.ctx, start)
}

// exitIfNothingToDo emits the Done of a run with nothing to do at st and
// reports whether it did.
func (r *runner) exitIfNothingToDo(st State) bool {
	switch _, kind := planStart(st); kind {
	case startSettled:
		r.emit(agent.Event{Kind: agent.EventDone, Text: st.LastAnswer(), Reason: ReasonSettled})
	case startNoInput:
		r.emit(agent.Event{Kind: agent.EventDone, Reason: ReasonIdle})
	case startSuspended:
		r.emit(agent.Event{
			Kind:    agent.EventDone,
			Text:    st.LastAnswer(),
			Reason:  ReasonSuspended,
			Pending: pendingCallIDs(st),
		})
	default:
		return false
	}
	return true
}

func (r *runner) finish(outcome agent.Outcome) error {
	if r.endedBy != nil { // the turn is settled: an abort after it changes nothing
		r.done(*r.endedBy, nil)
		return nil
	}
	ctx := context.WithoutCancel(r.ctx)
	switch outcome.Status {
	case agent.StatusSuspended:
		st := r.session.State()
		r.emit(agent.Event{Kind: agent.EventDone, Text: st.LastAnswer(), Reason: ReasonSuspended, Pending: outcome.Pending})
		return nil
	case agent.StatusSettled:
		return r.settle(ctx, SettledBody{Reason: outcome.Reason}, nil)
	case agent.StatusFailed:
		return r.settle(ctx, SettledBody{Reason: ReasonError, Error: failureText(outcome.Err)}, outcome.Err)
	default: // agent.StatusAborted
		// outcome.Err is not recorded: the cause explains an abort, and a
		// model error seen at the cancellation is mostly its echo.
		if err := r.abortUnfinishedCalls(ctx); err != nil {
			return err
		}
		body := SettledBody{Reason: ReasonAborted}
		if cause := context.Cause(r.ctx); cause != nil {
			body.Error = cause.Error()
		}
		return r.settle(ctx, body, nil)
	}
}

// abortUnfinishedCalls records an aborted result for every call of the last
// batch still without one, suspended calls included (chapter 5, invariant 3).
func (r *runner) abortUnfinishedCalls(ctx context.Context) error {
	batch := r.session.State().batch
	if batch == nil {
		return nil
	}
	for i, unfinished := range batch.Calls {
		if unfinished.Status == agent.CallDone {
			continue
		}
		call := unfinished.Call
		aborted := agent.AbortedResult()
		msg := ai.Message{
			Role:       ai.RoleTool,
			ToolCallID: call.ID,
			ToolName:   call.Name,
			Content:    aborted.Content,
			IsError:    aborted.IsError,
		}
		fact := agent.Fact{
			Kind:    agent.FactToolResult,
			CallID:  call.ID,
			Name:    call.Name,
			Index:   i,
			Message: msg,
			Detail:  aborted.Detail,
		}
		if _, err := r.commit(ctx, fact); err != nil {
			return err
		}
	}
	return nil
}

func (r *runner) settle(ctx context.Context, body SettledBody, failure error) error {
	if _, err := r.session.appendStep(ctx, r, KindSettled, body); err != nil {
		return err
	}
	r.done(body, failure)
	return nil
}

// done emits the Done that ends the run. A model failure is reported only
// in Done.Err: the turn is settled, so the run did not fail to record it.
func (r *runner) done(body SettledBody, failure error) {
	r.emit(agent.Event{Kind: agent.EventDone, Text: r.session.State().LastAnswer(), Reason: body.Reason, Err: failure})
}

// failureText is how a model error is recorded. It is never empty, since an
// empty error on a StopError message would not be recognized on recovery.
func failureText(err error) string {
	return cmp.Or(err.Error(), "model error")
}

func (r *runner) commit(ctx context.Context, fact agent.Fact) (string, error) {
	kind, body, err := stepOf(fact)
	if err != nil {
		return "", err
	}
	step, err := r.session.appendStep(ctx, r, kind, body)
	return step.ID, err
}

// stepOf returns the kind and body of the step that records fact.
func stepOf(fact agent.Fact) (StepKind, any, error) {
	switch fact.Kind {
	case agent.FactAssistant:
		body := MessageBody{Msg: fact.Message}
		if fact.Err != nil {
			body.Error = failureText(fact.Err)
		}
		return KindMessage, body, nil
	case agent.FactToolResult:
		return KindMessage, MessageBody{
			Msg:       fact.Message,
			Detail:    fact.Detail,
			ToolUsage: fact.Usage,
			Terminate: fact.Terminate,
		}, nil
	case agent.FactToolStarted:
		return KindToolStarted, ToolStartedBody{CallID: fact.CallID, Args: fact.Args}, nil
	case agent.FactSuspend:
		body := SuspendBody{CallID: fact.CallID, Layer: fact.Layer, Args: fact.Args}
		if suspend := fact.Suspend; suspend != nil {
			body.Reason, body.Token, body.Detail = suspend.Reason, suspend.Token, suspend.Detail
		}
		return KindSuspend, body, nil
	default:
		return "", nil, fmt.Errorf("session: unknown fact %d", fact.Kind)
	}
}

// isToolCallable is true only for tools declared to the model and not
// disabled since: the model may not call what it was not shown.
func (r *runner) isToolCallable(name string) bool {
	return r.session.State().Loadout().IsCallable(name)
}

type parentScopeKey struct{}

// parentScope is what a sub-agent opened by Sub inherits from the tool call
// that opened it.
type parentScope struct {
	store          Store
	gates          []agent.NamedGate
	toolMiddleware []agent.ToolMiddleware
}

func (r *runner) toolContext(ctx context.Context) context.Context {
	executor := r.session.config.executor
	ctx = r.session.withState(ctx, r.session.State())
	return context.WithValue(ctx, parentScopeKey{}, &parentScope{
		store:          r.session.store,
		gates:          executor.Gates(),
		toolMiddleware: executor.Wrappers(),
	})
}

// safePoint applies the queued commands that apply at the given point.
func (r *runner) safePoint(ctx context.Context, at point) (effect, error) {
	s := r.session
	s.mu.Lock()
	var ready, waiting []Command
	for _, cmd := range s.queued {
		if ruleOf(cmd).allows(fromApp, at) {
			ready = append(ready, cmd)
		} else {
			waiting = append(waiting, cmd)
		}
	}
	s.queued = waiting
	s.mu.Unlock()
	var total effect
	for _, cmd := range ready {
		eff, err := s.apply(ctx, r, cmd, fromApp, at)
		if errors.Is(err, errNotSuspended) || errors.Is(err, ErrStaleCompaction) {
			continue // overtaken while queued: the call was answered, or another compaction recorded
		}
		if err != nil {
			return total, err
		}
		total.merge(eff)
	}
	return total, nil
}

// PrepareModel implements agent.Hooks: safe point ①, BeforeModel hooks, Loadout,
// request.
func (r *runner) PrepareModel(ctx context.Context, overflow error) (agent.Prepared, error) {
	s := r.session
	if overflow == nil {
		if _, err := r.safePoint(ctx, atModel); err != nil {
			return agent.Prepared{}, err
		}
	}
	compactionID := s.State().compactionID
	for _, hook := range s.config.beforeModelHooks {
		st := s.State()
		cmds := hook(s.withState(ctx, st), ModelPoint{State: st, Overflow: overflow})
		if _, err := s.applyHookCommands(ctx, r, cmds, atModel); err != nil {
			return agent.Prepared{}, err
		}
	}
	if overflow != nil && s.State().compactionID == compactionID {
		return agent.Prepared{}, agent.FailTurn(overflow) // nothing recorded a compaction: no retry
	}
	if err := r.syncLoadout(ctx); err != nil {
		return agent.Prepared{}, err
	}
	return s.prepareModelCall(s.State())
}

// prepareModelCall builds the request for st and the model stream that
// serves it, wrapped in the model middleware.
func (s *Session) prepareModelCall(st State) (agent.Prepared, error) {
	model, ok := s.config.models[st.Model]
	if !ok {
		return agent.Prepared{}, agent.FailTurn(fmt.Errorf("session: unknown model %q", st.Model))
	}
	info := model.Info()
	req := ai.ChatRequest{
		Model:     cmp.Or(info.ID, st.Model),
		Messages:  ai.Normalize(st.Messages, info.Provider),
		Tools:     st.Loadout().Tools,
		Thinking:  st.Thinking,
		MaxTokens: info.MaxOutput,
	}
	wrapped := agent.ChainModel(model.Stream, s.config.modelMiddleware...)
	stream := func(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
		ctx = s.withState(ctx, st)
		ctx = agent.WithStep(ctx, agent.StepInfo{StepID: st.Head})
		return wrapped(ctx, req)
	}
	return agent.Prepared{Request: req, Model: stream}, nil
}

// desiredLoadout is what the model should see now, given what it saw last
// (have; nil before the first model call). Declarations of tools that are
// no longer active stay in place and are listed as disabled, so the tool
// list (the start of the prompt cache) does not change; newly active tools
// are appended.
func (s *Session) desiredLoadout(st State, have *Loadout) Loadout {
	var loadout Loadout
	for _, section := range st.Sections {
		if section.Text != "" {
			loadout.Sections = append(loadout.Sections, section)
		}
	}
	active := map[string]ai.ToolDecl{}
	var order []string
	for _, name := range st.Tools {
		if spec, ok := s.config.executor.Spec(name); ok && spec.Exposure != agent.ExposureHidden {
			active[name] = spec.Decl()
			order = append(order, name)
		}
	}
	declared := map[string]bool{}
	if have != nil {
		for _, had := range have.Tools {
			declared[had.Name] = true
			if decl, ok := active[had.Name]; ok {
				loadout.Tools = append(loadout.Tools, decl)
			} else {
				loadout.Tools = append(loadout.Tools, had)
				loadout.Disabled = append(loadout.Disabled, had.Name)
			}
		}
	}
	for _, name := range order {
		if !declared[name] {
			loadout.Tools = append(loadout.Tools, active[name])
		}
	}
	return loadout
}

// diffLoadout returns the LoadoutBody that turns have into want, and
// whether there is any difference.
func diffLoadout(have, want Loadout) (LoadoutBody, bool) {
	var diff LoadoutBody
	for _, wanted := range want.Sections {
		same := func(had Section) bool { return had.Name == wanted.Name && had.Text == wanted.Text }
		if !slices.ContainsFunc(have.Sections, same) {
			diff.Sections = append(diff.Sections, wanted)
		}
	}
	for _, had := range have.Sections {
		sameName := func(wanted Section) bool { return wanted.Name == had.Name }
		if !slices.ContainsFunc(want.Sections, sameName) {
			diff.Sections = append(diff.Sections, Section{Name: had.Name})
		}
	}
	for _, wanted := range want.Tools {
		same := func(had ai.ToolDecl) bool {
			return had.Name == wanted.Name &&
				had.Description == wanted.Description &&
				string(had.Schema) == string(wanted.Schema)
		}
		isDisabled := slices.Contains(want.Disabled, wanted.Name)
		wasDisabled := slices.Contains(have.Disabled, wanted.Name)
		switch {
		case !slices.ContainsFunc(have.Tools, same):
			diff.Tools = append(diff.Tools, wanted) // only callable tools are added or changed
		case isDisabled && !wasDisabled:
			diff.DisabledTools = append(diff.DisabledTools, wanted.Name)
		case !isDisabled && wasDisabled:
			diff.EnabledTools = append(diff.EnabledTools, wanted.Name)
		}
	}
	hasChanges := len(diff.Sections)+len(diff.Tools)+len(diff.DisabledTools)+len(diff.EnabledTools) > 0
	return diff, hasChanges
}

// syncLoadout records the Loadout before a model call: in full the first
// time, then only differences, appended at the end of the conversation so
// the cached prefix stays valid.
func (r *runner) syncLoadout(ctx context.Context) error {
	s := r.session
	st := s.State()
	want := s.desiredLoadout(st, st.loadout)
	if st.loadout == nil {
		full := LoadoutBody{Full: true, Sections: want.Sections, Tools: want.Tools}
		_, err := s.appendStep(ctx, r, KindLoadout, full)
		return err
	}
	diff, hasChanges := diffLoadout(*st.loadout, want)
	if !hasChanges {
		return nil
	}
	_, err := s.appendStep(ctx, r, KindLoadout, diff)
	return err
}

// AfterIteration implements agent.Hooks: AfterIteration hooks, then safe
// point ② unless an End settled the turn (chapter 4.6).
func (r *runner) AfterIteration(ctx context.Context, iteration agent.Iteration) (agent.Control, error) {
	s := r.session
	var total effect
	for _, hook := range s.config.afterIterationHooks {
		cmds := hook(s.withState(ctx, s.State()), iteration)
		eff, err := r.applyIterationCommands(ctx, cmds, iteration)
		if err != nil {
			return agent.Control{}, err
		}
		total.merge(eff)
	}
	if r.endedBy != nil {
		return agent.Control{End: true, Reason: r.endedBy.Reason}, nil
	}
	eff, err := r.safePoint(ctx, atIteration)
	if err != nil {
		return agent.Control{}, err
	}
	total.merge(eff)
	ctrl := agent.Control{Continue: total.shouldContinue || total.hasWrittenInput}
	if batch := s.State().batch; batch != nil && hasRunnableCalls(batch) {
		ctrl.Batch = batch
	}
	return ctrl, nil
}

// applyIterationCommands applies the commands of an AfterIteration hook in
// order. The first End writes Settled at once, before the commands and
// hooks after it, so a crash in them cannot lose it (chapter 6.1). With
// calls waiting for Resume the turn suspends instead, so End does nothing.
func (r *runner) applyIterationCommands(ctx context.Context, cmds []Command, it agent.Iteration) (effect, error) {
	var total effect
	for _, cmd := range cmds {
		eff, err := r.session.apply(ctx, r, cmd, fromHook, atIteration)
		if err != nil {
			return total, err
		}
		isFirstEnd := eff.shouldEnd && r.endedBy == nil
		isSuspending := len(it.Pending) > 0
		if isFirstEnd && !isSuspending {
			body := SettledBody{Reason: cmp.Or(eff.endReason, agent.ReasonEnd)}
			if _, err := r.session.appendStep(ctx, r, KindSettled, body); err != nil {
				return total, err
			}
			r.endedBy = &body
		}
		total.merge(eff)
	}
	return total, nil
}

// BeforeSettle implements agent.Hooks: safe point ③, then BeforeSettle hooks.
func (r *runner) BeforeSettle(ctx context.Context) (agent.Control, error) {
	s := r.session
	total, err := r.safePoint(ctx, atSettle)
	if err != nil {
		return agent.Control{}, err
	}
	if total.hasWrittenInput {
		return agent.Control{Continue: true}, nil
	}
	for _, hook := range s.config.beforeSettleHooks {
		st := s.State()
		eff, err := s.applyHookCommands(ctx, r, hook(s.withState(ctx, st), st), atSettle)
		if err != nil {
			return agent.Control{}, err
		}
		total.merge(eff)
	}
	return agent.Control{
		Continue: total.shouldContinue || total.hasWrittenInput,
		End:      total.shouldEnd,
		Reason:   total.endReason,
	}, nil
}
