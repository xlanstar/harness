// Package edit provides the edit tool of a coding agent, after pi
// (earendil-works/pi): exact text replacement, with one or more disjoint
// replacements per call.
//
//	session.Open(ctx, store, "", edit.Tool{Dir: root}, ...)
//
// Every replacement is matched against the original file. When one only
// matches after ignoring trailing whitespace and typographic quotes, dashes
// and spaces, the lines it touches are rewritten and the other lines keep
// their bytes. A BOM and CRLF line endings are kept.
//
// The tool does not confine paths. It is annotated Destructive, so a
// ToolGate can ask for approval (approval.Gate does by default); gates see
// every call, whatever the order the tool and the gate are registered in.
package edit

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"unicode"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/agent/tool"
	"github.com/xlanstar/harness/extension/internal/workdir"
	"github.com/xlanstar/harness/session"
)

// Env is where files are read and written. Implement it to edit in a
// container or over SSH. Paths are passed as the model wrote them.
type Env interface {
	ReadFile(ctx context.Context, path string) ([]byte, error)
	// WriteFile replaces the contents of an existing file.
	WriteFile(ctx context.Context, path string, data []byte) error
}

// Tool is an Extension that adds the edit tool.
type Tool struct {
	// Dir is the directory relative paths resolve against. Empty means the
	// current directory of the process. Unused when Env is set.
	Dir string
	// Env edits files elsewhere than on the local file system; nil means
	// the local file system.
	Env Env
}

var _ session.Extension = Tool{}

// Name implements the optional extension name.
func (Tool) Name() string { return "edit" }

// Install implements session.Extension.
func (t Tool) Install(b *session.Builder) error {
	env := t.Env
	if env == nil {
		env = local(t.Dir)
	}
	b.AddTool(tool.MustNew(agent.ToolSpec{
		Name: "edit",
		Description: "Edit a single file using exact text replacement. Every edits[].oldText must match a unique, " +
			"non-overlapping region of the original file. " +
			"Each edit is matched against the original file, not after earlier edits are applied. " +
			"When changing multiple separate locations in one file, use one edit call with multiple entries in edits[]. " +
			"If two changes affect the same block or nearby lines, " +
			"merge them into one edit instead of emitting overlapping edits. " +
			"Keep oldText as small as possible while still being unique in the file; " +
			"do not pad it with large unchanged regions.",
		Annotations: agent.Annotations{Destructive: true},
		// ReplayNever (the default): an edit that may already be applied is
		// reported as possibly run; running it again would fail confusingly.
	}, run(env)))
	return nil
}

// local edits on the local file system; files keep their permissions.
type local string

func (dir local) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resolved, err := workdir.Resolve(string(dir), path)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(resolved) //nolint:gosec // G304: editing the model's path is this tool's purpose
}

func (dir local) WriteFile(ctx context.Context, path string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	resolved, err := workdir.Resolve(string(dir), path)
	if err != nil {
		return err
	}
	return os.WriteFile(resolved, data, 0o644) //nolint:gosec // G306: the file exists; its permissions are kept
}

type args struct {
	Path  string        `json:"path" jsonschema:"Path to the file to edit (relative or absolute)"`
	Edits []replacement `json:"edits" jsonschema:"One or more targeted replacements. Each edit is matched against the original file, not incrementally. Do not include overlapping or nested edits. If two changes touch the same block or nearby lines, merge them into one edit instead."`
}

type replacement struct {
	OldText string `json:"oldText" jsonschema:"Exact text for one targeted replacement. It must be unique in the original file and must not overlap with any other edits[].oldText in the same call."`
	NewText string `json:"newText" jsonschema:"Replacement text for this targeted edit."`
}

// Detail is the Result.Detail of an edit, for user interfaces.
type Detail struct {
	Diff             string `json:"diff"`             // unified diff of the change
	FirstChangedLine int    `json:"firstChangedLine"` // 1-based, in the new file
}

const bom = "\uFEFF"

