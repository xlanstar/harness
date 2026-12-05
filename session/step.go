// Package session records a conversation as Steps in a Store and drives the
// agent loop from it. State is always Project(Path), so a crashed Run
// recovers by opening the same Path again (docs/design.md §4.4–4.9, §6).
package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/xlanstar/harness/ai"
)

// Step is one record in the Store. ParentID links steps into a tree.
//
// A store keeps Body byte for byte as the kernel encodes it (encoding/json's
// Marshal: compact and HTML-escaped, see the step bodies below): the ID is
// a hash over it (content addressing), and tool arguments inside it are
// replayed to the model as they are, so a store that re-encodes bodies (for
// example a Postgres jsonb column) changes what the model sees and breaks
// the prompt cache. sessiontest.CheckStore checks it. A body appended in
// another form may come back compacted and escaped (filestore writes JSON
// lines).
type Step struct {
	ID       string          `json:"id"`
	ParentID string          `json:"parentId,omitempty"`
	Kind     StepKind        `json:"kind"`
	Body     json.RawMessage `json:"body"`
	Time     time.Time       `json:"time"`
}

// Message returns the body of a KindMessage step. It reports false for
// another kind or a body that does not decode, which projection skips.
func (s Step) Message() (MessageBody, bool) {
	if s.Kind != KindMessage {
		return MessageBody{}, false
	}
	return decodeStep[MessageBody](s)
}

// Settled returns the body of a KindSettled step. It reports false for
// another kind or a body that does not decode.
func (s Step) Settled() (SettledBody, bool) {
	if s.Kind != KindSettled {
		return SettledBody{}, false
	}
	return decodeStep[SettledBody](s)
}

// Head IDs with a meaning of their own. Both are the empty string; use the
// name that says which one a call means.
const (
	// Latest is the head that Open and Store.Path read as the last step
	// written (in write order, on any branch).
	Latest = ""
	// Root is the id that Checkout reads as the root: the next step starts
	// a new tree, as a step whose ParentID is empty.
	Root = ""
)

// StepKind identifies the body of a Step. The set is closed.
type StepKind string

// Step kinds.
const (
	KindMessage       StepKind = "message"
	KindLoadout       StepKind = "loadout"
	KindConfig        StepKind = "config"
	KindToolStarted   StepKind = "tool_started"
	KindSuspend       StepKind = "suspend"
	KindResume        StepKind = "resume"
	KindCompaction    StepKind = "compaction"
	KindContextEdit   StepKind = "context_edit"
	KindCustom        StepKind = "custom"
	KindCustomMessage StepKind = "custom_message"
	KindSettled       StepKind = "settled"
)

// ErrUnknownStep is wrapped by the error a Store returns for a step ID it
// does not have: a Path head or the parent of an appended step.
var ErrUnknownStep = errors.New("session: unknown step")

// Store persists steps. Append is the only durability point.
// sessiontest.CheckStore checks an implementation against this contract.
type Store interface {
	// Path returns the steps from the root to head. The head Latest ("")
	// means the last step written. An empty store returns an empty path. An
	// unknown head returns an error wrapping ErrUnknownStep.
	Path(ctx context.Context, head string) ([]Step, error)
	// Append writes step. It is idempotent by step.ID. An unknown
	// step.ParentID returns an error wrapping ErrUnknownStep, and step is
	// not written.
	Append(ctx context.Context, step Step) error
	// Child returns the independent (linear) namespace, used by sub-agents.
	Child(namespace string) Store
}

// Tree is implemented by stores that can list the whole conversation tree
// in one read, for Leaves, LatestLeaf and MessageTree. It is optional: the
// kernel only reads Paths.
type Tree interface {
	// Steps returns every step of the store's namespace in write order, so
	// a parent comes before its children.
	Steps(ctx context.Context) ([]Step, error)
}

// Step bodies.
//
// The bodies are a stable format, for stores and applications that read
// them without the kernel (for example in SQL): the JSON field names and
// types of the *Body types below, and of the ai types they hold, are only
// added to, never renamed, retyped or removed, and every version decodes the
// bodies of older ones. A body is encoding/json's Marshal of its type:
// compact, fields in declaration order, empty optional fields left out, and
// HTML-escaped (<, > and & as \u003c, \u003e, \u0026). The encoding is
// stable too, because the step ID is a hash over these bytes: changing it
// would give a step rewritten by recovery after an upgrade a new ID, and
// identical content sent from the same step would no longer merge into the
// existing child (docs/design.md §4.4, §6.3).

// StepBody is the set of step body types, for DecodeBody.
type StepBody interface {
	MessageBody | LoadoutBody | ConfigBody | ToolStartedBody | SuspendBody |
		ResumeBody | CompactionBody | ContextEditBody | CustomBody | SettledBody
}

// DecodeBody decodes a step body read without its Step, for example a body
// column selected by a query. The rule is the one projection uses: unknown
// fields are ignored, and a body that does not decode is an error (the
// projection skips such a step). The body type must match the step kind,
// which DecodeBody cannot check: Step.Message and Step.Settled do.
func DecodeBody[T StepBody](body []byte) (T, error) {
	var decoded T
	if err := json.Unmarshal(body, &decoded); err != nil {
		return decoded, fmt.Errorf("session: decode %T: %w", decoded, err)
	}
	return decoded, nil
}

