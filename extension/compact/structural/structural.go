// Package structural summarizes without a model: each Section extracts
// lines from the compacted messages by their shape and merges them with
// its lines in the previous summary. It costs nothing, is deterministic,
// and repeated compactions keep what each Section keeps instead of
// summarizing a summary again; the price is that nothing reads for
// meaning, so reasoning and exact content are lost.
package structural

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/extension/compact"
)

// Section is one titled list of a summary.
type Section struct {
	Title string // unique in a summary, rendered as a "[Title]" line
	// Extract returns the items in conversation order; whitespace runs,
	// newlines included, become single spaces.
	Extract func(msgs []ai.Message) []string
	// Keep chooses the items of the new summary from those of the previous
	// summary and the extracted ones; nil is Latest(20).
	Keep func(previous, current []string) []string
}

// New returns a compact.Func that renders sections, or Default() when
// there are none. Text before the first section of the previous summary,
// such as a summary by compact.Model, is kept at the top. A
// compact.Request's Instructions are ignored: nothing here reads them.
func New(sections ...Section) compact.Func {
	if len(sections) == 0 {
		sections = Default()
	}
	err := validate(sections)
	return func(_ context.Context, req compact.Request) (compact.Summary, error) {
		if err != nil {
			return compact.Summary{}, err
		}
		return compact.Summary{Text: render(sections, req)}, nil
	}
}

func validate(sections []Section) error {
	titles := map[string]bool{}
	for _, s := range sections {
		if s.Title == "" || s.Extract == nil {
			return errors.New("structural: section without Title or Extract")
		}
		if strings.ContainsAny(s.Title, "[]\n") {
			return fmt.Errorf("structural: section title %q contains a bracket or newline", s.Title)
		}
		if titles[s.Title] {
			return fmt.Errorf("structural: duplicate section %q", s.Title)
		}
		titles[s.Title] = true
	}
	return nil
}

func render(sections []Section, req compact.Request) string {
	preamble, previous := parse(req.Previous, sections)
	var b strings.Builder
	b.WriteString(preamble)
	for _, s := range sections {
		keep := s.Keep
		if keep == nil {
			keep = Latest(20)
		}
		items := keep(previous[s.Title], oneLines(s.Extract(req.Messages)))
		if len(items) == 0 {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "[%s]", s.Title)
		for _, item := range items {
			b.WriteString("\n- ")
			b.WriteString(item)
		}
	}
	return b.String()
}

// parse splits a summary into the text before its first known section and
// the items of each section. Only a known title starts the sections, so a
// bracketed line in prose is not mistaken for one; after that every
// bracketed line does, so a section no longer configured is dropped
// instead of joining the one before it.
func parse(summary string, sections []Section) (preamble string, items map[string][]string) {
	known := map[string]bool{}
	for _, s := range sections {
		known[s.Title] = true
	}
	items = map[string][]string{}
	var prose []string
	var title string
	for line := range strings.Lines(summary) {
		line = strings.TrimRight(line, "\r\n")
		header, isHeader := sectionTitle(line)
		switch {
		case isHeader && (title != "" || known[header]):
			title = header
		case title == "":
			prose = append(prose, line)
		case strings.HasPrefix(line, "- "):
			items[title] = append(items[title], line[2:])
		}
	}
	return strings.TrimSpace(strings.Join(prose, "\n")), items
}

func sectionTitle(line string) (string, bool) {
	inner, isOpened := strings.CutPrefix(line, "[")
	inner, isClosed := strings.CutSuffix(inner, "]")
	isTitle := isOpened && isClosed && inner != "" && !strings.ContainsAny(inner, "[]")
	return inner, isTitle
}

// Latest keeps the newest n distinct items; an item seen again moves to
// its latest position.
func Latest(n int) func(previous, current []string) []string {
	return func(previous, current []string) []string {
		all := slices.Concat(previous, current)
		slices.Reverse(all)
		all = distinct(all)
		slices.Reverse(all)
		return all[max(0, len(all)-n):]
	}
}

// firstAndLatest keeps the first `first` distinct items and the newest of
// the rest, n in all: the founding request stays as later ones rotate.
func firstAndLatest(first, n int) func(previous, current []string) []string {
	return func(previous, current []string) []string {
		all := distinct(slices.Concat(previous, current))
		if len(all) <= n {
			return all
		}
		return append(all[:first:first], all[len(all)-(n-first):]...)
	}
}

// tail keeps the last n items, repeats included.
func tail(n int) func(previous, current []string) []string {
	return func(previous, current []string) []string {
		all := slices.Concat(previous, current)
		return all[max(0, len(all)-n):]
	}
}

func distinct(items []string) []string {
	seen := map[string]bool{}
	return slices.DeleteFunc(items, func(s string) bool {
		isSeen := seen[s]
		seen[s] = true
		return isSeen
	})
}

func oneLines(items []string) []string {
	out := []string{}
	for _, item := range items {
		if line := oneLine(item); line != "" {
			out = append(out, line)
		}
	}
	return out
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// clip flattens s and cuts it to at most n runes.
func clip(s string, n int) string {
	s = oneLine(s)
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
