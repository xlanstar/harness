package session

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/futurenestit/harness/agent"
	"github.com/futurenestit/harness/ai"
)

// The kernel only checks and records compactions (the Compact command).
// When to compact, where to cut and how to summarize are up to extensions,
// which see the state through Conversation, Summary, CompactionID and
// ContextTokens, and act in BeforeModel hooks (docs/design.md §4.9, §7.5).

// ContextEntry is a message of the conversation and the step that recorded it.
type ContextEntry struct {
	StepID  string
	Message ai.Message // as the model sees it: ContextEdit applied
	Omitted bool       // omitted by ContextEdit: not sent to the model
}

// Conversation returns what a Compact can summarize: the messages of the
// context in order, without the instructions (Loadout) and the summary of
// the last compaction. Compact.FirstKeptID is the StepID of one of them.
func (s State) Conversation() []ContextEntry {
	var conversation []ContextEntry
	for _, e := range s.entries {
		if e.kind == entryLoadout || e.kind == entrySummary {
			continue
		}
		msg, isVisible := renderEntry(e, s.contextEdits)
		conversation = append(conversation, ContextEntry{StepID: e.id, Message: msg, Omitted: !isVisible})
	}
	return conversation
}

// Summary returns the summary of the last compaction, or "".
func (s State) Summary() string { return s.summary }

// CompactionID returns the ID of the last Compaction step, or "" before
// the first one. A Compact passes it as Base.
func (s State) CompactionID() string { return s.compactionID }

// ContextTokens estimates the size of the context: the usage reported by
// the last assistant message plus an estimate of everything after it.
func (s State) ContextTokens() int {
	estimateFrom, tokens := 0, 0
	if s.usageAnchorID != "" {
		for i, e := range s.entries {
			if e.id == s.usageAnchorID && e.msg.Role == ai.RoleAssistant {
				estimateFrom, tokens = i+1, s.usageAnchorTokens
				break
			}
		}
	}
	if estimateFrom == 0 {
		tokens = ai.EstimateTokens(ai.ChatRequest{Tools: s.Loadout().Tools})
	}
	for _, e := range s.entries[estimateFrom:] {
		if msg, isVisible := renderEntry(e, s.contextEdits); isVisible {
			tokens += ai.EstimateMessageTokens(msg)
		}
	}
	return tokens
}

// compact checks c against the state and records it.
func (s *Session) compact(ctx context.Context, r *runner, c Compact) error {
	st := s.State()
	if len(st.Pending) > 0 {
		return ErrPending
	}
	if c.Base != st.compactionID {
		return fmt.Errorf("%w (built on %q, latest is %q)", ErrStaleCompaction, c.Base, st.compactionID)
	}
	conversation := st.Conversation()
	cut := len(conversation)
	if c.FirstKeptID != "" {
		cut = slices.IndexFunc(conversation, func(e ContextEntry) bool { return e.StepID == c.FirstKeptID })
		switch {
		case cut < 0:
			return fmt.Errorf("session: Compact: FirstKeptID %q is not in the conversation", c.FirstKeptID)
		case conversation[cut].Message.Role == ai.RoleTool:
			return fmt.Errorf("session: Compact: FirstKeptID %q is a tool result", c.FirstKeptID)
		}
	}
	if cut == 0 {
		return errors.New("session: Compact: nothing to summarize")
	}
	body := CompactionBody{
		Summary:     c.Summary,
		FirstKeptID: c.FirstKeptID,
		Loadout:     compactedLoadout(s.desiredLoadout(st, st.loadout)),
		Usage:       c.Usage,
		Detail:      c.Detail,
	}
	step, err := s.appendStep(ctx, r, KindCompaction, body)
	if err != nil {
		return err
	}
	if r != nil {
		r.emit(agent.Event{Kind: agent.Compacted, StepID: step.ID, StepKind: string(KindCompaction)})
	}
	return nil
}

// compactedLoadout is the Loadout snapshot of a compaction. Compaction
// rebuilds the prefix anyway, so pending Loadout changes are folded in
// (the caller passes the desired Loadout) and disabled declarations are
// dropped; declaration order is kept.
func compactedLoadout(loadout Loadout) Loadout {
	snapshot := Loadout{Sections: append([]Section(nil), loadout.Sections...)}
	for _, decl := range loadout.Tools {
		if !slices.Contains(loadout.Disabled, decl.Name) {
			snapshot.Tools = append(snapshot.Tools, decl)
		}
	}
	return snapshot
}
