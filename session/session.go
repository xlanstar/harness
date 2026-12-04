package session

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"
	"sync"
	"time"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
)

var (
	// ErrRunning is returned by Run when the session is already running.
	ErrRunning = errors.New("session: already running")
	// ErrNotRunning is returned by Do for an Abort while no Run is in
	// progress: there is nothing to abort.
	ErrNotRunning = errors.New("session: not running")
	// ErrNotAllowed is returned for a command used where it is not allowed.
	ErrNotAllowed = errors.New("session: command not allowed here")
	// ErrPending is returned by Compact while calls wait for Resume or to
	// re-run after it, and by an idle Do(Send) while calls wait for Resume
	// (calls already resumed do not block it): the message would only sit
	// on the Path until they are answered.
	ErrPending = errors.New("session: tool calls are waiting for Resume")
	// ErrStaleCompaction is returned by Compact when another compaction was
	// recorded after the one it builds on (Compact.Base).
	ErrStaleCompaction = errors.New("session: Compact: a newer compaction was recorded")
)

// StoreError wraps a failed Store operation. After it, the session's run
// stops without recording anything else; recover by opening again.
type StoreError struct{ Err error }

func (e *StoreError) Error() string { return "session: store: " + e.Err.Error() }
func (e *StoreError) Unwrap() error { return e.Err }

// Session is a cheap value rebuilt from the Path by every Open. Do and
// State are safe for concurrent use; only one Run may be in progress.
type Session struct {
	store  Store
	config *config

	idleMu sync.Mutex // serializes idle Do with the start and end of Run

	mu          sync.Mutex // guards the fields below
	projector   *projector
	cachedState *State
	activeRun   *runner   // nil while idle
	queued      []Command // Do commands waiting for a safe point of activeRun
	nextCause   Cause     // Cause of the next Run
}

// Open installs the extensions and projects the Path ending at head; Latest
// is the last step written. A failed read is a *StoreError.
func Open(ctx context.Context, store Store, head string, exts ...Extension) (*Session, error) {
	cfg, err := buildConfig(exts)
	if err != nil {
		return nil, err
	}
	path, err := store.Path(ctx, head)
	if err != nil {
		return nil, &StoreError{Err: err}
	}
	return &Session{
		store:     store,
		config:    cfg,
		projector: projectPath(path, cfg.defaults),
		nextCause: CauseRecover,
	}, nil
}

// State returns the current state. Treat it as read-only.
func (s *Session) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cachedState == nil {
		st := s.projector.state()
		s.cachedState = &st
	}
	return *s.cachedState
}

type stateKey struct{}

// stateValue is what hooks, middleware, gates and tools read from their
// context.
type stateValue struct {
	state           State
	modelInfo       ai.ModelInfo
	hasModel        bool
	modelMiddleware []agent.ModelMiddleware // for AuxModel
}

func (s *Session) withState(ctx context.Context, st State) context.Context {
	v := stateValue{state: st, modelMiddleware: s.config.modelMiddleware}
	if model, ok := s.config.models[st.Model]; ok {
		v.modelInfo, v.hasModel = model.Info(), true
	}
	return context.WithValue(ctx, stateKey{}, v)
}

// StateFrom returns the state as of the hook, gate, middleware or tool
// currently running. It is read-only.
func StateFrom(ctx context.Context) State {
	v, _ := ctx.Value(stateKey{}).(stateValue)
	return v.state
}

// ModelInfoFrom returns the info of the effective model (State.Model) as of
// the hook, gate, middleware or tool currently running; in a call of an
// AuxModel, that of the model called. It reports false outside a session.
func ModelInfoFrom(ctx context.Context) (ai.ModelInfo, bool) {
	v, _ := ctx.Value(stateKey{}).(stateValue)
	return v.modelInfo, v.hasModel
}

// ModelInfo returns the info of the effective model (State().Model), as
// ModelInfoFrom does for code running inside the session.
func (s *Session) ModelInfo() (ai.ModelInfo, bool) {
	model, ok := s.config.models[s.State().Model]
	if !ok {
		return ai.ModelInfo{}, false
	}
	return model.Info(), true
}

// Context returns ctx carrying the current State, the effective model's
// info and the model middleware, as the contexts of hooks do, so that
// StateFrom, ModelInfoFrom and AuxModel work in code the application runs
// on the session's behalf while idle (for example a manual compaction).
// The State is a snapshot: a later Do or Run does not update it.
// Used during a Run, its AuxModel calls run alongside the agent's, so the
// model middleware must be safe for concurrent calls.
func (s *Session) Context(ctx context.Context) context.Context {
	return s.withState(ctx, s.State())
}