func run(env Env) tool.Func[args, agent.Result] {
	return func(ctx context.Context, in args) (agent.Result, error) {
		if len(in.Edits) == 0 {
			return agent.Result{}, errors.New("edits must contain at least one replacement")
		}
		data, err := env.ReadFile(ctx, in.Path)
		if err != nil {
			return agent.Result{}, fmt.Errorf("could not edit %s: %w", in.Path, err)
		}
		// The model does not see a BOM or CR, so match without them and
		// restore them when writing.
		content, hasBOM := strings.CutPrefix(string(data), bom)
		hasCRLF := isCRLF(content)
		base := toLF(content)
		updated, changes, err := applyEdits(base, in.Edits, in.Path)
		if err != nil {
			return agent.Result{}, err
		}
		if err := ctx.Err(); err != nil {
			return agent.Result{}, err
		}
		out := updated
		if hasCRLF {
			out = strings.ReplaceAll(out, "\n", "\r\n")
		}
		if hasBOM {
			out = bom + out
		}
		if err := env.WriteFile(ctx, in.Path, []byte(out)); err != nil {
			return agent.Result{}, err
		}
		diff, first := unifiedDiff(in.Path, base, changes)
		return agent.Result{
			Content: agent.Text(fmt.Sprintf("Successfully replaced %d block(s) in %s.", len(in.Edits), in.Path)),
			Detail:  agent.JSON(Detail{Diff: diff, FirstChangedLine: first}),
		}, nil
	}
}

// isCRLF reports whether the first line ends with CRLF.
func isCRLF(s string) bool {
	i := strings.IndexByte(s, '\n')
	return i > 0 && s[i-1] == '\r'
}

func toLF(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// fuzzyReplacer maps typographic characters to the ASCII ones models type.
var fuzzyReplacer = strings.NewReplacer(
	"\u2018", "'", "\u2019", "'", "\u201A", "'", "\u201B", "'",
	"\u201C", `"`, "\u201D", `"`, "\u201E", `"`, "\u201F", `"`,
	"\u2010", "-", "\u2011", "-", "\u2012", "-", "\u2013", "-", "\u2014", "-", "\u2015", "-", "\u2212", "-",
	"\u00A0", " ", "\u2002", " ", "\u2003", " ", "\u2004", " ", "\u2005", " ", "\u2006", " ",
	"\u2007", " ", "\u2008", " ", "\u2009", " ", "\u200A", " ", "\u202F", " ", "\u205F", " ", "\u3000", " ",
)

// fuzzy normalizes text for a second matching attempt: trailing whitespace
// is dropped from every line and typographic quotes, dashes and spaces
// become ASCII. It keeps the number of lines.
func fuzzy(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRightFunc(l, unicode.IsSpace)
	}
	return fuzzyReplacer.Replace(strings.Join(lines, "\n"))
}

type match struct {
	edit     int // index in the edits
	at, size int // in the matched content
	newText  string
}

// change replaces the base lines [line, line+len(old)) with new.
type change struct {
	line     int
	old, new []string
}

// applyEdits applies the edits to base (LF line endings) and returns the
// new content and the changed lines.
//
// All edits are matched against base. If one of them only matches after
// fuzzy normalization, all are matched in the normalized content; the lines
// they touch are then rewritten from it, and the other lines keep their
// original bytes.
func applyEdits(base string, edits []replacement, path string) (string, []change, error) {
	matched, matches, err := findMatches(base, edits, path)
	if err != nil {
		return "", nil, err
	}
	out, changes := rewriteLines(base, matched, matches)
	if out == base {
		return "", nil, fmt.Errorf("no changes made to %s: the replacements produced identical content", path)
	}
	return out, changes, nil
}

