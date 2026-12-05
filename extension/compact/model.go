package compact

import (
	"context"
	"fmt"
	"strings"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/session"
)

// Prompt is the system prompt of Model.
const Prompt = `You compact a conversation between a user and an AI agent so the agent can continue the work.
Write a structured summary that preserves: the user's goals and constraints, decisions made, important facts and
identifiers (file paths, names, numbers), what was done with which tools and the results, open problems, and the
next steps. Be concise. Do not invent anything. Output only the summary.`

const (
	toolResultChars  = 2000 // characters kept per tool result
	maxSummaryTokens = 4096
)

// Model returns a Func that summarizes with m, instructed by
// Prompt; nil when m is nil, so Compactor.Install reports it. In a session
// m is called through its model middleware (session.AuxModel with
// Purpose), so do not wrap m in what the session's middleware already
// does. For another prompt or format, write a Func; Transcript renders the
// messages.
func Model(m ai.ChatModel) Func {
	if m == nil {
		return nil
	}
	return func(ctx context.Context, req Request) (Summary, error) {
		text, usage, err := ai.Complete(ctx, session.AuxModel(ctx, Purpose, m), ai.ChatRequest{
			Messages:   []ai.Message{ai.SystemText(Prompt), ai.UserText(userPrompt(req))},
			MaxTokens:  maxSummaryTokens,
			ToolChoice: ai.ToolChoice{Mode: ai.ToolChoiceNone},
		})
		if err != nil {
			return Summary{Usage: usage}, err
		}
		return Summary{Text: strings.TrimSpace(text), Usage: usage}, nil
	}
}

// userPrompt is the user message of Model: what to summarize and how.
func userPrompt(req Request) string {
	var b strings.Builder
	if req.Previous != "" {
		b.WriteString("<previous-summary>\n")
		b.WriteString(req.Previous)
		b.WriteString("\n</previous-summary>\n\n")
	}
	b.WriteString("<conversation>\n")
	b.WriteString(Transcript(req.Messages, toolResultChars))
	b.WriteString("</conversation>\n")
	if req.Instructions != "" {
		b.WriteString("\nAdditional instructions: ")
		b.WriteString(req.Instructions)
		b.WriteString("\n")
	}
	if req.Previous != "" {
		b.WriteString("\nUpdate the previous summary with the new conversation.")
	}
	return b.String()
}

// Transcript renders messages as plain text for summarization.
// Each tool result is cut to maxToolChars characters; 0 keeps it whole.
func Transcript(msgs []ai.Message, maxToolChars int) string {
	var b strings.Builder
	for _, m := range msgs {
		switch m.Role {
		case ai.RoleUser:
			fmt.Fprintf(&b, "[user]: %s\n", m.Text())
		case ai.RoleSystem:
			fmt.Fprintf(&b, "[system]: %s\n", m.Text())
		case ai.RoleAssistant:
			if t := m.Text(); t != "" {
				fmt.Fprintf(&b, "[assistant]: %s\n", t)
			}
			for _, c := range m.ToolCalls() {
				fmt.Fprintf(&b, "[assistant called %s]: %s\n", c.Name, c.Args)
			}
		case ai.RoleTool:
			t := m.Text()
			if head, isCut := firstRunes(t, maxToolChars); isCut {
				t = head + " …(truncated)"
			}
			status := "result"
			if m.IsError {
				status = "error"
			}
			fmt.Fprintf(&b, "[%s %s]: %s\n", m.ToolName, status, t)
		}
	}
	return b.String()
}

// firstRunes returns the first n runes of s, invalid bytes replaced as
// []rune does, and whether s has more; n <= 0 keeps s whole. It converts
// only the part it keeps: a tool result may be megabytes.
func firstRunes(s string, n int) (string, bool) {
	if n <= 0 {
		return s, false
	}
	var count int
	for i := range s {
		if count == n {
			return string([]rune(s[:i])), true
		}
		count++
	}
	return s, false
}
