// Package validate checks the replies a model ends a turn with: a reply
// cut at the output limit, and an empty reply.
//
// Providers report both as success, so without a check the turn ends with
// an unusable answer. Refusals, content filters and Anthropic's pause_turn
// are not covered here: the API adapters already report them as errors
// (ai.StopError).
//
//	session.Open(ctx, store, head, assistant, validate.Reply{MaxContinues: 2})
//
// When the check gives up, the turn ends with ReasonLength or ReasonEmpty
// as the reason of the Done event, so the application can tell the user.
// MaxContinues chooses what a cut reply does: 0, the default, ends the turn
// at once. A reply with tool calls is never checked: cut arguments already
// fail validation and the model sees the error.
//
// # Without session
//
// A turn executor, which runs agent.Loop itself (design doc chapter 3),
// calls Reply.Decide in its AfterIteration with the messages of its
// context, which end with the iteration's reply, applies the Decision to
// that context and returns its Control. An executor whose upstream treats
// such a turn as failed maps the Reason of the End to a failure itself.
//
//	// in its agent.Hooks, h.msgs being the messages PrepareModel sends and
//	// h.check a validate.Reply{MaxContinues: 2}:
//	func (h *hooks) AfterIteration(ctx context.Context, it agent.Iteration) (agent.Control, error) {
//		d := h.check.Decide(h.msgs)
//		if d.OmitReply {
//			h.msgs = h.msgs[:len(h.msgs)-1] // the reply: it has no tool calls
//		}
//		if d.Prompt != "" {
//			h.msgs = append(h.msgs, ai.UserText(d.Prompt))
//		}
//		return d.Control, nil
//	}
package validate

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/session"
)

// Reasons the turn ends with when the check gives up.
const (
	ReasonLength = "length" // the reply was cut at the output limit
	ReasonEmpty  = "empty"  // the replies were empty
)

// Types of the Custom steps that ask the model again.
const (
	ContinueType = "validate.continue"
	EmptyType    = "validate.empty"
)

// DefaultMaxEmpty is how many empty replies in a row are retried by
// default.
const DefaultMaxEmpty = 2

const (
	continuePrompt = "Your reply was cut off at the output limit. " +
		"Continue exactly where it stopped, without repeating anything."
	emptyPrompt = "Your last reply was empty. Continue: answer, or call a tool."
)

// Reply is the extension that checks the model's final replies.
//
// A reply cut at the output limit ends the turn with ReasonLength, or, up
// to MaxContinues times in a row, asks the model to continue it. The cut
// reply stays in the conversation, so the answer is the concatenation of
// the replies.
//
// An empty reply (no text and no tool call, for example only thinking) is
// omitted from the context with EditContext, as a reply that is only
// thinking is not valid history for every provider, and the model is asked
// again, up to MaxEmpty times in a row. Then the turn ends with ReasonEmpty
// and the last empty reply is kept: with only End, no crash point changes
// the outcome, while an EditContext before it could lose the End and one
// after it could be lost (design doc 6.1). For the same reason, register
// Reply before the other extensions whose AfterIteration hooks write steps
// (such as codemode.Tool and steer.Queue), and, since Reply writes steps
// too, after those that end the turn there (uncertain.Stop, limit.Limit).
//
// The counts come from the conversation itself (the prompts are Custom
// messages), so they survive restarts and start again after any other
// reply or user message.
type Reply struct {
	// MaxContinues is how many times in a row the model is asked to
	// continue a cut reply. 0 ends the turn at the first cut reply.
	MaxContinues int
	// MaxEmpty is how many empty replies in a row are retried (default 2;
	// negative: none).
	MaxEmpty int
}

var _ session.Extension = Reply{}

// Name implements the optional extension name.
func (Reply) Name() string { return "validate" }

// Install implements session.Extension.
func (r Reply) Install(b *session.Builder) error {
	b.AfterIteration(r.check)
	b.BeforeRun(func(_ context.Context, run session.RunInfo) []session.Command {
		return omitRetriedReply(run.State)
	})
	return nil
}

func (r Reply) check(ctx context.Context, it session.Iteration) []session.Command {
	d := r.Decide(session.StateFrom(ctx).Messages)
	switch {
	case d.Control.End:
		return []session.Command{session.End{Reason: d.Control.Reason}}
	case !d.Control.Continue:
		return nil
	case d.OmitReply:
		// The prompt is written first: once it is on the Path, a restart
		// calls the model, as Continue does, and BeforeRun writes the
		// EditContext if it is missing.
		return []session.Command{
			session.AppendCustom{
				Type:    EmptyType,
				Data:    agent.JSON(emptyRetry{Reply: it.AssistantID}),
				Content: agent.Text(d.Prompt),
			},
			session.EditContext{Target: it.AssistantID, Omit: true},
			session.Continue{},
		}
	}
	return []session.Command{
		session.AppendCustom{Type: ContinueType, Content: agent.Text(d.Prompt)},
		session.Continue{},
	}
}

