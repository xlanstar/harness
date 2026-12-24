package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/xlanstar/harness/ai"
)

// Executor runs tool calls: validation → gates (in order) → ToolStarted →
// WrapTool → Tool, and records results in the original order.
type Executor struct {
	tools        map[string]Tool
	specs        map[string]ToolSpec
	order        []string
	gates        []NamedGate
	wraps        []ToolMiddleware
	fallback     ToolFunc
	fallbackSpec ToolSpec
	validator    ArgsValidator
	callTool     ToolFunc // the tools behind wraps
	// nestedGates runs the gates of concurrent nested calls one at a time,
	// so approvals never pop up together (design doc chapter 8).
	nestedGates sync.Mutex
	// schemas holds the decoded schemas of the tools called so far, by
	// name. They are decoded on first use: most tools are never called
	// before the Executor (built on every Open) is dropped.
	schemasMu sync.Mutex
	schemas   map[string]*argsSchema
}

// ExecutorOptions are the optional parts of an Executor; the zero value
// keeps NewExecutor's behaviour.
type ExecutorOptions struct {
	// Fallback runs the calls to names no tool is registered under, batch
	// and nested (ExecuteTool) alike. They go through validation, the
	// gates, ToolStarted, WrapTool and events like any call; Call.Name is
	// the called name. Nil disables it: those calls get the "unknown tool"
	// error result, and FallbackSpec is ignored.
	//
	// A registered tool the call may not reach (not active, ExposureDeferred
	// not enabled, ExposureHidden for a nested call) still gets the
	// "unknown tool" result: the fallback must not run what Active and
	// Exposure withhold.
	Fallback ToolFunc
	// FallbackSpec is Call.Spec of the calls Fallback runs, with Name set to
	// the called name. Its Schema validates their arguments (empty accepts
	// any JSON); its Annotations, Replay and Parallel are their policy,
	// Replay included when a started call is recovered. Its Name and
	// Exposure are ignored: the fallback is never declared to the model, and
	// CallableTools does not list it.
	FallbackSpec ToolSpec
	// Validator replaces the built-in validator (ValidateArgs against
	// ToolSpec.Schema) for every call, before the gates and again after a
	// gate rewrites the arguments. Nil keeps the built-in one.
	Validator ArgsValidator
}

// ArgsValidator checks the arguments of a tool call before it runs. An error
// becomes the call's "invalid arguments" error result, and the call does not
// run.
//
// Validate receives the spec the call runs with (FallbackSpec under the
// called name for a fallback call) and the arguments as sent; empty args
// count as {}. It is called concurrently, by parallel nested calls, so it
// must be safe for concurrent use. Like a gate, it must not panic: a panic
// becomes an error.
type ArgsValidator interface {
	Validate(spec ToolSpec, args json.RawMessage) error
}

// NewExecutor is NewExecutorWith with no options.
func NewExecutor(tools []Tool, gates []NamedGate, wraps []ToolMiddleware) (*Executor, error) {
	return NewExecutorWith(tools, gates, wraps, ExecutorOptions{})
}

// NewExecutorWith fails if a tool name is empty or repeated, or a gate name
// is repeated or LayerTool: gate names identify the layer a call suspended
// in.
func NewExecutorWith(
	tools []Tool,
	gates []NamedGate,
	wraps []ToolMiddleware,
	opts ExecutorOptions,
) (*Executor, error) {
	e := &Executor{
		tools:     map[string]Tool{},
		specs:     map[string]ToolSpec{},
		schemas:   map[string]*argsSchema{},
		gates:     append([]NamedGate(nil), gates...),
		wraps:     append([]ToolMiddleware(nil), wraps...),
		fallback:  opts.Fallback,
		validator: opts.Validator,
	}
	if e.fallback != nil {
		e.fallbackSpec = opts.FallbackSpec
	}
	for _, t := range tools {
		spec := t.Spec()
		if spec.Name == "" {
			return nil, errors.New("agent: tool with empty name")
		}
		if _, dup := e.tools[spec.Name]; dup {
			return nil, fmt.Errorf("agent: duplicate tool %q", spec.Name)
		}
		e.tools[spec.Name] = t
		e.specs[spec.Name] = spec
		e.order = append(e.order, spec.Name)
	}
	seen := map[string]bool{LayerTool: true}
	for _, g := range gates {
		if seen[g.Name] {
			return nil, fmt.Errorf("agent: duplicate gate name %q", g.Name)
		}
		seen[g.Name] = true
	}
	e.callTool = ChainTool(func(ctx context.Context, call Call) Result {
		if t, ok := e.tools[call.Name]; ok {
			return t.Call(ctx, call.Args)
		}
		if e.fallback != nil {
			return e.fallback(ctx, call)
		}
		return unknownToolResult(call.Name)
	}, e.wraps...)
	return e, nil
}

