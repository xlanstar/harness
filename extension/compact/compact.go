// Package compact compacts the context: a Compactor decides when to compact
// and where to cut, and asks its Func for the summary; the kernel checks and
// records the result (session.Compact). Model returns a Func that
// summarizes with a model, called through the session's model middleware;
// package structural has one that does not.
// A failed summary is recorded with the usage it was billed for, so
// State.Usage and the budgets built on it count it.
package compact

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/session"
)

// Request is what to summarize.
type Request struct {
	Messages     []ai.Message // the part being summarized
	Previous     string       // previous summary (iterative summaries)
	Instructions string       // from Now
}

// Summary is the output of a Func.
type Summary struct {
	Text   string
	Usage  ai.Usage
	Detail json.RawMessage
}

// Func summarizes the part of the conversation being compacted.
// Its context carries session.StateFrom and ModelInfoFrom, during a run
// and in Compactor.Now; a Func that calls a model should call it through
// session.AuxModel(ctx, Purpose, m), as Model does.
// On error, Summary.Usage still reports what was billed; the rest of the
// Summary is ignored.
type Func func(ctx context.Context, req Request) (Summary, error)

// CompactFunc is the former name of Func.
//
// Deprecated: Use Func.
//
//nolint:revive // exported: the old name is kept so existing callers still compile
type CompactFunc = Func

// Policy controls automatic compaction.
//
// Each setting is a token count, a fraction of the model's ContextWindow,
// or both. When both are set the smaller wins: the count caps large windows
// and the ratio scales small ones down. Ratios must be in [0, 1) and are
// ignored when the window is unknown.
type Policy struct {
	ReserveTokens int // compact when the context exceeds window − reserve
	// KeepRecentTokens is about how many recent tokens are kept verbatim.
	// With the prefix it must fit under window − reserve, or automatic
	// compaction does not run (it could not get under the threshold).
	KeepRecentTokens int
	ReserveRatio     float64 // ReserveTokens as a fraction of the window
	KeepRecentRatio  float64 // KeepRecentTokens as a fraction of the window
}

// DefaultPolicy is used when Policy is zero. The token counts are pi's;
// the ratios only lower them for windows under 100k tokens, where 20,000
// kept tokens would leave nothing to compact (a 32k window could not
// compact at all).
var DefaultPolicy = Policy{
	ReserveTokens:    16_384,
	KeepRecentTokens: 20_000,
	ReserveRatio:     0.2,
	KeepRecentRatio:  0.2,
}

func (p Policy) validate() error {
	for _, ratio := range []float64{p.ReserveRatio, p.KeepRecentRatio} {
		if !(ratio >= 0 && ratio < 1) {
			return fmt.Errorf("compact: policy ratio %v not in [0, 1)", ratio)
		}
	}
	return nil
}

// threshold is the context size above which automatic compaction runs, or
// 0 when the window is unknown.
func (p Policy) threshold(window int) int {
	if window <= 0 {
		return 0
	}
	return window - effectiveTokens(p.ReserveTokens, p.ReserveRatio, window)
}

func (p Policy) keepRecent(window int) int {
	return effectiveTokens(p.KeepRecentTokens, p.KeepRecentRatio, window)
}

func effectiveTokens(tokens int, ratio float64, window int) int {
	if ratio <= 0 || window <= 0 {
		return tokens
	}
	scaled := int(ratio * float64(window))
	if tokens <= 0 {
		return scaled
	}
	return min(tokens, scaled)
}

// Purpose is the agent.StepInfo.Purpose of the summary calls of Model,
// which tells them from the agent's calls in the session's model
// middleware.
const Purpose = "compact"

const (
	// FailedType is the type of the Custom step recording a failed
	// automatic compaction; its Data is a Failure and its Usage what the
	// summary was billed for. Automatic compaction does not run again in the
	// same turn, even after recovering from a crash.
	FailedType = "compact.failed"
	// ManualFailedType is the type of the Custom step recording a failed
	// Compactor.Now whose summary was billed; its Data is a Failure and its
	// Usage what was billed. Unlike FailedType it does not stop automatic
	// compaction.
	ManualFailedType = "compact.manual_failed"
)

