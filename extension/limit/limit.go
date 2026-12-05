// Package limit bounds a turn: its model calls, tool calls, tokens and
// cost, and how long a tool call may take.
//
// A turn that reaches a limit is not cut off mid-task. The next model call
// is the last one: the model is told to answer with what it has, and the
// call cannot use tools. The turn then ends with one of the Reason
// constants as the reason of the Done event:
//
//	sess, err := session.Open(ctx, store, head, assistant, limit.Limit{MaxModelCalls: 20, MaxTurnUSD: 1})
//	for ev, err := range sess.Run(ctx) {
//		...
//		if ev.Kind == agent.EventDone && ev.Reason == limit.ReasonModelCalls {
//			// the answer is the best the model could do within the limit
//		}
//	}
//
// Every count is read from the Path (State.Turn and State.Usage), never
// kept in memory, so the limits hold across restarts and the decisions are
// the same when a crashed turn is recovered.
//
// # Without session
//
// A turn executor, which runs agent.Loop itself (design doc chapter 3),
// uses a Budget instead: it counts the facts the executor's Commit records,
// and provides the model middleware, the gate and the AfterIteration
// decision Limit installs; Limit.ToolMiddleware bounds the tool calls.
//
//	l := limit.Limit{MaxModelCalls: 20, MaxTurnUSD: 1, ToolTimeout: time.Minute}
//	budget, err := limit.NewBudget(l, usageBeforeTurn) // one per turn
//	exec, err := agent.NewExecutor(tools,
//		[]agent.NamedGate{{Name: limit.Name, Fn: budget.Gate}}, // before gates that ask the user
//		[]agent.ToolMiddleware{l.ToolMiddleware()})
//
//	// in its Commit, once the fact is recorded:
//	budget.Record(fact)
//
//	// in its agent.Hooks:
//	func (h *hooks) PrepareModel(ctx context.Context, _ error) (agent.Prepared, error) {
//		return agent.Prepared{Request: req, Model: agent.ChainModel(model.Stream, h.budget.ModelMiddleware())}, nil
//	}
//	func (h *hooks) AfterIteration(ctx context.Context, it agent.Iteration) (agent.Control, error) {
//		return h.budget.Decide(), nil
//	}
//
// The turn ends with Outcome.Reason set to the limit's Reason; a turn whose
// conversation budget was spent before it fails (agent.StatusFailed) with
// an Outcome.Err wrapping ErrExhausted.
package limit

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"time"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/session"
)

// Name is the extension name.
const Name = "limit"

// Reasons a turn ends with after its last model call.
const (
	ReasonModelCalls = "model_call_limit"
	ReasonToolCalls  = "tool_call_limit"
	ReasonTokens     = "token_limit"
	ReasonCost       = "cost_limit"
)

// ErrExhausted is the model error of a turn that starts with the
// conversation's budget (MaxTokens, MaxUSD) already spent: the model is not
// called at all. The run reports it as the Err of its Done event, with
// session.ReasonError.
var ErrExhausted = errors.New("limit: conversation budget exhausted")

// DefaultFinalPrompt tells the model its last call has come.
const DefaultFinalPrompt = "You have reached the limit of this turn and can no longer use tools. " +
	"Answer now with what you have found so far, and say what is left undone."

// LastCall is how the last model call of a turn is kept from using tools.
// The zero value is LastCallToolChoiceNone.
type LastCall int

// Ways of making the last call.
const (
	// LastCallToolChoiceNone keeps the tool declarations, so the prompt
	// cache stays valid (design doc 7.1), and asks for no tool call
	// (ai.ToolChoiceNone).
	LastCallToolChoiceNone LastCall = iota
	// LastCallRemoveTools sends the call without tools and without a tool
	// choice, for a model or an upstream that ignores or rejects
	// ai.ToolChoiceNone. The cached prefix that includes the tool
	// declarations is lost for that call, and the model or upstream must
	// accept a history with tool calls and results but no tool
	// declarations: the Bedrock adapter renders them as text, other
	// adapters send them as they are, which some APIs reject.
	LastCallRemoveTools
)