// Spec returns the spec of a registered tool.
func (e *Executor) Spec(name string) (ToolSpec, bool) {
	s, ok := e.specs[name]
	return s, ok
}

// Specs returns all tool specs in registration order.
func (e *Executor) Specs() []ToolSpec {
	out := make([]ToolSpec, 0, len(e.order))
	for _, name := range e.order {
		out = append(out, e.specs[name])
	}
	return out
}

// Gates returns a copy of the gates in registration order.
func (e *Executor) Gates() []NamedGate { return append([]NamedGate(nil), e.gates...) }

// Wrappers returns a copy of the tool middleware in registration order.
func (e *Executor) Wrappers() []ToolMiddleware { return append([]ToolMiddleware(nil), e.wraps...) }

// CallStatus is the recorded progress of one call of a batch.
type CallStatus int

// Call statuses, in the order a call goes through them.
const (
	CallNew       CallStatus = iota // nothing recorded yet
	CallStarted                     // ToolStarted recorded, no result
	CallSuspended                   // Suspend recorded, no Resume
	CallResumed                     // Resume recorded, not started again
	CallDone                        // result recorded
)

// BatchCall is one call of a batch with its recorded progress.
type BatchCall struct {
	Call      ai.ToolCall
	Status    CallStatus
	Args      json.RawMessage // effective arguments recorded with ToolStarted / Suspend
	Layer     string          // layer of the latest suspension
	Payload   json.RawMessage // payload of the latest Resume
	Resumed   bool            // the latest suspension was resumed
	StartedID string          // latest ToolStarted step
	Result    *ToolResult     // set when CallDone
}

// Batch is the set of tool calls of one assistant message.
type Batch struct {
	Assistant   ai.Message
	AssistantID string
	// Calls holds every tool call of Assistant in its order, finished ones
	// included: a call's position here is its Index (StepInfo, Fact).
	Calls []BatchCall
}

// NewBatch returns a batch of fresh calls for an assistant message.
func NewBatch(msg ai.Message, id string) *Batch {
	b := &Batch{Assistant: msg, AssistantID: id}
	for _, c := range msg.ToolCalls() {
		b.Calls = append(b.Calls, BatchCall{Call: c})
	}
	return b
}

// ToolResult is a tool result as recorded on the Path.
type ToolResult struct {
	StepID, CallID, Name string
	Args                 json.RawMessage
	Result               Result
}

// Text concatenates the text parts of the result.
func (r ToolResult) Text() string { return r.Result.Text() }

// Iteration is one model call and the tool calls it produced.
type Iteration struct {
	Assistant   ai.Message
	AssistantID string
	Results     []ToolResult // in the original order
	Pending     []string     // calls still suspended
}

// HasCalled reports whether the model called the named tool.
func (it Iteration) HasCalled(name string) bool {
	return slices.ContainsFunc(it.Assistant.ToolCalls(), func(c ai.ToolCall) bool { return c.Name == name })
}

// IsTerminated reports whether there are results and all of them terminate.
func (it Iteration) IsTerminated() bool {
	return len(it.Results) > 0 &&
		!slices.ContainsFunc(it.Results, func(r ToolResult) bool { return !r.Result.Terminate })
}

// FactKind identifies a fact to record.
type FactKind int

// Fact kinds.
const (
	FactAssistant FactKind = iota + 1
	FactToolStarted
	FactToolResult
	FactSuspend
)

// Fact is something the loop needs recorded before it advances.
//
// Index is the call's 0-based position among the tool calls of the
// assistant message, as in StepInfo, so that a Commit can tell apart calls
// whose IDs repeat. It is set for ToolStarted, tool result and Suspend; 0
// is also a valid position, so it means nothing for FactAssistant. session
// does not record it, so its Step bodies, and with them the Step IDs, stay
// as they were.
type Fact struct {
	Kind      FactKind
	Message   ai.Message // assistant message or tool result
	Err       error      // assistant message cut short by this model error (StopError)
	CallID    string
	Name      string
	Index     int
	Args      json.RawMessage // ToolStarted, Suspend
	Layer     string          // Suspend
	Suspend   *Suspend        // Suspend
	Detail    json.RawMessage // tool result
	Usage     *ai.Usage       // tool result
	Terminate bool            // tool result
}