var errEmptyPurpose = errors.New("session: AuxModel: empty purpose")

// AuxModel returns m with its calls going through the WrapModel chain of
// the session in ctx, in the order the agent's calls do, so that masking,
// budgets and observers apply to model calls an extension makes on the
// session's behalf (such as a compaction summary). ctx is that of a hook,
// gate, middleware or tool, or Session.Context.
//
// The context of each call carries the State of ctx (StateFrom), m's info
// (ModelInfoFrom) and agent.StepInfo{StepID, Purpose: purpose}, where
// StepID is agent.StepFrom(ctx).StepID, or State.Head when that is empty.
// Middleware tells these calls from the agent's by a non-empty Purpose.
// The calls can run at the same time as each other and the agent's (from
// parallel tools, or from Session.Context during a Run), so the middleware
// must be safe for concurrent calls. Concurrent calls with one purpose
// that follow the same step carry the same StepInfo, so whatever keys
// calls by it (such as llmproxy's idempotency key) cannot tell them apart:
// give them distinct purposes, or keys of their own (llmproxy.Models.Key).
//
// Outside a session AuxModel returns m. An empty purpose is a caller bug:
// every call of the returned model fails, inside a session or not.
func AuxModel(ctx context.Context, purpose string, m ai.ChatModel) ai.ChatModel {
	if purpose == "" {
		failed := func(context.Context, ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
			return ai.ErrorStream(errEmptyPurpose)
		}
		return auxModel{model: m, stream: failed}
	}
	v, ok := ctx.Value(stateKey{}).(stateValue)
	if !ok {
		return m
	}
	v.modelInfo, v.hasModel = m.Info(), true
	step := agent.StepInfo{StepID: cmp.Or(agent.StepFrom(ctx).StepID, v.state.Head), Purpose: purpose}
	wrapped := agent.ChainModel(m.Stream, v.modelMiddleware...)
	stream := func(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
		ctx = context.WithValue(ctx, stateKey{}, v)
		return wrapped(agent.WithStep(ctx, step), req)
	}
	return auxModel{model: m, stream: stream}
}

// auxModel is a model returned by AuxModel.
type auxModel struct {
	model  ai.ChatModel
	stream agent.ModelFunc
}

func (a auxModel) Info() ai.ModelInfo { return a.model.Info() }

func (a auxModel) Stream(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	return a.stream(ctx, req)
}

// Do applies a command. It may be called from any goroutine. While idle it
// is applied at once; during a Run it is queued and applied at the next
// suitable safe point (Abort takes effect immediately; while idle it
// returns ErrNotRunning). An idle Send returns ErrPending while calls wait
// for Resume.
func (s *Session) Do(ctx context.Context, cmd Command) error {
	if err := s.validate(cmd, fromApp, anywhere); err != nil {
		return err
	}
	if s.enqueueIfRunning(cmd) {
		return nil
	}
	s.idleMu.Lock()
	defer s.idleMu.Unlock()
	// A Run may have started while waiting for idleMu.
	if s.enqueueIfRunning(cmd) {
		return nil
	}
	if send, ok := cmd.(Send); ok && s.isSendBlockedByResume(send) {
		return ErrPending
	}
	_, err := s.apply(ctx, nil, cmd, fromApp, atIdle)
	return err
}

// isSendBlockedByResume reports whether an idle Send must wait for calls
// to be resumed. A Send already written stays a no-op, so recovery can
// re-apply it.
func (s *Session) isSendBlockedByResume(send Send) bool {
	st := s.State()
	if st.Sent(send.ID) {
		return false
	}
	isWaiting := func(pending PendingCall) bool { return !pending.Resumed }
	return slices.ContainsFunc(st.Pending, isWaiting)
}

// enqueueIfRunning hands cmd to the Run in progress, if any. Abort is not
// queued: it cancels the Run at once.
func (s *Session) enqueueIfRunning(cmd Command) bool {
	s.mu.Lock()
	r := s.activeRun
	if r == nil {
		s.mu.Unlock()
		return false
	}
	if abort, ok := cmd.(Abort); ok {
		s.mu.Unlock()
		r.abort(abort.Reason)
		return true
	}
	s.queued = append(s.queued, cmd)
	s.mu.Unlock()
	return true
}