// Decision is what to do after the model's reply, as Decide returns it.
type Decision struct {
	// Control is what an agent.Hooks AfterIteration returns: the zero
	// Control when the reply passes, End with ReasonLength or ReasonEmpty
	// when the check gives up, and Continue when the model is asked again.
	Control agent.Control
	// Prompt, set with Continue, is the text of the user message to add to
	// the context before the model is called again.
	Prompt string
	// OmitReply, set with the empty-reply Prompt, leaves the reply out of
	// the context from then on: a reply that is only thinking is not valid
	// history for every provider.
	OmitReply bool
}

// Decide checks the reply that msgs end with, as Install does after each
// iteration, and returns what to do. msgs is the model's context: the
// reply is its last assistant message, and the messages after it are
// ignored. A reply with tool calls, and msgs without an assistant message,
// pass.
//
// The counts come from msgs alone, so the decision is the same for a turn
// rebuilt from its record. A prompt Decide asked for is counted when msgs
// hold it as a user message whose text is exactly the Prompt, so add it
// verbatim (ai.UserText(d.Prompt)). A reply Decide omitted must be left out
// of msgs, or the empty replies are not seen as in a row and are retried
// without limit.
func (r Reply) Decide(msgs []ai.Message) Decision {
	last := lastAssistantIndex(msgs)
	if last < 0 {
		return Decision{}
	}
	reply := msgs[last]
	if len(reply.ToolCalls()) > 0 {
		return Decision{}
	}
	switch {
	case reply.StopReason == ai.StopLength:
		if cutInARow(msgs) > r.MaxContinues {
			return Decision{Control: agent.Control{End: true, Reason: ReasonLength}}
		}
		return Decision{Control: agent.Control{Continue: true}, Prompt: continuePrompt}
	case isEmpty(reply):
		if retriedInARow(msgs, last-1) >= r.maxEmpty() {
			return Decision{Control: agent.Control{End: true, Reason: ReasonEmpty}}
		}
		return Decision{Control: agent.Control{Continue: true}, Prompt: emptyPrompt, OmitReply: true}
	}
	return Decision{}
}

// omitRetriedReply returns the EditContext a crash between the empty-reply
// prompt and its EditContext lost: the empty reply is then still in the
// context, right before the prompt.
func omitRetriedReply(st session.State) []session.Command {
	msgs := st.Messages
	last := lastAssistantIndex(msgs)
	isRetryPending := last >= 0 && isEmpty(msgs[last]) && isPrompt(msgs[len(msgs)-1], emptyPrompt)
	if !isRetryPending {
		return nil
	}
	retries := st.Custom(EmptyType)
	if len(retries) == 0 {
		return nil
	}
	var lastRetry emptyRetry
	if json.Unmarshal(retries[len(retries)-1], &lastRetry) != nil || lastRetry.Reply == "" {
		return nil
	}
	return []session.Command{session.EditContext{Target: lastRetry.Reply, Omit: true}}
}

func (r Reply) maxEmpty() int {
	switch {
	case r.MaxEmpty < 0:
		return 0
	case r.MaxEmpty == 0:
		return DefaultMaxEmpty
	}
	return r.MaxEmpty
}

// emptyRetry is the Data of EmptyType steps.
type emptyRetry struct {
	Reply string `json:"reply"` // step ID of the empty reply
}

func isEmpty(msg ai.Message) bool {
	return strings.TrimSpace(msg.Text()) == "" && len(msg.ToolCalls()) == 0
}

func isPrompt(msg ai.Message, prompt string) bool {
	return msg.Role == ai.RoleUser && msg.Text() == prompt
}

// lastAssistantIndex returns the index of the last assistant message, or -1.
// Messages after it were added by AfterIteration hooks registered earlier.
func lastAssistantIndex(msgs []ai.Message) int {
	for i, m := range slices.Backward(msgs) {
		if m.Role == ai.RoleAssistant {
			return i
		}
	}
	return -1
}

// cutInARow counts the cut replies ending at the last reply, with only
// continue prompts between them.
func cutInARow(msgs []ai.Message) int {
	var n int
	for i := lastAssistantIndex(msgs); i >= 0; i-- {
		m := msgs[i]
		isCutReply := m.Role == ai.RoleAssistant && m.StopReason == ai.StopLength
		switch {
		case isCutReply && len(m.ToolCalls()) == 0:
			n++
		case isPrompt(m, continuePrompt):
		default:
			return n
		}
	}
	return n
}

// retriedInARow counts the empty-reply prompts ending at msgs[last]. The
// empty replies between them are omitted from the context.
func retriedInARow(msgs []ai.Message, last int) int {
	var n int
	for i := last; i >= 0 && isPrompt(msgs[i], emptyPrompt); i-- {
		n++
	}
	return n
}