// CommitFunc records a fact and returns the ID of the step written.
type CommitFunc func(ctx context.Context, f Fact) (string, error)

// BatchEnv is what RunBatch needs from its caller.
type BatchEnv struct {
	Commit    CommitFunc
	Emit      func(Event)       // must be safe for concurrent use
	Active    func(string) bool // registered tools the model may call; nil = all non-hidden
	Iteration int
	// MaxParallel limits the calls running at once, separately for the batch
	// and for the nested calls of each call; 0 = unlimited. A call waiting
	// for a slot has no ToolStarted yet, so after a crash it has not
	// started. To record calls as started before they wait, leave it 0 and
	// wait in a ToolMiddleware (design doc 9.2); either way ctx is checked
	// before each ToolStarted (RunBatch).
	MaxParallel int
}

// AbortedResult is recorded for calls that did not finish because the run
// was cancelled. IsAborted reports true for it.
func AbortedResult() Result {
	return Result{
		Content: Text("aborted: the tool call was cancelled"),
		IsError: true,
		Detail:  json.RawMessage(abortedDetail),
	}
}

// AmbiguousResult is recorded for calls that started but whose outcome is
// unknown and cannot be replayed. IsAmbiguous reports true for it.
func AmbiguousResult() Result {
	return ambiguousResult("interrupted: the tool call started but its outcome is unknown; it was not run again")
}

// slot is the working state of one call while its batch runs.
type slot struct {
	bc      BatchCall
	index   int // in the batch
	spec    ToolSpec
	args    json.RawMessage
	decided *Result        // decided without running the tool
	output  *Result        // returned by the tool
	resume  *resumePayload // for the tool layer; nil = none
	isReady bool
	// hasStarted: ToolStarted is already on the Path (a ReplaySafe call
	// recovered), so it is not recorded again.
	hasStarted  bool
	startedID   string
	isSuspended bool
}

// newSlots prefers the arguments recorded with ToolStarted or Suspend: a gate
// may have rewritten them.
func newSlots(calls []BatchCall) []*slot {
	slots := make([]*slot, len(calls))
	for i, bc := range calls {
		slots[i] = &slot{bc: bc, index: i, args: bc.Call.Args}
		if len(bc.Args) > 0 {
			slots[i].args = bc.Args
		}
	}
	return slots
}

func (s *slot) call() Call {
	return Call{ID: s.bc.Call.ID, Name: s.bc.Call.Name, Args: s.args, Spec: s.spec}
}

// result is what to record for the call: the tool's output, the result
// decided without running it, or aborted when it never ran.
func (s *slot) result() Result {
	if res := cmp.Or(s.output, s.decided); res != nil {
		return *res
	}
	return AbortedResult()
}

// callable looks up the spec of a new call. Active and Exposure only
// restrict registered tools: the fallback's names are never declared.
func (e *Executor) callable(name string, active func(string) bool) (ToolSpec, bool) {
	spec, ok := e.specs[name]
	if !ok {
		return e.fallbackSpecFor(name)
	}
	if spec.Exposure == ExposureHidden {
		return spec, false
	}
	if active != nil && !active(name) {
		return spec, false
	}
	return spec, true
}

// specFor looks up the tool of a call. Active only applies to new calls: a
// call that started or resumed was already accepted.
func (e *Executor) specFor(bc BatchCall, active func(string) bool) (ToolSpec, bool) {
	if bc.Status == CallStarted || bc.Status == CallResumed {
		if spec, ok := e.specs[bc.Call.Name]; ok {
			return spec, true
		}
		return e.fallbackSpecFor(bc.Call.Name)
	}
	return e.callable(bc.Call.Name, active)
}

// fallbackSpecFor returns the spec of a call to name, which no tool is
// registered under; false without a fallback.
func (e *Executor) fallbackSpecFor(name string) (ToolSpec, bool) {
	if e.fallback == nil {
		return ToolSpec{}, false
	}
	spec := e.fallbackSpec
	spec.Name = name
	return spec, true
}

// fallbackSchemaKey keys the fallback's schema in schemas: one schema serves
// every name the fallback runs, and no tool is registered under "".
const fallbackSchemaKey = ""