// Failure is the Data of a FailedType or ManualFailedType step.
type Failure struct {
	Turn  string `json:"turn"` // session.TurnStats.StartID of the turn
	Error string `json:"error"`
}

var (
	errNoFunc           = errors.New("compact: Compactor.Compact is nil")
	errNothingToCompact = errors.New("compact: nothing to compact")
	errCannotHelp       = errors.New("compact: compaction would not bring the context under ContextWindow − ReserveTokens: " +
		"the kept KeepRecentTokens and the prefix exceed it")
)

// Compactor is an extension that compacts the context before a model call
// when the context nears the model's window, and once more when a call
// overflows it. Compact produces the summaries.
type Compactor struct {
	Compact   Func                                 // for example Model(m)
	Policy    Policy                               // zero: DefaultPolicy
	OnFailure func(ctx context.Context, err error) // optional: told when an automatic compaction fails
}

// Name implements the optional extension name.
func (Compactor) Name() string { return "compact" }

// Install implements session.Extension.
func (c Compactor) Install(b *session.Builder) error {
	if c.Compact == nil {
		return errNoFunc
	}
	if err := c.policy().validate(); err != nil {
		return err
	}
	b.BeforeModel(c.beforeModel)
	return nil
}

func (c Compactor) policy() Policy {
	if c.Policy == (Policy{}) {
		return DefaultPolicy
	}
	return c.Policy
}

func (c Compactor) beforeModel(ctx context.Context, p session.ModelPoint) []session.Command {
	st := p.State
	if len(st.Pending) > 0 {
		return nil
	}
	window := 0
	if info, ok := session.ModelInfoFrom(ctx); ok {
		window = info.ContextWindow
	}
	isRecovering := p.Overflow != nil // the one chance to recover from an overflow
	threshold := c.policy().threshold(window)
	isDue := threshold > 0 && st.ContextTokens() > threshold && !failedInTurn(st)
	if !isRecovering && !isDue {
		return nil
	}
	cmd, billed, err := c.plan(ctx, st, planOptions{window: window, threshold: threshold, isForced: isRecovering})
	if err != nil {
		if c.OnFailure != nil {
			c.OnFailure(ctx, err)
		}
		return []session.Command{failureCustom(FailedType, st, err, billed)}
	}
	if cmd == nil {
		return nil
	}
	return []session.Command{*cmd}
}

// Now compacts the conversation of sess at once, keeping the recent part
// the policy keeps. While idle the compaction is recorded before it
// returns; during a run it waits for the next model call and is dropped if
// another compaction gets there first. When the summary fails Now returns
// the error, after recording what a billed summary cost in a
// ManualFailedType step.
func (c Compactor) Now(ctx context.Context, sess *session.Session, instructions string) error {
	if c.Compact == nil {
		return errNoFunc
	}
	// The session's context lets the summary call go through its model
	// middleware even while idle.
	planCtx := sess.Context(ctx)
	st := session.StateFrom(planCtx)
	if len(st.Pending) > 0 {
		return session.ErrPending
	}
	window := 0
	if info, ok := session.ModelInfoFrom(planCtx); ok {
		window = info.ContextWindow
	}
	cmd, billed, err := c.plan(planCtx, st, planOptions{window: window, instructions: instructions, isForced: true})
	if err != nil {
		if billed.IsZero() {
			return err
		}
		return errors.Join(err, sess.Do(ctx, failureCustom(ManualFailedType, st, err, billed)))
	}
	return sess.Do(ctx, *cmd)
}

// failureCustom records a failed compaction and what its summary was
// billed for.
func failureCustom(customType string, st session.State, err error, billed ai.Usage) session.AppendCustom {
	data, _ := json.Marshal(Failure{Turn: st.Turn.StartID, Error: err.Error()})
	return session.AppendCustom{Type: customType, Data: data, Usage: billed}
}

