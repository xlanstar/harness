// Package toolresult limits large tool results and tells the model where the
// full output is.
package toolresult

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/futurenestit/harness/agent"
	"github.com/futurenestit/harness/ai"
	"github.com/futurenestit/harness/session"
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

// Install implements session.Extension.
func (t Truncator) Install(b *session.Builder) error {
	b.WrapTool(t.Middleware())
	return nil
}

// Middleware returns the truncation without installing the extension.
// Suspended results pass through; non-text parts are kept after the
// truncated text.
func (t Truncator) Middleware() agent.ToolMiddleware {
	return func(next agent.ToolFunc) agent.ToolFunc {
		return func(ctx context.Context, call agent.Call) agent.Result {
			res := next(ctx, call)
			if res.Suspend != nil {
				return res
			}
			full := res.Text()
			kept, info, truncated := t.cut(full)
			if !truncated {
				return res
			}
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

func (t Truncator) cut(s string) (kept, info string, truncated bool) {
	maxBytes, maxLines := t.limits()
	lines := strings.SplitAfter(s, "\n")
	if n := len(lines); n > 1 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	if len(s) <= maxBytes && len(lines) <= maxLines {
		return s, "", false
	}
	var keptLines []string
	size := 0
	for i := range lines {
		line := lines[i]
		if t.KeepTail {
			line = lines[len(lines)-1-i]
		}
		if len(keptLines) == maxLines || size+len(line) > maxBytes {
			if len(keptLines) == 0 { // a single huge line: cut inside it
				line = clip(line, maxBytes, t.KeepTail)
				keptLines = append(keptLines, line)
				size += len(line)
			}
			break
		}
		keptLines = append(keptLines, line)
		size += len(line)
	}
	which := "first"
	if t.KeepTail {
		slices.Reverse(keptLines)
		which = "last"
	}
	info = fmt.Sprintf("showing the %s %d of %d lines (%d of %d bytes)",
		which, len(keptLines), len(lines), size, len(s))
	return strings.TrimSuffix(strings.Join(keptLines, ""), "\n"), info, true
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
