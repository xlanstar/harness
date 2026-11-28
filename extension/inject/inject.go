// Package inject adds context to every message the application sends: the
// current time, memories retrieved for the message, the state of the
// user's workspace.
//
// Inject asks its Sources for context on each message and writes what they
// return as one CustomMessage right after it:
//
//	session.Open(ctx, store, head, assistant, inject.Inject{Sources: []inject.Source{inject.Clock{}}})
//
// The context is durable: it is on the Path, so later requests, restarts
// and branches see what the model saw when it answered. It is appended
// after the message instead of put in a section, so the cached prefix of
// the context stays intact (docs/design.md §7.1). Context that should not
// stay, because it goes stale or is too large to keep, belongs in a
// WrapModel middleware instead.
//
// Inject uses the OnInput hook, so it covers messages sent while the
// session is idle and those sent during a Run (Steer and FollowUp). A Send
// returned by a hook skips OnInput and gets no context.
package inject

import (
	"cmp"
	"context"
	"fmt"
	"time"

	"github.com/futurenestit/harness/ai"
	"github.com/futurenestit/harness/session"
)

// DefaultType is the type of the CustomMessage steps when Inject.Type is
// empty.
const DefaultType = "inject"

// Source provides context for a message.
type Source interface {
	// Context returns the parts to add after msg, the user message as it
	// is written; none adds nothing. It runs on the path of Session.Do
	// (or at a safe point of the Run), so it should be fast and return
	// when ctx is done. session.StateFrom(ctx) is the conversation, with
	// or without msg: after a crash, msg is already on the Path.
	Context(ctx context.Context, msg ai.Message) ([]ai.Part, error)
}

// SourceFunc adapts a function to Source.
type SourceFunc func(ctx context.Context, msg ai.Message) ([]ai.Part, error)

// Context implements Source.
func (f SourceFunc) Context(ctx context.Context, msg ai.Message) ([]ai.Part, error) {
	return f(ctx, msg)
}

// Inject is the extension that adds the context of its Sources after every
// message the application sends.
//
// The parts of all Sources, in order, form one CustomMessage: one step and
// one message per input, which State.Custom(Type) counts. Install one
// Inject per session with all the sources: after a crash, a second one
// would not add its context back (see below), as the first one's context
// is then the last message.
//
// A Source that fails is skipped and the message is written anyway: context
// is an addition, not a reason to lose what the user sent.
//
// Register Inject after the extensions that rewrite or handle messages in
// OnInput (for example slash commands): it sees the message as rewritten
// by the hooks before it, and a later hook that handles the message keeps
// the message from being written but not the context.
//
// A crash after the message is written and before the context is loses the
// context. When the message is still the last one of the conversation, the
// next Run (Cause Recover) adds it; with deterministic sources the Path is
// then the same as without the crash. Otherwise, for example after another
// message was sent, it stays lost; that only changes what the model sees.
// The same check adds context when the application checks out a user
// message and runs from it, to get another answer.
type Inject struct {
	// Type is the type of the CustomMessage steps (default DefaultType),
	// for State.Custom and for UIs that show or hide the context.
	Type    string
	Sources []Source
	// OnError, if set, is called with the error of each Source that
	// failed, for example to log it.
	OnError func(ctx context.Context, err error)
}

var _ session.Extension = Inject{}

// Name implements the optional extension name.
func (Inject) Name() string { return "inject" }

// Install implements session.Extension.
func (i Inject) Install(b *session.Builder) error {
	if len(i.Sources) == 0 {
		return nil
	}
	b.OnInput(func(ctx context.Context, in session.Input) session.InputAction {
		return session.InputAction{Commands: i.commands(ctx, in.Msg)}
	})
	b.BeforeRun(func(ctx context.Context, run session.RunInfo) []session.Command {
		if run.Cause != session.CauseRecover {
			return nil
		}
		msg, ok := lastSent(run.State)
		if !ok {
			return nil
		}
		return i.commands(ctx, msg)
	})
	return nil
}

// commands returns nil when no source has context for msg.
func (i Inject) commands(ctx context.Context, msg ai.Message) []session.Command {
	var parts []ai.Part
	for n, src := range i.Sources {
		srcParts, err := src.Context(ctx, msg)
		if err != nil {
			if i.OnError != nil {
				i.OnError(ctx, fmt.Errorf("inject: source %d: %w", n, err))
			}
			continue
		}
		parts = append(parts, srcParts...)
	}
	if len(parts) == 0 {
		return nil
	}
	return []session.Command{session.AppendCustom{Type: cmp.Or(i.Type, DefaultType), Content: parts}}
}

// lastSent returns the last message of the conversation if it is one the
// application sent, with nothing after it. CustomMessages are user messages
// too, but only sent messages set LastUserText.
func lastSent(st session.State) (ai.Message, bool) {
	if len(st.Messages) == 0 {
		return ai.Message{}, false
	}
	msg := st.Messages[len(st.Messages)-1]
	if msg.Role != ai.RoleUser || msg.Text() != st.LastUserText() {
		return ai.Message{}, false
	}
	return msg, true
}

// Clock is a Source that tells the model the current time, which it cannot
// know otherwise: to date its answers and resolve "today" or "next week".
type Clock struct {
	// Layout formats the time (default time.RFC3339).
	Layout string
	// Location is the time zone (default UTC). The user's zone lets the
	// model talk about local time.
	Location *time.Location
	// Now returns the current time (default time.Now).
	Now func() time.Time
}

var _ Source = Clock{}

// Context implements Source.
func (c Clock) Context(context.Context, ai.Message) ([]ai.Part, error) {
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	loc := cmp.Or(c.Location, time.UTC)
	layout := cmp.Or(c.Layout, time.RFC3339)
	return []ai.Part{ai.TextPart("Current time: " + now().In(loc).Format(layout))}, nil
}