// errNotSuspended marks a Resume that came too late: the call was already
// answered. A queued one is dropped; Do has already returned nil for it.
var errNotSuspended = errors.New("session: Resume: no suspended call")

// validate checks what does not depend on the state: that cmd may come
// from `from` at one of the points in `at`, and its fields.
func (s *Session) validate(cmd Command, from origin, at point) error {
	if !ruleOf(cmd).allows(from, at) {
		return fmt.Errorf("%w: %T", ErrNotAllowed, cmd)
	}
	switch c := cmd.(type) {
	case Send:
		if c.Msg.Role != "" && c.Msg.Role != ai.RoleUser {
			return fmt.Errorf("session: Send: message role must be user, got %q", c.Msg.Role)
		}
		if !c.Mode.isKnown() {
			return fmt.Errorf("session: Send: unknown mode %d", c.Mode)
		}
	case Resume:
		if c.CallID == "" {
			return errors.New("session: Resume: empty CallID")
		}
	case SetModel:
		if _, ok := s.config.models[c.Ref]; c.Ref != "" && !ok {
			return fmt.Errorf("session: SetModel: unknown model %q", c.Ref)
		}
		// Recorded, an effort the models reject would fail every later call.
		if err := (ai.ChatRequest{Thinking: c.Thinking}).Validate(); err != nil {
			return fmt.Errorf("session: SetModel: %w", err)
		}
	case SetSection:
		if c.Name == "" {
			return errors.New("session: SetSection: empty name")
		}
	case SetTools:
		for _, name := range slices.Concat(c.Enable, c.Disable) {
			spec, ok := s.config.executor.Spec(name)
			if !ok || spec.Exposure == agent.Hidden {
				return fmt.Errorf("session: SetTools: unknown tool %q", name)
			}
		}
	case EditContext:
		if c.Target == "" {
			return errors.New("session: EditContext: empty target")
		}
	case AppendCustom:
		if c.Type == "" {
			return errors.New("session: AppendCustom: empty type")
		}
	case Compact:
		if c.Summary == "" {
			return errors.New("session: Compact: empty summary")
		}
	case Abort, Continue, End:
		// No fields to check.
	}
	return nil
}

// effect is what applying commands asks of the loop.
type effect struct {
	wroteInput     bool // a user message was written
	shouldContinue bool // Continue: call the model again
	shouldEnd      bool // End: end the turn with endReason
	endReason      string
}

func (e *effect) merge(other effect) {
	e.wroteInput = e.wroteInput || other.wroteInput
	e.shouldContinue = e.shouldContinue || other.shouldContinue
	if other.shouldEnd {
		e.shouldEnd, e.endReason = true, other.endReason
	}
}

// apply applies one command. r is nil when idle.
func (s *Session) apply(ctx context.Context, r *runner, cmd Command, from origin, at point) (effect, error) {
	if err := s.validate(cmd, from, at); err != nil {
		return effect{}, err
	}
	switch c := cmd.(type) {
	case Send:
		return s.send(ctx, r, c, from)
	case Abort:
		switch {
		case r != nil:
			r.abort(c.Reason)
		case from == fromApp:
			return effect{}, ErrNotRunning
		}
	case Resume:
		isWaiting := func(pending PendingCall) bool { return pending.CallID == c.CallID && !pending.Resumed }
		if !slices.ContainsFunc(s.State().Pending, isWaiting) {
			return effect{}, fmt.Errorf("%w %q", errNotSuspended, c.CallID)
		}
		eff, err := s.writeStep(ctx, r, KindResume, ResumeBody{CallID: c.CallID, Payload: c.Payload})
		if err == nil && r == nil {
			s.setNextCause(CauseResume)
		}
		return eff, err
	case SetModel:
		if c.Ref != "" || c.Thinking != "" {
			return s.writeStep(ctx, r, KindConfig, ConfigBody{Model: c.Ref, Thinking: c.Thinking})
		}
	case SetSection:
		return s.writeStep(ctx, r, KindConfig, ConfigBody{Section: &Section{Name: c.Name, Text: c.Text}})
	case SetTools:
		if len(c.Enable) > 0 || len(c.Disable) > 0 {
			return s.writeStep(ctx, r, KindConfig, ConfigBody{Enable: c.Enable, Disable: c.Disable})
		}
	case Compact:
		return effect{}, s.compact(ctx, r, c)
	case EditContext:
		body := ContextEditBody{Target: c.Target, Omit: c.Omit, Replace: c.Replace}
		return s.writeStep(ctx, r, KindContextEdit, body)
	case AppendCustom:
		kind := KindCustom
		if len(c.Content) > 0 {
			kind = KindCustomMessage
		}
		return s.writeStep(ctx, r, kind, CustomBody{Type: c.Type, Data: c.Data, Content: c.Content, Usage: c.Usage})
	case Continue:
		return effect{shouldContinue: true}, nil
	case End:
		return effect{shouldEnd: true, endReason: c.Reason}, nil
	default:
		return effect{}, fmt.Errorf("session: unknown command %T", cmd)
	}
	return effect{}, nil
}