// Limit is the extension that bounds every turn. A zero field sets no
// limit.
//
// A model call is the last one when it would be the MaxModelCalls-th of
// the turn, or when the tool calls, tokens or cost have reached their
// limit. LastCall says how that call is kept from using tools: by default
// it keeps the tool declarations, so the prompt cache stays valid (design
// doc 7.1), but asks for no tool call (ai.ToolChoiceNone). Tool calls it
// makes anyway (Bedrock cannot forbid them) are blocked, and the turn ends
// with the reason of the limit, even if a later hook asks to continue.
//
// The budget may be exceeded by the last call: a turn that spent its
// budget still gets one answer without tools, since ending it without one
// would waste what it spent. A conversation whose budget was already spent
// before the turn started gets no call: the turn fails with ErrExhausted.
//
// Auxiliary model calls (session.AuxModel), such as a compaction summary,
// pass unchanged, even when the next call of the turn is its last: that
// call may need the compaction to fit its context. When the conversation's
// budget was spent before the turn started, they fail with ErrExhausted
// too, since the turn gets no call to spend them on.
//
// A Resume starts a new turn (session.TurnStats), so the turn limits start
// again. The kernel's circuit breaker (Builder.SetMaxIterations, model
// calls per Run) still applies: Limit does not change it, since the last
// call to SetMaxIterations wins and would override the application's.
// Keep it above MaxModelCalls, or the breaker ends the turn first, with
// no final answer.
//
// Register Limit before gates that ask the user (approval), so that a call
// over the limit is blocked instead of asked about, and before extensions
// whose AfterIteration hooks write steps, so that a crash cannot lose its
// End (design doc 6.1), and so that the usage they record (Compact,
// AppendCustom) counts toward the next call instead of ending the turn after
// a call that was not told it was the last.
type Limit struct {
	// MaxModelCalls is the number of model calls in a turn; the last one
	// cannot use tools.
	MaxModelCalls int
	// MaxToolCalls is the number of tool calls in a turn. Calls past it are
	// blocked with an error result, and the next model call is the last.
	// Nested calls (agent.ExecuteTool) are part of the call that makes
	// them and do not count; ToolTimeout bounds them.
	MaxToolCalls int
	// MaxTurnTokens and MaxTurnUSD bound the usage of a turn
	// (State.Turn.Usage); MaxTokens and MaxUSD bound the whole
	// conversation (State.Usage). Tokens are the input, cached or not, and
	// the output of every model call (ai.Usage.ContextTokens), plus what
	// tools, compaction and custom steps (session.AppendCustom) report.
	MaxTurnTokens int
	MaxTurnUSD    float64
	MaxTokens     int
	MaxUSD        float64
	// ToolTimeout bounds each tool call, nested calls included, by
	// cancelling its context; tools must honor it. A call that fails after
	// the timeout gets an error result saying so, ambiguous
	// (agent.IsAmbiguous) unless the tool is ReadOnly: a call cut short may
	// or may not have taken effect.
	ToolTimeout time.Duration
	// FinalPrompt is added, transiently, to the last model call. Default:
	// DefaultFinalPrompt.
	FinalPrompt string
	// LastCall is how the last model call is kept from using tools.
	LastCall LastCall
}

var _ session.Extension = Limit{}

// Name implements the optional extension name.
func (Limit) Name() string { return Name }

// Install implements session.Extension. It fails on a negative limit or
// an unknown LastCall.
func (l Limit) Install(b *session.Builder) error {
	if err := l.validate(); err != nil {
		return err
	}
	b.WrapModel(l.modelMiddleware(func(ctx context.Context) spent {
		return spentNow(session.StateFrom(ctx))
	}))
	b.ToolGate(l.gate)
	b.AfterIteration(l.endIfReached)
	if l.ToolTimeout > 0 {
		b.WrapTool(l.ToolMiddleware())
	}
	return nil
}

func (l Limit) validate() error {
	hasNegativeCount := l.MaxModelCalls < 0 || l.MaxToolCalls < 0 || l.MaxTurnTokens < 0 || l.MaxTokens < 0
	hasNegativeCost := l.MaxTurnUSD < 0 || l.MaxUSD < 0
	hasNegativeTimeout := l.ToolTimeout < 0
	if hasNegativeCount || hasNegativeCost || hasNegativeTimeout {
		return errors.New("limit: negative limit")
	}
	if l.LastCall != LastCallToolChoiceNone && l.LastCall != LastCallRemoveTools {
		return fmt.Errorf("limit: unknown last call %d", l.LastCall)
	}
	return nil
}

func (l Limit) endIfReached(ctx context.Context, it session.Iteration) []session.Command {
	st := session.StateFrom(ctx)
	if st.Turn.ModelCalls == 0 {
		return nil // the call was made in an earlier turn; a Resume started this one
	}
	if reason := l.reached(spentBeforeCall(st, it.Assistant)); reason != "" {
		return []session.Command{session.End{Reason: reason}}
	}
	return nil
}

