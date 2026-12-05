package session

import (
	"context"
	"errors"
	"fmt"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
)

// Extension installs capabilities and hooks into a Builder. Install only
// registers; it must not do I/O. An extension may implement Name() string
// for diagnostics and Suspend records; otherwise its type name is used.
type Extension interface {
	Install(b *Builder) error
}

// Cause tells why a Run started.
type Cause string

// Run causes.
const (
	CauseInput   Cause = "input"   // a Send was written while idle
	CauseResume  Cause = "resume"  // a Resume was written while idle
	CauseRecover Cause = "recover" // continuing from the end of the Path
)

// RunInfo is passed to BeforeRun hooks.
type RunInfo struct {
	Cause Cause
	State State
}

// ModelPoint is passed to BeforeModel hooks.
type ModelPoint struct {
	State State
	// Overflow is non-nil when the previous model call failed with
	// ai.ErrContextOverflow. The call is retried once, and only if the
	// BeforeModel hooks of this round recorded a compaction; otherwise the
	// turn fails with Overflow.
	Overflow error
}

// Iteration is one model call and the results of the tools it called.
type Iteration = agent.Iteration

// Input is a Send seen by OnInput hooks.
type Input struct {
	ID   string
	Msg  ai.Message
	Mode Mode
}

// InputAction is what an OnInput hook decided.
type InputAction struct {
	Msg      *ai.Message // non-nil: rewrite the message
	Handled  bool        // do not write the message and do not trigger the model
	Commands []Command   // applied at the same point
}

// Hook signatures.
type (
	// InputFunc is an OnInput hook.
	InputFunc func(ctx context.Context, in Input) InputAction
	// BeforeRunFunc is a BeforeRun hook.
	BeforeRunFunc func(ctx context.Context, run RunInfo) []Command
	// BeforeModelFunc is a BeforeModel hook.
	BeforeModelFunc func(ctx context.Context, p ModelPoint) []Command
	// AfterIterationFunc is an AfterIteration hook.
	AfterIterationFunc func(ctx context.Context, it Iteration) []Command
	// BeforeSettleFunc is a BeforeSettle hook.
	BeforeSettleFunc func(ctx context.Context, st State) []Command
)

// DefaultMaxIterations is the default circuit breaker (model calls per Run).
const DefaultMaxIterations = 100

// Builder collects what extensions provide. Registration order is
// composition order: middleware registered first is outermost; gates and
// hooks run in registration order.
type Builder struct {
	currentExtension string
	gateCounts       map[string]int
	errs             []error

	models              []namedModel
	tools               []agent.Tool
	sections            []Section
	maxIterations       int
	maxParallelTools    int
	inputHooks          []InputFunc
	beforeRunHooks      []BeforeRunFunc
	beforeModelHooks    []BeforeModelFunc
	modelMiddleware     []agent.ModelMiddleware
	gates               []agent.NamedGate
	toolMiddleware      []agent.ToolMiddleware
	toolFallback        agent.ToolFunc
	toolFallbackSpec    agent.ToolSpec
	argsValidator       agent.ArgsValidator
	afterIterationHooks []AfterIterationFunc
	beforeSettleHooks   []BeforeSettleFunc
	observers           []agent.Observer
}

type namedModel struct {
	ref   string
	model ai.ChatModel
}

func (b *Builder) failf(format string, args ...any) {
	b.errs = append(b.errs, fmt.Errorf("%s: "+format, append([]any{b.currentExtension}, args...)...))
}

// AddModel registers a model under ref. The first one is the default; an
// empty or duplicate ref makes Open fail.
func (b *Builder) AddModel(ref string, model ai.ChatModel) {
	if ref == "" || model == nil {
		b.failf("AddModel: empty ref or nil model")
		return
	}
	for _, existing := range b.models {
		if existing.ref == ref {
			b.failf("duplicate model ref %q", ref)
			return
		}
	}
	b.models = append(b.models, namedModel{ref: ref, model: model})
}

// AddTool registers a tool. Duplicate names make Open fail.
func (b *Builder) AddTool(tool agent.Tool) {
	if tool == nil {
		b.failf("AddTool: nil tool")
		return
	}
	b.tools = append(b.tools, tool)
}

// AddSection adds a named instruction section. Sections form the
// instructions in registration order; a duplicate name makes Open fail.
func (b *Builder) AddSection(name, text string) {
	for _, section := range b.sections {
		if section.Name == name {
			b.failf("duplicate section %q", name)
			return
		}
	}
	b.sections = append(b.sections, Section{Name: name, Text: text})
}

// SetMaxIterations sets the circuit breaker: model calls per Run (Continue
// included). 0 keeps the default.
func (b *Builder) SetMaxIterations(n int) { b.maxIterations = n }

// SetMaxParallelTools limits the tool calls that run at once: in a batch,
// and among the nested calls of each call. 0 (the default) is unlimited.
func (b *Builder) SetMaxParallelTools(n int) { b.maxParallelTools = max(n, 0) }

// OnInput runs before a Send from the application is written.
func (b *Builder) OnInput(fn InputFunc) { b.inputHooks = append(b.inputHooks, fn) }

// BeforeRun runs when a Run starts.
func (b *Builder) BeforeRun(fn BeforeRunFunc) { b.beforeRunHooks = append(b.beforeRunHooks, fn) }

// BeforeModel runs at safe point ① before every model call, after the
// queued commands, and once more before the retry after a context overflow
// (ModelPoint.Overflow). Compaction strategies return Compact here.
func (b *Builder) BeforeModel(fn BeforeModelFunc) {
	b.beforeModelHooks = append(b.beforeModelHooks, fn)
}

