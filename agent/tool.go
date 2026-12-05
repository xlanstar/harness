// Package agent implements the agent loop: model streaming, tool execution
// (validation, gates, middleware, parallelism, suspension) and events.
//
// agent never touches a Store and knows nothing about Commands. Every fact
// that must be recorded is handed to a Commit callback, and the loop only
// advances once it succeeds. Two kinds of caller are supported: package
// session, which records facts as Steps and recovers from them, and turn
// executors, whose history is owned upstream and whose Commit returns once
// the fact is durable elsewhere. A turn executor may rely only on the
// documented API and the Loop contract in docs/design.md §10.1; any other
// behaviour may change with session's needs.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"slices"

	"github.com/xlanstar/harness/ai"
)

// Tool is a capability the model can call. Call must never panic; failures
// are returned as an error Result.
//
// Implement it directly when the schema is only known at run time (for
// example tools proxied from an MCP server). To build a Tool from a typed Go
// function, with the schema inferred from its argument type, use package
// github.com/xlanstar/harness/agent/tool.
type Tool interface {
	Spec() ToolSpec
	Call(ctx context.Context, args json.RawMessage) Result
}

// ToolSpec describes a tool.
//
// Schema is the JSON Schema of the arguments, sent to the model as is and
// used to validate every call before it runs (see ValidateArgs). Only Name,
// Description and Schema reach the model (see Decl); the other fields are
// execution policy for the kernel and for gates.
type ToolSpec struct {
	Name, Description string
	Schema            json.RawMessage
	Annotations       Annotations
	Replay            Replay
	Exposure          Exposure
	// Parallel marks a tool that is not ReadOnly but may run concurrently
	// with other calls (ReadOnly tools always may). It is execution policy
	// only: gates keep judging permissions by Annotations.
	Parallel bool
}

// canRunInParallel reports whether calls to the tool may run concurrently
// with other calls.
func (s ToolSpec) canRunInParallel() bool { return s.Annotations.ReadOnly || s.Parallel }

// Decl returns the declaration sent to the model.
func (s ToolSpec) Decl() ai.ToolDecl {
	return ai.ToolDecl{Name: s.Name, Description: s.Description, Schema: s.Schema}
}

// Annotations are hints with MCP semantics; they are not verified.
//
// A completely zero Annotations value means "not annotated" and is treated
// with MCP defaults (not read-only, possibly destructive, open world). Use
// MayDestroy and IsOpenWorld to read them with defaults applied.
type Annotations struct {
	ReadOnly    bool
	Destructive bool
	Idempotent  bool
	OpenWorld   bool
}

func (a Annotations) isUnset() bool { return a == Annotations{} }

// MayDestroy reports whether the tool may have destructive effects.
func (a Annotations) MayDestroy() bool { return !a.ReadOnly && (a.Destructive || a.isUnset()) }

// IsOpenWorld reports whether the tool may touch the outside world.
func (a Annotations) IsOpenWorld() bool { return a.OpenWorld || a.isUnset() }

// Replay tells whether a call that started but whose result is unknown may
// be run again on recovery.
type Replay int

// Replay policies.
const (
	ReplayNever Replay = iota // default: record an ambiguous error result
	ReplaySafe                // run again
)

// Exposure controls how a tool is declared to the model.
type Exposure int

// Exposures.
const (
	ExposureDirect   Exposure = iota // declared while active (active by default)
	ExposureDeferred                 // not declared until enabled with SetTools
	ExposureHidden                   // never declared, not callable by ExecuteTool
)

// Result is the outcome of a tool call.
type Result struct {
	Content   []ai.Part       // for the model
	Detail    json.RawMessage // for the UI; recorded in the Store (also carries the IsAmbiguous, IsAborted and IsPanicked marks)
	Data      json.RawMessage // for programs (nested calls, scripts); not recorded
	IsError   bool
	Usage     *ai.Usage // model usage inside the tool (e.g. a sub-agent)
	Terminate bool      // when every call of a batch terminates, the model is not called again
	Suspend   *Suspend  // non-nil: pause until Resume
}

// Text concatenates the text parts of the result.
func (r Result) Text() string { return ai.PartsText(r.Content) }

// Suspend pauses a call until the application resumes it.
type Suspend struct {
	Reason string          `json:"reason,omitempty"`
	Token  string          `json:"token,omitempty"`
	Detail json.RawMessage `json:"detail,omitempty"`
}

// Verdict is the verdict of a ToolGate. The zero value allows the call.
type Verdict struct {
	Block   string          // non-empty: block, returned as an error result
	Args    json.RawMessage // non-nil: rewrite arguments (validated again)
	Suspend *Suspend        // pause until Resume
}

// Call is a tool call as seen by gates and middleware.
type Call struct {
	ID, Name string
	Args     json.RawMessage
	Spec     ToolSpec
}