// validateArgs checks args with the Validator, or with ValidateArgs against
// the schema of spec.
func (e *Executor) validateArgs(spec ToolSpec, args json.RawMessage) error {
	if e.validator != nil {
		return safeValidate(e.validator, spec, args)
	}
	key := spec.Name
	if e.fallback != nil {
		if _, ok := e.specs[key]; !ok {
			key = fallbackSchemaKey
		}
	}
	e.schemasMu.Lock()
	schema, ok := e.schemas[key]
	if !ok {
		schema = new(decodeSchema(spec.Schema))
		schema.compilePatterns()
		e.schemas[key] = schema
	}
	e.schemasMu.Unlock()
	return schema.validateArgs(args)
}

func (e *Executor) gateIndex(name string) int {
	return slices.IndexFunc(e.gates, func(g NamedGate) bool { return g.Name == name })
}

// RunBatch runs the unfinished calls of a batch. Results are committed in
// the original order. it holds all results of the batch, including earlier
// ones; isAborted reports that ctx was cancelled, so calls that did not
// finish have aborted results. A non-nil err means a commit failed and the
// caller must stop.
//
// Ready calls record ToolStarted in their original order, whether the batch
// runs in parallel or sequentially, and a call whose ToolStarted is
// recorded always goes on to WrapTool, even if ctx is cancelled meanwhile.
// ctx is checked before each record, whether or not MaxParallel is set
// (with it, also while the call waits for a slot): once a check finds ctx
// cancelled, that call and the ready calls after it are not recorded, never
// run, and get aborted results. A recovered call that already has a
// ToolStarted is checked the same way but not recorded again.
func (e *Executor) RunBatch(ctx context.Context, b Batch, env BatchEnv) (it Iteration, isAborted bool, err error) {
	slots := newSlots(b.Calls)
	emit := func(ev Event) {
		ev.Iteration = env.Iteration
		env.Emit(ev)
	}

	if err := e.prepareAll(ctx, slots, env); err != nil {
		return Iteration{}, false, err
	}
	ready := readySlots(slots)
	isParallel := canRunTogether(ready)
	if isParallel {
		if err := e.runParallel(ctx, ready, env, emit); err != nil {
			return Iteration{}, false, err
		}
	}

	// Results are recorded in the original order; sequential calls run here.
	it = Iteration{Assistant: b.Assistant, AssistantID: b.AssistantID}
	for _, s := range slots {
		if !isParallel {
			if err := e.runSequential(ctx, s, env, emit); err != nil {
				return Iteration{}, false, err
			}
		}
		if err := e.recordOutcome(ctx, s, env, emit, &it); err != nil {
			return Iteration{}, false, err
		}
	}
	return it, ctx.Err() != nil, nil
}

// prepareAll prepares one call at a time, in the original order, so that
// gates never run concurrently (design doc chapter 8). It stops when ctx is
// cancelled.
func (e *Executor) prepareAll(ctx context.Context, slots []*slot, env BatchEnv) error {
	for _, s := range slots {
		if ctx.Err() != nil {
			return nil
		}
		if err := e.prepare(ctx, s, env); err != nil {
			return err
		}
	}
	return nil
}

func readySlots(slots []*slot) []*slot {
	var ready []*slot
	for _, s := range slots {
		if s.isReady {
			ready = append(ready, s)
		}
	}
	return ready
}

// canRunTogether reports whether the ready calls run in parallel: one call
// that may not makes the whole batch sequential.
func canRunTogether(ready []*slot) bool {
	return len(ready) > 1 &&
		!slices.ContainsFunc(ready, func(s *slot) bool { return !s.spec.canRunInParallel() })
}

// runSequential runs a ready call, unless ctx was cancelled before it
// started.
func (e *Executor) runSequential(ctx context.Context, s *slot, env BatchEnv, emit func(Event)) error {
	if !s.isReady || ctx.Err() != nil {
		return nil
	}
	if err := e.recordStarted(ctx, s, env); err != nil {
		return err
	}
	s.output = new(e.invoke(ctx, s, emit, env.MaxParallel))
	return nil
}

