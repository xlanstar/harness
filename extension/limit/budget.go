package limit

import (
	"context"
	"slices"
	"sync"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
)

// Budget applies a Limit to a turn of a turn executor, which runs
// agent.Loop itself (design doc chapter 3): it is the part of Limit that
// needs no session. Where Limit reads the counts from the Path, a Budget
// counts the facts the executor records (Record) and the usage it reports
// otherwise (AddUsage); ModelMiddleware, Gate and Decide then decide from
// them as Limit does. Limit.ToolMiddleware bounds the tool calls.
//
// Use one Budget per turn. A run that continues the turn (agent.Start with
// a Batch or an Iteration) needs a Budget that has seen the turn's facts:
// keep it across a pause, or, in another process, rebuild it by passing
// the turn's recorded facts to Record in order, with AddUsage where the
// usage was added; the decisions are then the same. A Budget that has not
// seen a batch's assistant message does not bound that batch (its Gate
// lets the calls run), and Decide does not end an iteration whose model
// call it has not seen.
//
// As with Limit and SetMaxIterations, keep Loop.MaxIterations above
// MaxModelCalls, or the Loop ends the turn first, with no final answer.
//
// A Budget is safe for concurrent use: auxiliary model calls and nested
// gates run during tool calls.
type Budget struct {
	limit   Limit
	earlier ai.Usage

	mu         sync.Mutex
	modelCalls int
	toolCalls  int
	turnUsage  ai.Usage
	// lastCallReason is set when the latest recorded model call was a last
	// call: what reached returned for the counts before it.
	lastCallReason  string
	latestCalls     []ai.ToolCall
	latestHasResult []bool // by Fact.Index, which positions a call even where IDs repeat
}

// NewBudget returns a Budget for one turn under l. earlier is the usage of
// the conversation before the turn, which MaxTokens and MaxUSD bound
// together with the turn's; zero when the executor does not track it. It
// fails on a negative limit or an unknown LastCall, as Install does.
func NewBudget(l Limit, earlier ai.Usage) (*Budget, error) {
	if err := l.validate(); err != nil {
		return nil, err
	}
	return &Budget{limit: l, earlier: earlier}, nil
}

// Record counts f, a fact the executor's Commit has recorded: call it from
// Commit once f is recorded, so that the counts are those of the record,
// as session's are those of the Path. An assistant message is a model call
// (aborted and failed ones too), a tool result is a tool call, and both
// add their usage; other facts count for nothing.
func (b *Budget) Record(f agent.Fact) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch f.Kind {
	case agent.FactAssistant:
		// Deciding from the counts before the message, not from what the
		// middleware saw, makes recording the same facts again give the
		// same decisions, as recovery does for session.
		b.lastCallReason = b.limit.reached(b.spentLocked())
		b.modelCalls++
		if f.Message.Usage != nil {
			b.turnUsage = b.turnUsage.Add(*f.Message.Usage)
		}
		b.latestCalls = f.Message.ToolCalls()
		b.latestHasResult = make([]bool, len(b.latestCalls))
	case agent.FactToolResult:
		b.toolCalls++
		if f.Usage != nil {
			b.turnUsage = b.turnUsage.Add(*f.Usage)
		}
		if f.Index < len(b.latestCalls) && b.latestCalls[f.Index].ID == f.CallID {
			b.latestHasResult[f.Index] = true
		}
	}
}

// AddUsage adds usage the turn spent outside its facts, which session
// would record in Compaction or custom steps: the executor's own auxiliary
// model calls, or what its tools bill elsewhere. It counts toward the next
// model call. Only the executor can know it, so the limits are only as
// complete as what it adds.
func (b *Budget) AddUsage(u ai.Usage) {
	b.mu.Lock()
	b.turnUsage = b.turnUsage.Add(u)
	b.mu.Unlock()
}

// ModelMiddleware is the model middleware of Limit. Once a limit is
// reached, the next model call is the last one: it gets FinalPrompt and is
// kept from using tools as LastCall says. When the conversation's budget
// (MaxTokens, MaxUSD) was spent before the turn, every call fails with
// ErrExhausted without reaching the model, so the turn fails. Auxiliary
// calls, whose agent.StepFrom(ctx).Purpose is set, are never made last
// calls: one may be what the last call needs to fit its context.
func (b *Budget) ModelMiddleware() agent.ModelMiddleware {
	return b.limit.modelMiddleware(func(context.Context) spent {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.spentLocked()
	})
}

// Gate is the gate of Limit, an agent.GateFunc: it blocks the calls a last
// call made, and the calls past MaxToolCalls, counting before each call
// the turn's results and the earlier calls of its message without one.
// Calls of no message Record saw, such as nested calls (agent.ExecuteTool),
// which belong to the call that makes them, pass. Register it under Name,
// before gates that ask the user, so that a call over the limit is blocked
// instead of asked about.
func (b *Budget) Gate(_ context.Context, call agent.Call) agent.Verdict {
	b.mu.Lock()
	defer b.mu.Unlock()
	at := slices.IndexFunc(b.latestCalls, func(c ai.ToolCall) bool { return c.ID == call.ID })
	if at < 0 {
		return agent.Allow()
	}
	if b.lastCallReason != "" {
		return blockLastCall(b.lastCallReason)
	}
	if b.limit.MaxToolCalls <= 0 {
		return agent.Allow()
	}
	before := b.toolCalls
	for _, hasResult := range b.latestHasResult[:at] {
		if !hasResult {
			before++
		}
	}
	if before >= b.limit.MaxToolCalls {
		return b.limit.blockToolCalls()
	}
	return agent.Allow()
}

// Decide is what Limit's AfterIteration decides: after an iteration whose
// model call was the last one, Control{End: true, Reason: the limit's
// Reason}; otherwise the zero Control. Let its End win over decisions to
// go on, as session does, or the turn continues past its last call.
func (b *Budget) Decide() agent.Control {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lastCallReason == "" {
		return agent.Control{}
	}
	return agent.Control{End: true, Reason: b.lastCallReason}
}

func (b *Budget) spentLocked() spent {
	return spent{
		modelCalls: b.modelCalls,
		toolCalls:  b.toolCalls,
		turn:       b.turnUsage,
		total:      b.earlier.Add(b.turnUsage),
		earlier:    b.earlier,
	}
}