// WrapModel wraps model calls: the agent's, and those made through
// AuxModel, told apart by a non-empty agent.StepFrom(ctx).Purpose.
// Middleware that shapes the agent's context should pass auxiliary calls
// through; masking, budgets and observers apply to both. Its
// transformations are transient. Auxiliary calls can run at the same time
// as each other and the agent's, so middleware must be safe for concurrent
// calls.
func (b *Builder) WrapModel(mw agent.ModelMiddleware) {
	b.modelMiddleware = append(b.modelMiddleware, mw)
}

// ToolGate adds a gate run, in order, after arguments are validated.
func (b *Builder) ToolGate(fn agent.GateFunc) { b.addGate(b.currentExtension, fn) }

// addGate registers fn under baseName, suffixed with #2, #3, ... when the
// same name registers more than one gate.
func (b *Builder) addGate(baseName string, fn agent.GateFunc) {
	if b.gateCounts == nil {
		b.gateCounts = map[string]int{}
	}
	b.gateCounts[baseName]++
	name := baseName
	if count := b.gateCounts[baseName]; count > 1 {
		name = fmt.Sprintf("%s#%d", baseName, count)
	}
	b.gates = append(b.gates, agent.NamedGate{Name: name, Fn: fn})
}

// WrapTool wraps tool execution.
func (b *Builder) WrapTool(mw agent.ToolMiddleware) { b.toolMiddleware = append(b.toolMiddleware, mw) }

// SetToolFallback runs the calls to names no tool is registered under with
// fn, under spec (agent.ExecutorOptions.Fallback and FallbackSpec): they go
// through validation, the gates and WrapTool like any call. Registered
// tools that are not active still get the "unknown tool" result. The last
// call wins; a nil fn removes the fallback.
func (b *Builder) SetToolFallback(spec agent.ToolSpec, fn agent.ToolFunc) {
	b.toolFallback, b.toolFallbackSpec = fn, spec
}

// SetArgsValidator replaces the built-in validation of tool arguments
// (agent.ExecutorOptions.Validator). The last call wins; nil restores the
// built-in one.
func (b *Builder) SetArgsValidator(v agent.ArgsValidator) { b.argsValidator = v }

// AfterIteration runs after all results of an iteration are recorded. It may
// return Continue or End.
func (b *Builder) AfterIteration(fn AfterIterationFunc) {
	b.afterIterationHooks = append(b.afterIterationHooks, fn)
}

// BeforeSettle runs when the turn is about to end. It may return Continue
// or End (End wins).
func (b *Builder) BeforeSettle(fn BeforeSettleFunc) {
	b.beforeSettleHooks = append(b.beforeSettleHooks, fn)
}

// Observe receives every event. Observers must be fast and must not block.
func (b *Builder) Observe(fn agent.Observer) { b.observers = append(b.observers, fn) }

func extensionName(ext Extension) string {
	if named, ok := ext.(interface{ Name() string }); ok && named.Name() != "" {
		return named.Name()
	}
	return fmt.Sprintf("%T", ext)
}

// config is the assembled, immutable result of installing extensions.
type config struct {
	models              map[string]ai.ChatModel
	defaults            Defaults
	executor            *agent.Executor
	maxIterations       int
	maxParallelTools    int
	inputHooks          []InputFunc
	beforeRunHooks      []BeforeRunFunc
	beforeModelHooks    []BeforeModelFunc
	modelMiddleware     []agent.ModelMiddleware
	afterIterationHooks []AfterIterationFunc
	beforeSettleHooks   []BeforeSettleFunc
	observers           []agent.Observer
}

func buildConfig(exts []Extension) (*config, error) {
	b := &Builder{}
	for _, ext := range exts {
		if ext == nil {
			return nil, errors.New("session: nil extension")
		}
		b.currentExtension = extensionName(ext)
		if err := ext.Install(b); err != nil {
			return nil, fmt.Errorf("session: install %s: %w", b.currentExtension, err)
		}
	}
	if len(b.errs) > 0 {
		return nil, fmt.Errorf("session: %w", errors.Join(b.errs...))
	}
	if len(b.models) == 0 {
		return nil, errors.New("session: no model registered")
	}
	executor, err := agent.NewExecutorWith(b.tools, b.gates, b.toolMiddleware, agent.ExecutorOptions{
		Fallback:     b.toolFallback,
		FallbackSpec: b.toolFallbackSpec,
		Validator:    b.argsValidator,
	})
	if err != nil {
		return nil, fmt.Errorf("session: %w", err)
	}
	cfg := &config{
		models:              map[string]ai.ChatModel{},
		executor:            executor,
		maxIterations:       b.maxIterations,
		maxParallelTools:    b.maxParallelTools,
		inputHooks:          b.inputHooks,
		beforeRunHooks:      b.beforeRunHooks,
		beforeModelHooks:    b.beforeModelHooks,
		modelMiddleware:     b.modelMiddleware,
		afterIterationHooks: b.afterIterationHooks,
		beforeSettleHooks:   b.beforeSettleHooks,
		observers:           b.observers,
	}
	if cfg.maxIterations <= 0 {
		cfg.maxIterations = DefaultMaxIterations
	}
	for _, named := range b.models {
		cfg.models[named.ref] = named.model
	}
	cfg.defaults.Model = b.models[0].ref
	cfg.defaults.Sections = append([]Section(nil), b.sections...)
	for _, spec := range executor.Specs() {
		if spec.Exposure == agent.ExposureDirect {
			cfg.defaults.Tools = append(cfg.defaults.Tools, spec.Name)
		}
	}
	return cfg, nil
}