// findMatches locates every edit in base, or in fuzzy(base) when one of
// them is not found verbatim, and returns the content matched against and
// the matches sorted by position.
func findMatches(base string, edits []replacement, path string) (string, []match, error) {
	olds := make([]string, len(edits))
	for i, e := range edits {
		olds[i] = toLF(e.OldText)
		if olds[i] == "" {
			return "", nil, fmt.Errorf("%s: oldText must not be empty", editName(i, len(edits)))
		}
	}
	matched := base
	if slices.ContainsFunc(olds, func(o string) bool { return !strings.Contains(base, o) }) {
		matched = fuzzy(base)
		for i := range olds {
			olds[i] = fuzzy(olds[i])
		}
	}

	matches := make([]match, len(edits))
	for i, o := range olds {
		at := strings.Index(matched, o)
		if o == "" || at < 0 {
			return "", nil, fmt.Errorf(
				"could not find %s in %s. The oldText must match exactly, including all whitespace and newlines",
				editName(i, len(edits)),
				path,
			)
		}
		if n := strings.Count(matched, o); n > 1 {
			return "", nil, fmt.Errorf(
				"found %d occurrences of %s in %s. Each oldText must be unique; add more context to make it unique",
				n,
				editName(i, len(edits)),
				path,
			)
		}
		matches[i] = match{edit: i, at: at, size: len(o), newText: toLF(edits[i].NewText)}
	}
	slices.SortFunc(matches, func(a, b match) int { return cmp.Compare(a.at, b.at) })
	for i := 1; i < len(matches); i++ {
		if prev, cur := matches[i-1], matches[i]; prev.at+prev.size > cur.at {
			return "", nil, fmt.Errorf(
				"edits[%d] and edits[%d] overlap in %s. Merge them into one edit or target disjoint regions",
				prev.edit,
				cur.edit,
				path,
			)
		}
	}
	return matched, matches, nil
}

// rewriteLines rewrites whole lines: each group of matches sharing lines
// replaces those lines of base with the same lines of matched, edited.
func rewriteLines(base, matched string, matches []match) (string, []change) {
	baseLines, matchedLines := lineSpans(base), lineSpans(matched)
	var b strings.Builder
	var changes []change
	var next int // first base line not written yet
	for i := 0; i < len(matches); {
		first, end := lineRange(matchedLines, matches[i])
		j := i + 1
		for ; j < len(matches); j++ {
			nextFirst, nextEnd := lineRange(matchedLines, matches[j])
			if nextFirst >= end {
				break
			}
			end = max(end, nextEnd)
		}
		for _, s := range baseLines[next:first] {
			b.WriteString(base[s.start:s.end])
		}
		from, to := matchedLines[first].start, matchedLines[end-1].end
		seg := matched[from:to]
		for _, m := range slices.Backward(matches[i:j]) {
			seg = seg[:m.at-from] + m.newText + seg[m.at-from+m.size:]
		}
		b.WriteString(seg)
		old := base[baseLines[first].start:baseLines[end-1].end]
		changes = append(changes, change{line: first, old: splitLines(old), new: splitLines(seg)})
		next, i = end, j
	}
	for _, s := range baseLines[next:] {
		b.WriteString(base[s.start:s.end])
	}
	return b.String(), changes
}

func editName(i, n int) string {
	if n == 1 {
		return "the text"
	}
	return fmt.Sprintf("edits[%d]", i)
}

type span struct{ start, end int }

// lineSpans returns the byte range of every line, including its newline.
// Like strings.Split, it returns one more span than s has newlines (the
// last one may be empty), so s and fuzzy(s) have as many spans.
func lineSpans(s string) []span {
	var out []span
	var start int
	for {
		i := strings.IndexByte(s[start:], '\n')
		if i < 0 {
			return append(out, span{start: start, end: len(s)})
		}
		out = append(out, span{start: start, end: start + i + 1})
		start += i + 1
	}
}

// lineRange returns the lines [first, end) that m touches.
func lineRange(lines []span, m match) (first, end int) {
	first, _ = slices.BinarySearchFunc(lines, m.at, func(s span, at int) int {
		if s.end <= at {
			return -1
		}
		if s.start > at {
			return 1
		}
		return 0
	})
	stop := m.at + m.size
	end = first + 1
	for end < len(lines) && lines[end].start < stop {
		end++
	}
	return first, end
}

// splitLines splits s into lines without their newlines.
func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}
