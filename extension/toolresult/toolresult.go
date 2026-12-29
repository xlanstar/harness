// Package toolresult limits large tool results and tells the model where the
// full output is.
//
// # Without session
//
// A turn executor, which runs agent.Loop itself (design doc chapter 3),
// installs the tool middleware Truncator installs; its fields are the
// options.
//
//	truncate := toolresult.Truncator{MaxBytes: 32 << 10}.Middleware()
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

// tailShare is the part of the limits, one in tailShare, that the end of a
// result may take. Tools put how they ended there: an exit status, a
// summary, a note on their own truncation.
const tailShare = 4

// Truncator is a WrapTool extension that truncates large tool results. It
// keeps their start and up to a quarter of the limits of their end, with a
// note between them.
type Truncator struct {
	MaxBytes int // default 50 KiB
	MaxLines int // default 2000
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
			head, tail, info := t.cut(full, lines)
			kept := head + "\n" + t.note(ctx, call, full, info)
			if tail != "" {
				kept += "\n" + tail
			}
			parts := []ai.Part{ai.TextPart(kept)}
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

// cut returns the first and the last lines of s that fit in the limits,
// which s, of lines lines, exceeds. Both are slices of s rather than split
// and joined again. The tail holds whole lines only, and the head gets what
// it leaves; without room for the last line there is no tail.
func (t Truncator) cut(s string, lines int) (head, tail, info string) {
	maxBytes, maxLines := t.limits()
	tailStart, tailLines := len(s), 0
	for tailLines < maxLines/tailShare {
		lineStart := strings.LastIndexByte(s[:tailStart-1], '\n') + 1
		if len(s)-lineStart > maxBytes/tailShare {
			break
		}
		tailStart = lineStart
		tailLines++
	}
	maxBytes -= len(s) - tailStart
	maxLines -= tailLines

	var end, headLines int
	for end < tailStart {
		lineEnd := tailStart
		if i := strings.IndexByte(s[end:tailStart], '\n'); i >= 0 {
			lineEnd = end + i + 1
		}
		if headLines == maxLines || lineEnd > maxBytes {
			if headLines == 0 { // a single huge line: cut inside it
				end = len(clip(s[:lineEnd], maxBytes))
				headLines++
			}
			break
		}
		end = lineEnd
		headLines++
	}
	shown := fmt.Sprintf("first %d", headLines)
	if tailLines > 0 {
		shown += fmt.Sprintf(" and last %d", tailLines)
	}
	info = fmt.Sprintf("showing the %s of %d lines (%d of %d bytes)", shown, lines, end+len(s)-tailStart, len(s))
	return strings.TrimSuffix(s[:end], "\n"), s[tailStart:], info
}

// clip cuts s to at most maxBytes without splitting a UTF-8 sequence. Only
// the rune the cut goes through is dropped: invalid bytes elsewhere are
// output too, and dropping them could empty the result.
func clip(s string, maxBytes int) string {
	for start := maxBytes - 1; start >= 0 && start > maxBytes-utf8.UTFMax; start-- {
		if !utf8.RuneStart(s[start]) {
			continue
		}
		if _, size := utf8.DecodeRuneInString(s[start:]); start+size > maxBytes {
			return s[:start]
		}
		break
	}
	return s[:maxBytes]
}