// modelMiddleware decides from what spentFrom says the turn has spent when
// a call starts: the State for session, the counts for a Budget.
func (l Limit) modelMiddleware(spentFrom func(context.Context) spent) agent.ModelMiddleware {
	return func(next agent.ModelFunc) agent.ModelFunc {
		return func(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
			s := spentFrom(ctx)
			if reason := l.exhaustedBeforeTurn(s); reason != "" {
				return agent.ModelError(fmt.Errorf("%w (%s)", ErrExhausted, reason))
			}
			isAuxiliary := agent.StepFrom(ctx).Purpose != ""
			if isAuxiliary || l.reached(s) == "" {
				return next(ctx, req)
			}
			return next(ctx, l.lastCallRequest(req))
		}
	}
}

func (l Limit) lastCallRequest(req ai.ChatRequest) ai.ChatRequest {
	switch {
	case l.LastCall == LastCallRemoveTools:
		req.Tools, req.ToolChoice = nil, ai.ToolChoice{}
	case len(req.Tools) > 0: // some APIs reject a tool choice without tools
		req.ToolChoice = ai.ToolChoice{Mode: ai.ToolChoiceNone}
	}
	return req.AppendContext(cmp.Or(l.FinalPrompt, DefaultFinalPrompt))
}

func (l Limit) gate(ctx context.Context, call agent.Call) agent.Verdict {
	st := session.StateFrom(ctx)
	msg, at := assistantOf(st, call.ID)
	if at < 0 {
		return agent.Allow() // a nested call: its outer call was counted
	}
	if st.Turn.ModelCalls > 0 { // the call was made in this turn
		if reason := l.reached(spentBeforeCall(st, msg)); reason != "" {
			return blockLastCall(reason)
		}
	}
	if l.MaxToolCalls > 0 && callsBefore(st, msg, at, call.ID) >= l.MaxToolCalls {
		return l.blockToolCalls()
	}
	return agent.Allow()
}

func blockLastCall(reason string) agent.Verdict {
	return agent.Block("Tool call blocked: this turn has reached its limit (" + reason + "). " +
		"Answer with what you have.")
}

func (l Limit) blockToolCalls() agent.Verdict {
	return agent.Block(fmt.Sprintf("Tool call blocked: the limit of %d tool calls in this turn is reached. "+
		"Answer with what you have.", l.MaxToolCalls))
}

// callsBefore returns how many tool calls of the turn come before the call
// id of msg (Messages[at]): the results recorded in the turn, and the
// earlier calls of msg still without one. Gates run again for calls without
// a result (recovery, Resume), so a call never counts itself and the answer
// does not depend on how much of the batch was recorded.
func callsBefore(st session.State, msg ai.Message, at int, id string) int {
	results := recordedAfter(st, at)
	n := st.Turn.ToolCalls
	for _, c := range msg.ToolCalls() {
		if c.ID == id {
			break
		}
		isRecorded := slices.ContainsFunc(results, func(m ai.Message) bool { return m.ToolCallID == c.ID })
		if !isRecorded {
			n++
		}
	}
	return n
}

var errToolTimeout = errors.New("limit: tool call timed out")

// ToolMiddleware is the tool middleware Install registers: it bounds each
// tool call, nested calls included, by ToolTimeout, as that field
// describes. With a zero ToolTimeout it passes calls unchanged. It needs no
// session.
func (l Limit) ToolMiddleware() agent.ToolMiddleware {
	if l.ToolTimeout <= 0 {
		return func(next agent.ToolFunc) agent.ToolFunc { return next }
	}
	return l.wrapToolTimeout
}

func (l Limit) wrapToolTimeout(next agent.ToolFunc) agent.ToolFunc {
	return func(ctx context.Context, call agent.Call) agent.Result {
		callCtx, cancel := context.WithTimeoutCause(ctx, l.ToolTimeout, errToolTimeout)
		defer cancel()
		res := next(callCtx, call)
		hasTimedOut := res.IsError && res.Suspend == nil && errors.Is(context.Cause(callCtx), errToolTimeout)
		if !hasTimedOut {
			return res
		}
		msg := fmt.Sprintf("%s timed out after %s", call.Name, l.ToolTimeout)
		out := agent.ErrorResult(msg)
		if !call.Spec.Annotations.ReadOnly || agent.IsAmbiguous(res) {
			out = agent.ResultFromError(fmt.Errorf("%s; it may or may not have taken effect (%w)",
				msg, agent.ErrOutcomeUnknown))
		}
		out.Usage = res.Usage
		return out
	}
}

// spent is what the limits are checked against.
type spent struct {
	modelCalls, toolCalls int
	turn, total           ai.Usage
	earlier               ai.Usage // the conversation's before the turn
}

func spentNow(st session.State) spent {
	return spent{
		modelCalls: st.Turn.ModelCalls,
		toolCalls:  st.Turn.ToolCalls,
		turn:       st.Turn.Usage,
		total:      st.Usage,
		earlier:    subtractUsage(st.Usage, st.Turn.Usage),
	}
}

