package agent

import (
	"encoding/json"
	"time"

	"github.com/xlanstar/harness/ai"
)

// EventKind identifies an Event.
type EventKind string

// Event kinds.
const (
	RunStart       EventKind = "run_start"
	IterationStart EventKind = "iteration_start"
	TextDelta      EventKind = "text_delta"
	ModelDone      EventKind = "model_done"
	ToolStart      EventKind = "tool_start"
	ToolUpdate     EventKind = "tool_update"
	ToolDone       EventKind = "tool_done"
	StepAppended   EventKind = "step_appended"
	Compacted      EventKind = "compacted"
	Done           EventKind = "done"
)

// Event is something that happened during a run. Events are for live views,
// logs and metrics; they may be lost. Durable facts are Steps.
type Event struct {
	Kind      EventKind
	Iteration int

	Text     string // TextDelta: the delta; Done: the final answer
	Thinking bool   // TextDelta: the delta is thinking
	// Redacted marks a thinking TextDelta whose Text is the provider's
	// opaque data (ai.Part.Redacted), not reasoning to show.
	Redacted bool
	// Part is the TextDelta's ai.Chunk.Index: deltas of one part of the
	// reply share it, so two thinking blocks are told apart.
	Part int

	Message *ai.Message // ModelDone

	Tool         string
	CallID       string
	ParentCallID string // nested calls (ExecuteTool)
	Args         json.RawMessage
	Result       *Result // ToolUpdate: snapshot of the output so far; ToolDone: result
	Duration     time.Duration

	StepID, StepKind string  // StepAppended
	Role             ai.Role // StepAppended of a message step: its role

	Pending []string // Done when the run suspended: calls waiting for Resume

	Reason string // RunStart: cause; Done: why the run ended (Reason* here and in package session)
	Err    error  // Done after a failure
}