// applyHookCommands applies commands returned by hooks at the given point,
// stopping at the first error: a hook returning an invalid command is an
// extension bug.
func (s *Session) applyHookCommands(ctx context.Context, r *runner, cmds []Command, at point) (effect, error) {
	var total effect
	for _, cmd := range cmds {
		eff, err := s.apply(ctx, r, cmd, fromHook, at)
		if err != nil {
			return total, err
		}
		total.merge(eff)
	}
	return total, nil
}

// writeStep appends a step for a command that has no other effect.
func (s *Session) writeStep(ctx context.Context, r *runner, kind StepKind, body any) (effect, error) {
	_, err := s.appendStep(ctx, r, kind, body)
	return effect{}, err
}

func (s *Session) setNextCause(cause Cause) {
	s.mu.Lock()
	s.nextCause = cause
	s.mu.Unlock()
}

func (s *Session) send(ctx context.Context, r *runner, send Send, from origin) (effect, error) {
	if send.ID != "" && s.State().sendIDs[send.ID] {
		return effect{}, nil // already written
	}
	var hooks []InputFunc
	if from == fromApp {
		hooks = s.config.inputHooks // a Send returned by a hook skips OnInput
	}
	msg, isHandled, attached := s.runInputHooks(ctx, send, hooks)
	// All or nothing: an invalid command keeps the message from being written.
	for _, cmd := range attached {
		if err := s.validate(cmd, fromHook, atInput); err != nil {
			return effect{}, err
		}
	}
	var total effect
	if !isHandled {
		if _, err := s.appendStep(ctx, r, KindMessage, MessageBody{Msg: msg, SendID: send.ID}); err != nil {
			return effect{}, err
		}
		total.wroteInput = true
		if r == nil {
			s.setNextCause(CauseInput)
		}
	}
	eff, err := s.applyHookCommands(ctx, r, attached, atInput)
	total.merge(eff)
	return total, err
}

// runInputHooks runs OnInput hooks on send: the message to write, whether a
// hook handled it, and the commands the hooks attached.
func (s *Session) runInputHooks(
	ctx context.Context,
	send Send,
	hooks []InputFunc,
) (msg ai.Message, isHandled bool, attached []Command) {
	msg = send.Msg
	msg.Role = ai.RoleUser
	for _, hook := range hooks {
		action := hook(s.withState(ctx, s.State()), Input{ID: send.ID, Msg: msg, Mode: send.Mode})
		attached = append(attached, action.Commands...)
		if action.Msg != nil {
			msg = *action.Msg
			msg.Role = ai.RoleUser
		}
		if action.Handled {
			return msg, true, attached
		}
	}
	return msg, false, attached
}

// appendStep writes a step after the current head. Writes always use a
// non-cancelled context: what happened, including an abort, is recorded.
func (s *Session) appendStep(ctx context.Context, r *runner, kind StepKind, body any) (Step, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return Step{}, fmt.Errorf("session: encode %s: %w", kind, err)
	}
	s.mu.Lock()
	parentID := s.projector.head
	s.mu.Unlock()
	step := Step{
		ID:       stepID(parentID, kind, encoded),
		ParentID: parentID,
		Kind:     kind,
		Body:     encoded,
		Time:     time.Now().UTC(),
	}
	if err := s.store.Append(context.WithoutCancel(ctx), step); err != nil {
		return Step{}, &StoreError{Err: err}
	}
	s.mu.Lock()
	s.projector.apply(step)
	s.cachedState = nil
	s.mu.Unlock()
	if r != nil {
		appended := agent.Event{Kind: agent.StepAppended, StepID: step.ID, StepKind: string(kind)}
		if message, ok := body.(MessageBody); ok {
			appended.Role = message.Msg.Role
		}
		r.emit(appended)
	}
	return step, nil
}