// spentBeforeCall returns what the turn had spent when the model was called
// for msg, the last assistant message of the turn: since then only msg and
// the results of its calls were recorded, as long as the AfterIteration
// hooks that record usage run after Limit's.
func spentBeforeCall(st session.State, msg ai.Message) spent {
	s := spentNow(st)
	s.modelCalls--
	var since ai.Usage
	if msg.Usage != nil {
		since = *msg.Usage
	}
	if calls := msg.ToolCalls(); len(calls) > 0 {
		if _, i := assistantOf(st, calls[0].ID); i >= 0 {
			for _, u := range resultsAfter(st, i) {
				s.toolCalls--
				if u != nil {
					since = since.Add(*u)
				}
			}
		}
	}
	s.turn, s.total = subtractUsage(s.turn, since), subtractUsage(s.total, since)
	return s
}

// reached returns the reason the next model call of a turn that spent s is
// its last, or "" if it is not.
func (l Limit) reached(s spent) string {
	switch {
	case l.MaxModelCalls > 0 && s.modelCalls+1 >= l.MaxModelCalls:
		return ReasonModelCalls
	case l.MaxToolCalls > 0 && s.toolCalls >= l.MaxToolCalls:
		return ReasonToolCalls
	case l.MaxTurnTokens > 0 && s.turn.ContextTokens() >= l.MaxTurnTokens,
		l.MaxTokens > 0 && s.total.ContextTokens() >= l.MaxTokens:
		return ReasonTokens
	case l.MaxTurnUSD > 0 && s.turn.CostUSD >= l.MaxTurnUSD,
		l.MaxUSD > 0 && s.total.CostUSD >= l.MaxUSD:
		return ReasonCost
	}
	return ""
}

// exhaustedBeforeTurn returns the reason the conversation's budget was
// spent before the current turn started, or "".
func (l Limit) exhaustedBeforeTurn(s spent) string {
	switch {
	case l.MaxTokens > 0 && s.earlier.ContextTokens() >= l.MaxTokens:
		return ReasonTokens
	case l.MaxUSD > 0 && s.earlier.CostUSD >= l.MaxUSD:
		return ReasonCost
	}
	return ""
}

// assistantOf returns the assistant message of st.Messages with the tool
// call id, and its index; -1 if there is none (a nested call).
func assistantOf(st session.State, id string) (ai.Message, int) {
	for i, msg := range slices.Backward(st.Messages) {
		if msg.Role != ai.RoleAssistant {
			continue
		}
		// The parts, not ToolCalls: a nested call is looked for in every
		// message, and ToolCalls allocates a slice for each.
		for _, p := range msg.Content {
			isCall := p.Type == ai.PartToolCall && p.ToolCall != nil
			if isCall && p.ToolCall.ID == id {
				return msg, i
			}
		}
	}
	return ai.Message{}, -1
}

// resultsAfter returns the usage (nil if none) of the recorded results of
// the calls of st.Messages[at], by call ID. The context places the results
// right after their calls; their usage is only in State.ToolResults, where
// the last result with an ID is the newest (IDs may repeat across
// messages).
func resultsAfter(st session.State, at int) map[string]*ai.Usage {
	out := map[string]*ai.Usage{}
	for _, m := range recordedAfter(st, at) {
		out[m.ToolCallID] = nil
	}
	if len(out) == 0 {
		return out
	}
	found := map[string]bool{}
	for _, r := range slices.Backward(st.ToolResults()) {
		if _, ok := out[r.CallID]; ok && !found[r.CallID] {
			out[r.CallID], found[r.CallID] = r.Result.Usage, true
		}
	}
	return out
}

// recordedAfter returns the results of the calls of st.Messages[at] that
// are recorded: the context places them right after their calls.
func recordedAfter(st session.State, at int) []ai.Message {
	after := st.Messages[at+1:]
	n := slices.IndexFunc(after, func(m ai.Message) bool { return m.Role != ai.RoleTool })
	if n < 0 {
		n = len(after)
	}
	return after[:n]
}

func subtractUsage(a, b ai.Usage) ai.Usage {
	return ai.Usage{
		Input:          a.Input - b.Input,
		Output:         a.Output - b.Output,
		CacheRead:      a.CacheRead - b.CacheRead,
		CacheWrite:     a.CacheWrite - b.CacheWrite,
		Reasoning:      a.Reasoning - b.Reasoning,
		CacheWriteLong: a.CacheWriteLong - b.CacheWriteLong,
		CostUSD:        a.CostUSD - b.CostUSD,
	}
}