// recordOutcome adds to it the result of a call, or the call as pending when
// it is suspended, and records what the Path does not hold yet.
func (e *Executor) recordOutcome(
	ctx context.Context,
	s *slot,
	env BatchEnv,
	emit func(Event),
	it *Iteration,
) error {
	if s.bc.Status == CallDone {
		if s.bc.Result != nil {
			it.Results = append(it.Results, *s.bc.Result)
		}
		return nil
	}
	if s.isSuspended {
		it.Pending = append(it.Pending, s.bc.Call.ID)
		return nil
	}
	res := s.result()
	if res.Suspend != nil {
		if err := e.suspend(ctx, s, env, LayerTool, res.Suspend); err != nil {
			return err
		}
		it.Pending = append(it.Pending, s.bc.Call.ID)
		return nil
	}
	recorded, err := e.recordResult(ctx, s, res, env, emit)
	if err != nil {
		return err
	}
	it.Results = append(it.Results, recorded)
	return nil
}

func (e *Executor) recordResult(
	ctx context.Context,
	s *slot,
	res Result,
	env BatchEnv,
	emit func(Event),
) (ToolResult, error) {
	callID, name := s.bc.Call.ID, s.bc.Call.Name
	// invoke emits EventToolDone for calls that ran; observers must see the others too.
	if s.output == nil {
		emit(Event{Kind: EventToolDone, Tool: name, CallID: callID, Args: s.args, Result: new(res)})
	}
	id, err := env.Commit(ctx, toolResultFact(callID, name, s.index, res))
	if err != nil {
		return ToolResult{}, err
	}
	return ToolResult{StepID: id, CallID: callID, Name: name, Args: s.args, Result: res}, nil
}

func toolResultFact(callID, name string, index int, res Result) Fact {
	return Fact{
		Kind:   FactToolResult,
		CallID: callID,
		Name:   name,
		Index:  index,
		Message: ai.Message{
			Role:       ai.RoleTool,
			ToolCallID: callID,
			ToolName:   name,
			Content:    res.Content,
			IsError:    res.IsError,
		},
		Detail:    res.Detail,
		Usage:     res.Usage,
		Terminate: res.Terminate,
	}
}

// runParallel runs the ready calls concurrently, at most env.MaxParallel at
// a time. ToolStarted is committed in the original order right before each
// call starts, so a call still waiting for its turn has not started.
func (e *Executor) runParallel(ctx context.Context, ready []*slot, env BatchEnv, emit func(Event)) error {
	limit := newLimiter(env.MaxParallel)
	var wg sync.WaitGroup
	defer wg.Wait()
	for _, s := range ready {
		if !limit.acquire(ctx) {
			break // cancelled: calls not started get an aborted result
		}
		if err := e.recordStarted(ctx, s, env); err != nil {
			limit.release()
			return err
		}
		wg.Go(func() {
			defer limit.release()
			s.output = new(e.invoke(ctx, s, emit, env.MaxParallel))
		})
	}
	return nil
}

// limiter bounds how many calls run at once; nil means unlimited.
type limiter chan struct{}

func newLimiter(n int) limiter {
	if n <= 0 {
		return nil
	}
	return make(limiter, n)
}