// MessageBody is the body of a KindMessage step.
type MessageBody struct {
	Msg       ai.Message      `json:"msg"`
	SendID    string          `json:"sendId,omitempty"`    // user messages written by Send
	Error     string          `json:"error,omitempty"`     // assistant cut short by a model error (StopError)
	Detail    json.RawMessage `json:"detail,omitempty"`    // tool result: Result.Detail
	ToolUsage *ai.Usage       `json:"toolUsage,omitempty"` // tool result: Result.Usage
	Terminate bool            `json:"terminate,omitempty"` // tool result: Result.Terminate
}

// Section is a named piece of the instructions.
type Section struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

// Loadout is what the model sees besides the conversation: instructions
// and tool declarations.
//
// Disabling a tool keeps its declaration (Tools) and lists it in Disabled:
// tool declarations come before everything else in the prompt cache, so
// removing one would invalidate the whole cache. Disabled declarations are
// dropped at the next compaction, which rebuilds the prefix anyway.
type Loadout struct {
	Sections []Section     `json:"sections,omitempty"`
	Tools    []ai.ToolDecl `json:"tools,omitempty"`    // declared to the model, in order
	Disabled []string      `json:"disabled,omitempty"` // declared but not callable
}

// IsCallable reports whether the model may call the tool: it is declared and
// not disabled.
func (l Loadout) IsCallable(name string) bool {
	if slices.Contains(l.Disabled, name) {
		return false
	}
	return slices.ContainsFunc(l.Tools, func(decl ai.ToolDecl) bool { return decl.Name == name })
}

func (l Loadout) clone() Loadout {
	return Loadout{
		Sections: append([]Section(nil), l.Sections...),
		Tools:    append([]ai.ToolDecl(nil), l.Tools...),
		Disabled: append([]string(nil), l.Disabled...),
	}
}

// LoadoutBody is the body of a KindLoadout step: either the full loadout or
// a difference from the previous one.
type LoadoutBody struct {
	Full          bool          `json:"full,omitempty"`
	Sections      []Section     `json:"sections,omitempty"`      // diff: added or changed; empty Text = removed
	Tools         []ai.ToolDecl `json:"tools,omitempty"`         // diff: added or changed (and callable)
	DisabledTools []string      `json:"disabledTools,omitempty"` // diff: declaration kept, no longer callable
	EnabledTools  []string      `json:"enabledTools,omitempty"`  // diff: disabled declaration callable again
	RemovedTools  []string      `json:"removedTools,omitempty"`  // diff: declaration removed (no longer written)
}

// ConfigBody is the body of a KindConfig step. Empty fields are unchanged.
type ConfigBody struct {
	Model    string      `json:"model,omitempty"`
	Thinking ai.Thinking `json:"thinking,omitempty"`
	Section  *Section    `json:"section,omitempty"` // empty Text = remove
	Enable   []string    `json:"enable,omitempty"`
	Disable  []string    `json:"disable,omitempty"`
}

// ToolStartedBody is the body of a KindToolStarted step.
type ToolStartedBody struct {
	CallID string          `json:"callId"`
	Args   json.RawMessage `json:"args,omitempty"` // effective arguments after gates
}

// SuspendBody is the body of a KindSuspend step.
type SuspendBody struct {
	CallID string          `json:"callId"`
	Layer  string          `json:"layer"` // gate name, or "tool"
	Args   json.RawMessage `json:"args,omitempty"`
	Reason string          `json:"reason,omitempty"`
	Token  string          `json:"token,omitempty"`
	Detail json.RawMessage `json:"detail,omitempty"`
}

// ResumeBody is the body of a KindResume step.
type ResumeBody struct {
	CallID  string          `json:"callId"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// CompactionBody is the body of a KindCompaction step.
type CompactionBody struct {
	Summary     string          `json:"summary"`
	FirstKeptID string          `json:"firstKeptId,omitempty"` // empty: nothing kept
	Loadout     Loadout         `json:"loadout"`               // snapshot
	Usage       ai.Usage        `json:"usage"`
	Detail      json.RawMessage `json:"detail,omitempty"`
}

// ContextEditBody is the body of a KindContextEdit step.
type ContextEditBody struct {
	Target  string    `json:"target"`
	Omit    bool      `json:"omit,omitempty"`
	Replace []ai.Part `json:"replace,omitempty"`
}

// CustomBody is the body of KindCustom and KindCustomMessage steps.
type CustomBody struct {
	Type    string          `json:"type"`
	Data    json.RawMessage `json:"data,omitempty"`
	Content []ai.Part       `json:"content,omitempty"` // KindCustomMessage
	// Usage is left out when zero, so bodies without it keep the bytes,
	// and so the IDs, they had before the field was added.
	Usage ai.Usage `json:"usage,omitzero"`
}

// SettledBody is the body of a KindSettled step.
type SettledBody struct {
	Reason string `json:"reason"`
	Error  string `json:"error,omitempty"`
}

// stepID derives a step ID from its parent, kind and body. IDs are content
// addressed so that re-running the same step after a crash is idempotent
// and different children of the same parent never collide.
func stepID(parentID string, kind StepKind, body []byte) string {
	hash := sha256.New()
	hash.Write([]byte(parentID))
	hash.Write([]byte{0})
	hash.Write([]byte(kind))
	hash.Write([]byte{0})
	hash.Write(body)
	return hex.EncodeToString(hash.Sum(nil)[:12])
}