type (
	// GateFunc decides whether a tool call may run.
	GateFunc func(ctx context.Context, call Call) Verdict
	// ModelFunc streams a model response; it is what ModelMiddleware wraps.
	ModelFunc func(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error]
	// ToolFunc runs a tool call; it is what ToolMiddleware wraps.
	ToolFunc func(ctx context.Context, call Call) Result
	// ModelMiddleware wraps model calls.
	ModelMiddleware func(next ModelFunc) ModelFunc
	// ToolMiddleware wraps tool execution.
	ToolMiddleware func(next ToolFunc) ToolFunc
	// Observer receives events.
	Observer func(ctx context.Context, e Event)
)

// NamedGate is a gate with the name recorded when it suspends a call.
type NamedGate struct {
	Name string
	Fn   GateFunc
}

// LayerTool is the suspension layer of a tool (as opposed to a gate name).
const LayerTool = "tool"

// ChainModel composes middleware; the first one is the outermost.
func ChainModel(base ModelFunc, mws ...ModelMiddleware) ModelFunc {
	for _, mw := range slices.Backward(mws) {
		base = mw(base)
	}
	return base
}

// ChainTool composes middleware; the first one is the outermost.
func ChainTool(base ToolFunc, mws ...ToolMiddleware) ToolFunc {
	for _, mw := range slices.Backward(mws) {
		base = mw(base)
	}
	return base
}

// Text returns content made of a single text part.
func Text(s string) []ai.Part { return []ai.Part{ai.TextPart(s)} }

// TextResult returns a successful text result.
func TextResult(s string) Result { return Result{Content: Text(s)} }

// ErrorResult returns an error text result.
func ErrorResult(s string) Result { return Result{Content: Text(s), IsError: true} }

// ErrOutcomeUnknown is wrapped by tool errors whose effect may or may not
// have happened, for example a request that timed out after it was sent.
// ResultFromError turns such errors into ambiguous results.
var ErrOutcomeUnknown = errors.New("agent: outcome unknown")

// ResultFromError returns the error result for err. If err wraps
// ErrOutcomeUnknown, the result is ambiguous (see IsAmbiguous).
func ResultFromError(err error) Result {
	if errors.Is(err, ErrOutcomeUnknown) {
		return ambiguousResult(err.Error())
	}
	return ErrorResult(err.Error())
}

// ambiguousDetail, abortedDetail and panickedDetail mark ambiguous, aborted
// and panicked results. The mark is in Detail because Data is not recorded:
// it must survive the Store.
const (
	ambiguousDetail = `{"outcome":"unknown"}`
	abortedDetail   = `{"outcome":"aborted"}`
	panickedDetail  = `{"outcome":"panicked"}`
)

func ambiguousResult(text string) Result {
	return Result{Content: Text(text), IsError: true, Detail: json.RawMessage(ambiguousDetail)}
}

func panickedResult(text string) Result {
	return Result{Content: Text(text), IsError: true, Detail: json.RawMessage(panickedDetail)}
}

// IsAmbiguous reports whether r is an error result whose effect is unknown:
// the call may or may not have happened. Results read back from the Store
// keep the mark.
func IsAmbiguous(r Result) bool { return errorOutcome(r) == "unknown" }

// IsAborted reports whether r is the error result the kernel records for a
// call that did not finish because the run was cancelled (AbortedResult).
// Results read back from the Store keep the mark; those recorded before
// the mark existed are plain errors.
func IsAborted(r Result) bool { return errorOutcome(r) == "aborted" }

// IsPanicked reports whether r is the error result the kernel records for a
// tool call that panicked, top-level or nested (ExecuteTool). The panic
// unwinds through WrapTool, so middleware never sees this result; hooks,
// observers and the caller of a nested call do. Results read back from the
// Store keep the mark; those recorded before the mark existed are plain
// errors.
func IsPanicked(r Result) bool { return errorOutcome(r) == "panicked" }

// errorOutcome returns the outcome mark in the Detail of an error result.
func errorOutcome(r Result) string {
	if !r.IsError || len(r.Detail) == 0 {
		return ""
	}
	var detail struct {
		Outcome string `json:"outcome"`
	}
	if json.Unmarshal(r.Detail, &detail) != nil {
		return ""
	}
	return detail.Outcome
}

// JSON encodes v; it returns nil if v cannot be encoded.
func JSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

// Allow lets the call proceed.
func Allow() Verdict { return Verdict{} }

// Block blocks the call with a reason shown to the model.
func Block(reason string) Verdict { return Verdict{Block: reason} }

// ModelError returns a stream that fails with err.
func ModelError(err error) iter.Seq2[ai.Chunk, error] { return ai.ErrorStream(err) }
