package agent

import (
	"context"
	"encoding/json"
	"strconv"
	"sync"

	"github.com/xlanstar/harness/ai"
)

// StepInfo identifies the current step and call. StepID and CallID are
// stable across recovery and serve as idempotency keys.
//
// Purpose names a model call an extension makes on its own behalf (such as
// a compaction summary), so that middleware, observers and idempotency keys
// can tell it from the agent's call that follows the same step. It is empty
// for the agent's own model and tool calls; the kernel sets it only to the
// purpose an extension gives session.AuxModel.
//
// Index is the call's 0-based position among the tool calls of its
// assistant message, which tells calls apart where call IDs repeat. It is
// meaningful only when CallID is set: 0 is also a valid position, so a
// model call cannot be told apart by it. A nested call (ExecuteTool) is in
// no batch: it keeps the StepID and Index of its ctx, those of the call it
// runs in.
type StepInfo struct {
	StepID  string // model call: the step it follows; tool call: its ToolStarted step
	CallID  string // tool call ID (empty during model calls)
	Index   int
	Purpose string
}

// callValuesKey keys the values a model or tool call reads from its ctx,
// kept together so that starting a call adds one layer to ctx, not one per
// value.
type callValuesKey struct{}

// callValues is never modified once stored: each setter stores a changed
// copy, so every field follows its innermost setter and parallel calls can
// share the parent ctx.
type callValues struct {
	step   StepInfo
	resume *resumePayload
	scope  *callScope
	emit   func(Event)
}

func callValuesFrom(ctx context.Context) callValues {
	v, _ := ctx.Value(callValuesKey{}).(callValues)
	return v
}

func withCallValues(ctx context.Context, v callValues) context.Context {
	return context.WithValue(ctx, callValuesKey{}, v)
}

// WithStep returns ctx carrying info for StepFrom.
func WithStep(ctx context.Context, info StepInfo) context.Context {
	v := callValuesFrom(ctx)
	v.step = info
	return withCallValues(ctx, v)
}

// StepFrom returns the step info of ctx; zero outside a model or tool call.
func StepFrom(ctx context.Context) StepInfo {
	return callValuesFrom(ctx).step
}

type resumePayload struct{ payload json.RawMessage }

// withResume sets the Resume payload the layer sees; nil hides an outer one.
func withResume(ctx context.Context, resume *resumePayload) context.Context {
	v := callValuesFrom(ctx)
	if resume == nil && v.resume == nil {
		return ctx
	}
	v.resume = resume
	return withCallValues(ctx, v)
}

// ResumeFrom returns the payload of the Resume that re-entered the layer
// that suspended. Only that layer sees it.
func ResumeFrom(ctx context.Context) (json.RawMessage, bool) {
	resume := callValuesFrom(ctx).resume
	if resume == nil {
		return nil, false
	}
	return resume.payload, true
}

// WithEmitter returns ctx whose Progress and nested calls emit to fn.
func WithEmitter(ctx context.Context, fn func(Event)) context.Context {
	v := callValuesFrom(ctx)
	v.emit = fn
	return withCallValues(ctx, v)
}

func emitterFrom(ctx context.Context) func(Event) {
	fn := callValuesFrom(ctx).emit
	if fn == nil {
		return func(Event) {
			// Outside a call nobody listens; callers need no nil check.
		}
	}
	return fn
}

// Progress reports partial output of a running tool (an EventToolUpdate event).
// partial is a snapshot of the output so far that replaces the previous
// one, not a delta: events may be lost, and a live view only needs to show
// the latest. Tools with long output send a window of the tail.
func Progress(ctx context.Context, partial Result) {
	scope := scopeFrom(ctx)
	if scope == nil {
		return
	}
	emitterFrom(ctx)(Event{
		Kind:         EventToolUpdate,
		Tool:         scope.name,
		CallID:       scope.callID,
		ParentCallID: scope.parentCallID,
		Result:       &partial,
	})
}

// callScope is the state a running tool call shares with its nested calls.
type callScope struct {
	exec         *Executor
	name         string
	callID       string
	parentCallID string
	mu           sync.Mutex
	usage        ai.Usage // of finished nested calls
	seq          int
	// children is held by the nested calls that run: shared by those that
	// may run in parallel, alone by others, as in a batch (design doc
	// chapter 8). limit bounds the shared ones; it belongs to this call, so
	// the slot the call itself holds never blocks its children.
	children    sync.RWMutex
	maxParallel int
	limit       limiter
}

func newCallScope(e *Executor, name, callID, parentCallID string, maxParallel int) *callScope {
	return &callScope{
		exec: e, name: name, callID: callID, parentCallID: parentCallID,
		maxParallel: maxParallel, limit: newLimiter(maxParallel),
	}
}

func (s *callScope) addUsage(u ai.Usage) {
	s.mu.Lock()
	s.usage = s.usage.Add(u)
	s.mu.Unlock()
}

// admit waits until a nested call may run under the rules of children and
// returns what ends its turn; false means ctx was cancelled.
func (s *callScope) admit(ctx context.Context, canRunInParallel bool) (release func(), ok bool) {
	if !canRunInParallel {
		s.children.Lock()
		return s.children.Unlock, true
	}
	s.children.RLock()
	if !s.limit.acquire(ctx) {
		s.children.RUnlock()
		return nil, false
	}
	return func() {
		s.limit.release()
		s.children.RUnlock()
	}, true
}

func (s *callScope) nextID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	return s.callID + "/" + strconv.Itoa(s.seq)
}

func scopeFrom(ctx context.Context) *callScope {
	return callValuesFrom(ctx).scope
}

// CallableTools returns the specs of the tools ExecuteTool can call from
// inside the current tool call: every registered tool that is not
// ExposureHidden, in registration order. The fallback (ExecutorOptions) has
// no name of its own, so it is not listed, though ExecuteTool reaches it for
// any other name. It returns nil outside a tool call.
func CallableTools(ctx context.Context) []ToolSpec {
	scope := scopeFrom(ctx)
	if scope == nil {
		return nil
	}
	var out []ToolSpec
	for _, spec := range scope.exec.Specs() {
		if spec.Exposure != ExposureHidden {
			out = append(out, spec)
		}
	}
	return out
}

// ExecuteTool calls another tool from inside a tool. It goes through the
// same validation, gates and WrapTool, is not recorded in the transcript,
// and its usage is added to the calling tool's Result.Usage. Nested calls
// cannot suspend: a Suspend becomes an error result.
//
// ExecuteTool may be called concurrently, with the rules of a batch: the
// gates of nested calls run one at a time; among the nested calls of the
// same tool, those that may run in parallel (ReadOnly or ToolSpec.Parallel)
// share up to the session's limit of parallel tools, and the others run
// alone. Gates must not call ExecuteTool: nested gates run under a lock.
func ExecuteTool(ctx context.Context, name string, args json.RawMessage) Result {
	scope := scopeFrom(ctx)
	if scope == nil {
		return ErrorResult("ExecuteTool called outside a tool call")
	}
	return scope.exec.runNested(ctx, scope, name, args)
}
