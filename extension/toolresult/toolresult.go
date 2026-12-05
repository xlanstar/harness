// Package toolresult limits large tool results and tells the model where the
// full output is.
//
// # Without session
//
// A turn executor, which runs agent.Loop itself (design doc chapter 3),
// installs the tool middleware Truncator installs; its fields are the
// options.
//
//	truncate := toolresult.Truncator{MaxBytes: 32 << 10, KeepTail: true}.Middleware()
//	exec, err := agent.NewExecutor(tools, gates, []agent.ToolMiddleware{truncate})
package toolresult

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/session"
)

// Defaults.
const (
	DefaultMaxBytes = 50 * 1024
	DefaultMaxLines = 2000
)

// Truncator is a WrapTool extension that truncates large tool results.
type Truncator struct {
	MaxBytes int  // default 50 KiB
	MaxLines int  // default 2000
	KeepTail bool // keep the end instead of the beginning (logs, command output)
	// Save stores the full output and returns where it can be read (a path,
	// a URL, a tool call). Optional.
	Save func(ctx context.Context, call agent.Call, full string) (location string, err error)
}

// Name implements the optional extension name.
func (Truncator) Name() string { return "toolresult" }

// Install implements session.Extension: it installs Middleware with
// WrapTool.
func (t Truncator) Install(b *session.Builder) error {
	b.WrapTool(t.Middleware())
	return nil
}

// Middleware returns the truncation without installing the extension; it
// needs no session. Suspended results pass through; non-text parts are kept
// after the truncated text.
func (t Truncator) Middleware() agent.ToolMiddleware {
	return func(next agent.ToolFunc) agent.ToolFunc {
		return func(ctx context.Context, call agent.Call) agent.Result {
			res := next(ctx, call)
			if res.Suspend != nil {
				return res
			}
			size, lines := measure(res.Content)
			if maxBytes, maxLines := t.limits(); size <= maxBytes && lines <= maxLines {
				return res
			}
			full := text(res.Content)
			kept, info := t.cut(full, lines)
			note := t.note(ctx, call, full, info)
			text := kept + "\n" + note
			if t.KeepTail {
				text = note + "\n" + kept
			}
			parts := []ai.Part{ai.TextPart(text)}
			for _, p := range res.Content {
				if p.Type != ai.PartText {
					parts = append(parts, p)
				}
			}
			res.Content = parts
			return res
		}
	}
}

// note tells the model that the output was truncated and, when Save
// stores it, where the full output is.
func (t Truncator) note(ctx context.Context, call agent.Call, full, info string) string {
	note := "[output truncated: " + info
	if t.Save != nil {
		location, err := t.Save(ctx, call, full)
		switch {
		case err != nil:
			note += "; saving the full output failed: " + err.Error()
		case location != "":
			note += "; full output: " + location
		}
	}
	return note + "]"
}

func (t Truncator) limits() (maxBytes, maxLines int) {
	maxBytes, maxLines = t.MaxBytes, t.MaxLines
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if maxLines <= 0 {
		maxLines = DefaultMaxLines
	}
	return maxBytes, maxLines
}

// measure returns the size and the number of lines of the text of parts,
// without joining it: most results are within the limits, and joining
// would copy every one of them. A final newline ends the last line rather
// than starting an empty one.
func measure(parts []ai.Part) (size, lines int) {
	var newlines int
	var hasTrailingNewline bool
	for _, p := range parts {
		if p.Type != ai.PartText || p.Text == "" {
			continue
		}
		size += len(p.Text)
		newlines += strings.Count(p.Text, "\n")
		hasTrailingNewline = p.Text[len(p.Text)-1] == '\n'
	}
	lines = newlines
	if !hasTrailingNewline {
		lines++
	}
	return size, lines
}

// text returns the text of parts as agent.Result.Text does, but returns the
// usual single text part as it is: a result being cut is large, and
// copying it is most of the cost of cutting it.
func text(parts []ai.Part) string {
	single := -1
	for i, p := range parts {
		if p.Type != ai.PartText {
			continue
		}
		if single >= 0 {
			return ai.PartsText(parts)
		}
		single = i
	}
	if single < 0 {
		return ""
	}
	return parts[single].Text
}

// cut keeps the lines of s that fit in the limits, which s, of lines
// lines, exceeds. The kept lines are a prefix (or, with KeepTail, a suffix)
// of s, so they are sliced from it rather than split and joined again.
func (t Truncator) cut(s string, lines int) (kept, info string) {
	maxBytes, maxLines := t.limits()
	var start, end, keptLines int
	if t.KeepTail {
		start = len(s)
		for start > 0 {
			lineStart := strings.LastIndexByte(s[:start-1], '\n') + 1
			if keptLines == maxLines || len(s)-lineStart > maxBytes {
				if keptLines == 0 { // a single huge line: cut inside it
					start = len(s) - len(clip(s[lineStart:], maxBytes, true))
					keptLines++
				}
				break
			}
			start = lineStart
			keptLines++
		}
		end = len(s)
	} else {
		for end < len(s) {
			lineEnd := len(s)
			if i := strings.IndexByte(s[end:], '\n'); i >= 0 {
				lineEnd = end + i + 1
			}
			if keptLines == maxLines || lineEnd > maxBytes {
				if keptLines == 0 { // a single huge line: cut inside it
					end = len(clip(s[:lineEnd], maxBytes, false))
					keptLines++
				}
				break
			}
			end = lineEnd
			keptLines++
		}
	}
	which := "first"
	if t.KeepTail {
		which = "last"
	}
	info = fmt.Sprintf("showing the %s %d of %d lines (%d of %d bytes)",
		which, keptLines, lines, end-start, len(s))
	return strings.TrimSuffix(s[start:end], "\n"), info
}

// clip cuts s to at most maxBytes without splitting a UTF-8 sequence. Only
// the rune the cut goes through is dropped: invalid bytes elsewhere are
// output too, and dropping them could empty the result.
func clip(s string, maxBytes int, keepTail bool) string {
	cut := maxBytes
	if keepTail {
		cut = len(s) - maxBytes
	}
	start, end, isSplit := runeAcross(s, cut)
	if keepTail {
		if isSplit {
			cut = end
		}
		return s[cut:]
	}
	if isSplit {
		cut = start
	}
	return s[:cut]
}

// runeAcross returns the bounds of the rune that ends with or goes through
// s[cut-1], and whether it goes on past cut.
func runeAcross(s string, cut int) (start, end int, isSplit bool) {
	for start = cut - 1; start >= 0 && start > cut-utf8.UTFMax; start-- {
		if utf8.RuneStart(s[start]) {
			_, size := utf8.DecodeRuneInString(s[start:])
			return start, start + size, start+size > cut
		}
	}
	return 0, 0, false
}