// failedInTurn reports whether an automatic compaction already failed in
// the current turn.
func failedInTurn(st session.State) bool {
	for _, data := range st.Custom(FailedType) {
		var failure Failure
		if json.Unmarshal(data, &failure) == nil && failure.Turn == st.Turn.StartID {
			return true
		}
	}
	return false
}

// planOptions are the inputs of plan besides the State.
type planOptions struct {
	window       int // the model's context window; 0 when unknown
	threshold    int // see Policy.threshold
	instructions string
	isForced     bool // manual and overflow compaction: compact whenever possible
}

// plan chooses the cut and summarizes. Unless forced it returns nil if
// everything fits in KeepRecentTokens, and fails if compacting could not
// bring the context under threshold. On error, billed is what a failed
// summary was billed for.
func (c Compactor) plan(
	ctx context.Context,
	st session.State,
	opts planOptions,
) (cmd *session.Compact, billed ai.Usage, err error) {
	conversation := st.Conversation()
	cut := keepRecentCut(conversation, c.policy().keepRecent(opts.window))
	if cut == 0 {
		if !opts.isForced {
			return nil, ai.Usage{}, nil
		}
		cut = lastValidCut(conversation)
		if cut == 0 {
			cut = len(conversation)
		}
	}
	if cut == 0 {
		return nil, ai.Usage{}, errNothingToCompact
	}
	if !opts.isForced && !helps(st, conversation[:cut], opts.threshold) {
		return nil, ai.Usage{}, errCannotHelp
	}
	req := Request{Previous: st.Summary(), Instructions: opts.instructions}
	for _, e := range conversation[:cut] {
		if !e.Omitted {
			req.Messages = append(req.Messages, e.Message)
		}
	}
	summary, err := safeCompact(ctx, c.Compact, req)
	if err != nil {
		return nil, summary.Usage, err
	}
	if strings.TrimSpace(summary.Text) == "" {
		return nil, summary.Usage, errors.New("compact: empty summary")
	}
	cmd = &session.Compact{
		Base:    st.CompactionID(),
		Summary: summary.Text,
		Usage:   summary.Usage,
		Detail:  summary.Detail,
	}
	if cut < len(conversation) {
		cmd.FirstKeptID = conversation[cut].StepID
	}
	return cmd, ai.Usage{}, nil
}

// helps reports whether summarizing the given entries brings the estimated
// context under threshold. When the prefix and the kept messages alone
// exceed it, compacting again at every iteration would summarize a little
// each time without ever getting under it.
func helps(st session.State, summarized []session.ContextEntry, threshold int) bool {
	if threshold <= 0 {
		return true
	}
	tokens := ai.EstimateTokens(ai.ChatRequest{Tools: st.Loadout().Tools})
	for _, msg := range st.Messages {
		tokens += ai.EstimateMessageTokens(msg)
	}
	for _, e := range summarized {
		if !e.Omitted {
			tokens -= ai.EstimateMessageTokens(e.Message)
		}
	}
	return tokens <= threshold
}

// keepRecentCut returns the index of the first kept entry: walking back
// from the end until keepTokens are covered, never starting on a tool
// result.
func keepRecentCut(entries []session.ContextEntry, keepTokens int) int {
	cut, keptTokens := len(entries), 0
	for cut > 0 && keptTokens < keepTokens {
		cut--
		if !entries[cut].Omitted {
			keptTokens += ai.EstimateMessageTokens(entries[cut].Message)
		}
	}
	for cut > 0 && cut < len(entries) && entries[cut].Message.Role == ai.RoleTool {
		cut--
	}
	return cut
}

// lastValidCut returns the last valid cut point after the first entry, or 0.
func lastValidCut(entries []session.ContextEntry) int {
	for i := len(entries) - 1; i > 0; i-- {
		if entries[i].Message.Role != ai.RoleTool {
			return i
		}
	}
	return 0
}

// safeCompact turns a panicking Func into an error: compaction
// failures are recorded as data, never crash the run. A panic reports no
// usage: the Func never returned it.
func safeCompact(ctx context.Context, compact Func, req Request) (summary Summary, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("compact: Func panicked: %v", recovered)
		}
	}()
	return compact(ctx, req)
}
