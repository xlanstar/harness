package edit

import (
	"fmt"
	"strings"
)

// diffContext is the number of unchanged lines shown around a change.
const diffContext = 3

// unifiedDiff formats changes to base as a unified diff and returns the
// first changed line of the new file (1-based). changes are sorted and do
// not overlap.
func unifiedDiff(path, base string, changes []change) (diff string, firstChanged int) {
	tight := trimUnchanged(changes)
	if len(tight) == 0 {
		return "", 0
	}
	lines := splitLines(base)
	var b strings.Builder
	fmt.Fprintf(&b, "--- %s\n+++ %s\n", path, path)
	var delta int
	for i := 0; i < len(tight); {
		j := hunkEnd(tight, i)
		delta = writeHunk(&b, lines, tight[i:j], delta)
		i = j
	}
	return b.String(), tight[0].line + 1
}

// hunkEnd returns the end of the hunk starting with changes[i]: changes
// whose context would touch share a hunk.
func hunkEnd(changes []change, i int) int {
	j := i + 1
	for ; j < len(changes); j++ {
		prev := changes[j-1]
		if gap := changes[j].line - (prev.line + len(prev.old)); gap > 2*diffContext {
			break
		}
	}
	return j
}

// writeHunk writes the changes of one hunk of base lines with their
// context. delta is the new line number minus the old one before the hunk;
// writeHunk returns it for after the hunk.
func writeHunk(b *strings.Builder, lines []string, hunk []change, delta int) int {
	last := hunk[len(hunk)-1]
	from := max(hunk[0].line-diffContext, 0)
	to := min(last.line+len(last.old)+diffContext, len(lines))
	var body strings.Builder
	var oldN, newN int
	pos := from
	for _, c := range hunk {
		writeLines(&body, " ", lines[pos:c.line])
		writeLines(&body, "-", c.old)
		writeLines(&body, "+", c.new)
		oldN += c.line - pos + len(c.old)
		newN += c.line - pos + len(c.new)
		pos = c.line + len(c.old)
	}
	writeLines(&body, " ", lines[pos:to])
	oldN += to - pos
	newN += to - pos
	fmt.Fprintf(b, "@@ -%s +%s @@\n%s", hunkRange(from, oldN), hunkRange(from+delta, newN), body.String())
	return delta + newN - oldN
}

// trimUnchanged drops the lines a replacement left as they were from the
// ends of each change, so they show as context, and drops changes left
// empty.
func trimUnchanged(changes []change) []change {
	var tight []change
	for _, c := range changes {
		for len(c.old) > 0 && len(c.new) > 0 && c.old[0] == c.new[0] {
			c.line, c.old, c.new = c.line+1, c.old[1:], c.new[1:]
		}
		for len(c.old) > 0 && len(c.new) > 0 && c.old[len(c.old)-1] == c.new[len(c.new)-1] {
			c.old, c.new = c.old[:len(c.old)-1], c.new[:len(c.new)-1]
		}
		if len(c.old) > 0 || len(c.new) > 0 {
			tight = append(tight, c)
		}
	}
	return tight
}

func writeLines(b *strings.Builder, prefix string, lines []string) {
	for _, l := range lines {
		b.WriteString(prefix)
		b.WriteString(l)
		b.WriteString("\n")
	}
}

// hunkRange formats the 0-based start and the line count of a hunk side.
func hunkRange(start, n int) string {
	if n == 0 {
		return fmt.Sprintf("%d,0", start) // the line before an empty range
	}
	return fmt.Sprintf("%d,%d", start+1, n)
}