// acquire waits for a free slot; false means ctx was cancelled.
func (l limiter) acquire(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	if l == nil {
		return true
	}
	select {
	case l <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (l limiter) release() {
	if l != nil {
		<-l
	}
}

// prepare decides what to do with a call: a result without running it,
// suspension, or ready to run.
func (e *Executor) prepare(ctx context.Context, s *slot, env BatchEnv) error {
	bc := s.bc
	switch bc.Status {
	case CallDone:
		return nil
	case CallSuspended:
		s.isSuspended = true
		return nil
	}
	spec, ok := e.specFor(bc, env.Active)
	if !ok {
		s.decided = new(unknownToolResult(bc.Call.Name))
		return nil
	}
	s.spec = spec

	switch bc.Status {
	case CallStarted:
		if spec.Replay != ReplaySafe {
			s.decided = new(AmbiguousResult())
			return nil
		}
		s.isReady, s.hasStarted, s.startedID = true, true, bc.StartedID
		if bc.Resumed && bc.Layer == LayerTool {
			s.resume = &resumePayload{payload: bc.Payload}
		}
		return nil
	case CallResumed:
		if bc.Layer == LayerTool {
			s.isReady, s.resume = true, &resumePayload{payload: bc.Payload}
			return nil
		}
		if i := e.gateIndex(bc.Layer); i >= 0 {
			return e.runGates(ctx, s, i, &resumePayload{payload: bc.Payload}, env)
		}
		// The gate that suspended was removed since: no layer can take the
		// payload, so the call goes through every gate again.
		return e.runGates(ctx, s, 0, nil, env)
	default:
		if err := e.validateArgs(spec, s.args); err != nil {
			s.decided = new(invalidArgsResult(bc.Call.Name, err))
			return nil
		}
		return e.runGates(ctx, s, 0, nil, env)
	}
}

// runGates runs the gates from index from on. Only gate from sees resume:
// the gates before it are not run again (design doc 6.2).
func (e *Executor) runGates(ctx context.Context, s *slot, from int, resume *resumePayload, env BatchEnv) error {
	for i := from; i < len(e.gates); i++ {
		gate := e.gates[i]
		gateResume := resume
		if i != from {
			gateResume = nil
		}
		verdict := safeGate(withResume(ctx, gateResume), gate, s.call())
		if verdict.Block != "" {
			s.decided = new(ErrorResult(verdict.Block))
			return nil
		}
		if verdict.Suspend != nil {
			return e.suspend(ctx, s, env, gate.Name, verdict.Suspend)
		}
		args, err := e.gatedArgs(s.spec, gate.Name, verdict, s.args)
		if err != nil {
			s.decided = new(ErrorResult(err.Error()))
			return nil
		}
		s.args = args
	}
	s.isReady = true
	return nil
}

// gatedArgs returns the arguments a gate replaced, validated again, or args
// unchanged.
func (e *Executor) gatedArgs(
	spec ToolSpec,
	gate string,
	verdict Verdict,
	args json.RawMessage,
) (json.RawMessage, error) {
	if verdict.Args == nil {
		return args, nil
	}
	if err := e.validateArgs(spec, verdict.Args); err != nil {
		return nil, fmt.Errorf("invalid arguments for %s after gate %s: %w", spec.Name, gate, err)
	}
	return verdict.Args, nil
}

func unknownToolResult(name string) Result { return ErrorResult("unknown tool: " + name) }

func invalidArgsResult(name string, err error) Result {
	return ErrorResult("invalid arguments for " + name + ": " + err.Error())
}

func (e *Executor) suspend(ctx context.Context, s *slot, env BatchEnv, layer string, suspension *Suspend) error {
	_, err := env.Commit(ctx, Fact{
		Kind: FactSuspend, CallID: s.bc.Call.ID, Name: s.bc.Call.Name, Index: s.index,
		Args: s.args, Layer: layer, Suspend: suspension,
	})
	if err != nil {
		return err
	}
	s.isSuspended = true
	return nil
}

func (e *Executor) recordStarted(ctx context.Context, s *slot, env BatchEnv) error {
	if s.hasStarted {
		return nil
	}
	id, err := env.Commit(ctx, Fact{
		Kind: FactToolStarted, CallID: s.bc.Call.ID, Name: s.bc.Call.Name, Index: s.index, Args: s.args,
	})
	if err != nil {
		return err
	}
	s.startedID = id
	return nil
}

// emitGuard drops events emitted after the call returned (for example from
// goroutines a tool forgot to stop).
type emitGuard struct {
	mu       sync.Mutex
	isClosed bool
	sink     func(Event)
}

func (g *emitGuard) emit(ev Event) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.isClosed {
		g.sink(ev)
	}
}

func (g *emitGuard) close() {
	g.mu.Lock()
	g.isClosed = true
	g.mu.Unlock()
}

// invoke runs a call; maxParallel limits its concurrent nested calls.
func (e *Executor) invoke(ctx context.Context, s *slot, emit func(Event), maxParallel int) Result {
	guard := &emitGuard{sink: emit}
	defer guard.close()
	scope := newCallScope(e, s.bc.Call.Name, s.bc.Call.ID, "", maxParallel)
	values := callValuesFrom(ctx)
	values.step = StepInfo{StepID: s.startedID, CallID: s.bc.Call.ID, Index: s.index}
	values.resume, values.scope, values.emit = s.resume, scope, guard.emit
	callCtx := withCallValues(ctx, values)

	guard.emit(Event{Kind: EventToolStart, Tool: scope.name, CallID: scope.callID, Args: s.args})
	startedAt := time.Now()
	res := e.safeRun(callCtx, s.call())
	res = withNestedUsage(res, scope)
	guard.emit(Event{
		Kind:     EventToolDone,
		Tool:     scope.name,
		CallID:   scope.callID,
		Args:     s.args,
		Result:   new(res),
		Duration: time.Since(startedAt),
	})
	return res
}

func withNestedUsage(res Result, scope *callScope) Result {
	scope.mu.Lock()
	usage := scope.usage
	scope.mu.Unlock()
	if usage.IsZero() {
		return res
	}
	if res.Usage != nil {
		usage = res.Usage.Add(usage)
	}
	res.Usage = new(usage) // a copy: &usage would allocate for every call
	return res
}

// runNested implements ExecuteTool for a call made inside parent.
func (e *Executor) runNested(ctx context.Context, parent *callScope, name string, args json.RawMessage) Result {
	emit := emitterFrom(ctx)
	callID := parent.nextID()
	finishEarly := func(r Result) Result {
		emit(Event{Kind: EventToolDone, Tool: name, CallID: callID, ParentCallID: parent.callID, Args: args, Result: &r})
		return r
	}
	spec, ok := e.callable(name, nil)
	if !ok {
		return finishEarly(unknownToolResult(name))
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	if err := e.validateArgs(spec, args); err != nil {
		return finishEarly(invalidArgsResult(name, err))
	}
	ctx = withResume(ctx, nil) // the payload belongs to the outer layer only
	args, blocked := e.nestedGate(ctx, Call{ID: callID, Name: name, Args: args, Spec: spec})
	if blocked != "" {
		return finishEarly(ErrorResult(blocked))
	}
	release, ok := parent.admit(ctx, spec.canRunInParallel())
	if !ok {
		return finishEarly(AbortedResult())
	}
	defer release()
	scope := newCallScope(e, name, callID, parent.callID, parent.maxParallel)
	values := callValuesFrom(ctx)
	values.step = StepInfo{StepID: values.step.StepID, CallID: callID, Index: values.step.Index}
	values.scope = scope
	nestedCtx := withCallValues(ctx, values)
	emit(Event{Kind: EventToolStart, Tool: name, CallID: callID, ParentCallID: parent.callID, Args: args})
	startedAt := time.Now()
	res := e.safeRun(nestedCtx, Call{ID: callID, Name: name, Args: args, Spec: spec})
	if res.Suspend != nil {
		res = ErrorResult("nested tool call cannot suspend: " + name)
	}
	res = withNestedUsage(res, scope)
	if res.Usage != nil {
		parent.addUsage(*res.Usage)
	}
	emit(Event{
		Kind:         EventToolDone,
		Tool:         name,
		CallID:       callID,
		ParentCallID: parent.callID,
		Args:         args,
		Result:       new(res),
		Duration:     time.Since(startedAt),
	})
	return res
}

// nestedGate runs the gates of a nested call, holding nestedGates. It
// returns the gated arguments, or why the call does not run.
func (e *Executor) nestedGate(ctx context.Context, call Call) (json.RawMessage, string) {
	e.nestedGates.Lock()
	defer e.nestedGates.Unlock()
	args := call.Args
	for _, gate := range e.gates {
		call.Args = args
		verdict := safeGate(ctx, gate, call)
		if verdict.Block != "" {
			return nil, verdict.Block
		}
		if verdict.Suspend != nil {
			return nil, "nested tool call cannot suspend: " + call.Name
		}
		var err error
		if args, err = e.gatedArgs(call.Spec, gate.Name, verdict, args); err != nil {
			return nil, err.Error()
		}
	}
	return args, ""
}

// safeRun and safeGate turn a panic (a contract violation) into an error
// result instead of crashing the process. A gate's panic is a Block: the
// call did not run, and a Verdict has no room for a mark.
func (e *Executor) safeRun(ctx context.Context, call Call) (res Result) {
	defer func() {
		if r := recover(); r != nil {
			res = panickedResult(fmt.Sprintf("tool %s panicked: %v", call.Name, r))
		}
	}()
	return e.callTool(ctx, call)
}

func safeGate(ctx context.Context, gate NamedGate, call Call) (verdict Verdict) {
	defer func() {
		if r := recover(); r != nil {
			verdict = Block(fmt.Sprintf("gate %s panicked: %v", gate.Name, r))
		}
	}()
	return gate.Fn(ctx, call)
}

// safeValidate turns a Validator's panic into an error, as safeGate does for
// gates: the call does not run.
func safeValidate(v ArgsValidator, spec ToolSpec, args json.RawMessage) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("validator panicked: %v", r)
		}
	}()
	return v.Validate(spec, args)
}
