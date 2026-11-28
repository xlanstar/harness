package session

import (
	"slices"
	"strings"

	"github.com/futurenestit/harness/agent"
	"github.com/futurenestit/harness/ai"
)

func renderSections(sections []Section) string {
	var parts []string
	for _, section := range sections {
		if section.Text != "" {
			parts = append(parts, section.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// renderLoadoutDiff renders the part of a Loadout difference that the model
// reads in the conversation: changed sections and tools disabled or enabled
// again. Added or changed declarations are only in the tool list.
func renderLoadoutDiff(body LoadoutBody) string {
	var parts []string
	for _, section := range body.Sections {
		if section.Text == "" {
			parts = append(parts, "[instructions \""+section.Name+"\" no longer apply]")
		} else {
			parts = append(parts, section.Text)
		}
	}
	for _, name := range body.DisabledTools {
		parts = append(parts, "[tool \""+name+"\" is disabled; do not call it]")
	}
	for _, name := range body.EnabledTools {
		parts = append(parts, "[tool \""+name+"\" is available again]")
	}
	return strings.Join(parts, "\n\n")
}

// SummaryPrefix introduces the compaction summary in the context.
const SummaryPrefix = "The earlier part of this conversation was compacted into the following summary:"

func summaryMessage(text string) ai.Message {
	return ai.UserText(SummaryPrefix + "\n\n<summary>\n" + text + "\n</summary>")
}

// renderEntry applies the context edit of e, if any. Tool calls survive
// every edit so that each result keeps its call; isVisible is false when
// nothing is left.
func renderEntry(e entry, edits map[string]ContextEditBody) (msg ai.Message, isVisible bool) {
	msg = e.msg
	edit, isEdited := edits[e.id]
	if !isEdited {
		return msg, true
	}
	var toolCalls []ai.Part
	for _, part := range msg.Content {
		if part.Type == ai.PartToolCall {
			toolCalls = append(toolCalls, part)
		}
	}
	switch {
	case edit.Omit && msg.Role == ai.RoleTool:
		msg.Content = agent.Text("[omitted]")
	case edit.Omit && len(toolCalls) > 0:
		msg.Content = toolCalls
	case edit.Omit:
		return msg, false
	default:
		msg.Content = slices.Concat(edit.Replace, toolCalls)
	}
	return msg, true
}
