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
	EventRunStart       EventKind = "run_start"
	EventIterationStart EventKind = "iteration_start"
	EventTextDelta      EventKind = "text_delta"
	EventModelDone      EventKind = "model_done"
	EventToolStart      EventKind = "tool_start"
	EventToolUpdate     EventKind = "tool_update"
	EventToolDone       EventKind = "tool_done"
	EventStepAppended   EventKind = "step_appended"
	EventCompacted      EventKind = "compacted"
	EventDone           EventKind = "done"
)

// Event is something that happened during a run. Events are for live views,
// logs and metrics; they may be lost. Durable facts are Steps.
type Event struct {
	Kind      EventKind
	Iteration int

	Text     string // EventTextDelta: the delta; EventDone: the final answer
	Thinking bool   // EventTextDelta: the delta is thinking
	// Redacted marks a thinking EventTextDelta whose Text is the provider's
	// opaque data (ai.Part.Redacted), not reasoning to show.
	Redacted bool
	// Part is the EventTextDelta's ai.Chunk.Index: deltas of one part of the
	// reply share it, so two thinking blocks are told apart.
	Part int

	Message *ai.Message // EventModelDone

	Tool         string
	CallID       string
	ParentCallID string // nested calls (ExecuteTool)
	Args         json.RawMessage
	Result       *Result // EventToolUpdate: snapshot of the output so far; EventToolDone: result
	Duration     time.Duration

	StepID, StepKind string  // EventStepAppended
	Role             ai.Role // EventStepAppended of a message step: its role

	Pending []string // EventDone when the run suspended: calls waiting for Resume

	Reason string // EventRunStart: cause; EventDone: why the run ended (Reason* here and in package session)
	Err    error  // EventDone after a failure
}
