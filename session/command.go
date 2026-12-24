package session

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/xlanstar/harness/ai"
)

// Command is one operation on a Session. The set is closed: commands outside
// this package cannot be defined. Use AppendCustom to extend.
//
//sumtype:decl
type Command interface{ command() }

// Mode tells when a Send issued during a Run is written.
type Mode int

// Send modes.
const (
	ModePrompt   Mode = iota // idle: start a turn; during a Run: like ModeFollowUp
	ModeSteer                // during a Run: at safe point ② (after a batch of tools)
	ModeFollowUp             // during a Run: at safe point ③ (before settling)
)

// String returns the name of m: "prompt", "steer" or "follow_up", or
// "Mode(n)" for an unknown mode.
func (m Mode) String() string {
	switch m {
	case ModePrompt:
		return "prompt"
	case ModeSteer:
		return "steer"
	case ModeFollowUp:
		return "follow_up"
	}
	return "Mode(" + strconv.Itoa(int(m)) + ")"
}

func (m Mode) isKnown() bool { return m >= ModePrompt && m <= ModeFollowUp }

// MarshalText encodes m as its name (String). An unknown mode is an error,
// so whatever it encodes UnmarshalText decodes.
func (m Mode) MarshalText() ([]byte, error) {
	if !m.isKnown() {
		return nil, fmt.Errorf("session: unknown mode %d", m)
	}
	return []byte(m.String()), nil
}

// UnmarshalText decodes a mode name (String). Unknown text is an error.
func (m *Mode) UnmarshalText(text []byte) error {
	for mode := ModePrompt; mode <= ModeFollowUp; mode++ {
		if string(text) == mode.String() {
			*m = mode
			return nil
		}
	}
	return fmt.Errorf("session: unknown mode %q", text)
}

type (
	// Send writes a user message. It is idempotent by ID.
	Send struct {
		ID   string
		Msg  ai.Message
		Mode Mode
	}
	// Abort cancels the current Run immediately, recorded as
	// Settled{Reason: ReasonAborted, Error: AbortError{Reason}.Error()}.
	// From Do while no Run is in progress it returns ErrNotRunning;
	// attached by an OnInput hook to an idle Send it does nothing.
	//
	// Cancelling the ctx passed to Run with cause AbortError{Reason}
	// (context.WithCancelCause) is equivalent, and also works when the ctx
	// is cancelled before Run starts: an application can stop a run
	// without holding the *Session.
	Abort struct{ Reason string }
	// Resume answers a suspended call; the next Run re-enters the layer that
	// suspended with Payload.
	Resume struct {
		CallID  string
		Payload json.RawMessage
	}
	// SetModel changes the model ref and/or thinking (empty = unchanged).
	SetModel struct {
		Ref      string
		Thinking ai.Thinking
	}
	// SetSection sets an instruction section; empty Text removes it.
	SetSection struct{ Name, Text string }
	// SetTools enables or disables tools.
	SetTools struct{ Enable, Disable []string }
	// Compact replaces the conversation before FirstKeptID with Summary.
	// Extensions decide when to compact, where to cut and how to summarize
	// (see extension/compact); the kernel checks the result and records it
	// as a Compaction step.
	Compact struct {
		// Base is the compaction the summary builds on (State.CompactionID,
		// empty before the first one). A newer compaction makes it stale.
		Base string
		// FirstKeptID is the first entry of State.Conversation kept verbatim;
		// it must not be a tool result. Empty summarizes everything.
		FirstKeptID string
		Summary     string // must not be empty
		Usage       ai.Usage
		Detail      json.RawMessage
	}
	// EditContext omits or replaces a step's content in later projections.
	// The original stays in the Store.
	EditContext struct {
		Target  string
		Omit    bool
		Replace []ai.Part
	}
	// AppendCustom records extension data. Non-empty Content enters the
	// context as a user message.
	AppendCustom struct {
		Type    string
		Data    json.RawMessage
		Content []ai.Part
		// Usage is what the extension was billed for outside the agent
		// loop (for example a model call whose summary failed). It counts
		// in State.Usage, and in State.Turn.Usage when written within a
		// turn, as Compact.Usage does.
		Usage ai.Usage
	}
	// Continue calls the model again (AfterIteration / BeforeSettle only).
	Continue struct{}
	// End ends the turn (AfterIteration / BeforeSettle only).
	End struct{ Reason string }
)

func (Send) command()         { /* seals Command */ }
func (Abort) command()        { /* seals Command */ }
func (Resume) command()       { /* seals Command */ }
func (SetModel) command()     { /* seals Command */ }
func (SetSection) command()   { /* seals Command */ }
func (SetTools) command()     { /* seals Command */ }
func (Compact) command()      { /* seals Command */ }
func (EditContext) command()  { /* seals Command */ }
func (AppendCustom) command() { /* seals Command */ }
func (Continue) command()     { /* seals Command */ }
func (End) command()          { /* seals Command */ }

// origin is who issued a command.
type origin int

const (
	fromApp  origin = iota // Do
	fromHook               // returned by a hook, OnInput included
)

// point is a set of places where a command can be applied.
type point uint8

const (
	atIdle      point = 1 << iota
	atBeforeRun       // BeforeRun hooks
	atInput           // OnInput hooks
	atModel           // safe point ①
	atIteration       // AfterIteration hooks and safe point ②
	atSettle          // safe point ③ and BeforeSettle hooks

	anywhere = atIdle | atBeforeRun | atInput | atModel | atIteration | atSettle
)

// rule is a command's row of the table in docs/design.md §4.6: where it is
// applied when it comes from Do (idle, or the safe points a queued command
// waits for) and where hooks may return it. Zero means never.
type rule struct{ appPoints, hookPoints point }

func (r rule) allows(from origin, at point) bool {
	if from == fromHook {
		return r.hookPoints&at != 0
	}
	return r.appPoints&at != 0
}

func ruleOf(cmd Command) rule {
	switch c := cmd.(type) {
	case Send:
		if c.Mode == ModeSteer {
			return rule{appPoints: atIdle | atIteration | atSettle, hookPoints: anywhere}
		}
		return rule{appPoints: atIdle | atSettle, hookPoints: anywhere}
	case Compact:
		return rule{appPoints: atIdle | atModel, hookPoints: anywhere}
	case Resume:
		return rule{appPoints: anywhere}
	case Continue, End:
		return rule{hookPoints: atIteration | atSettle}
	case Abort, SetModel, SetSection, SetTools, EditContext, AppendCustom:
		return rule{appPoints: anywhere, hookPoints: anywhere}
	}
	return rule{}
}
