// Package grep provides the grep tool of a coding agent, after pi
// (earendil-works/pi): it searches the contents of files for a regular
// expression.
//
//	session.Open(ctx, store, "", grep.Tool{Dir: root}, ...)
//
// Locally the search runs in Go rather than in ripgrep: nothing needs to be
// installed, matches come in the same order on every machine, and tests do
// not depend on the host. Patterns use RE2 syntax, which ripgrep's default
// engine closely follows. The walk skips .git, what .gitignore files exclude,
// Tool.Ignore, binary files (a NUL byte in the first 8000 bytes) and
// anything but regular files; it does not follow symbolic links below the
// searched path, so a link cycle cannot loop, and skips what it cannot
// read.
//
// The tool does not confine paths; it searches anything the user running
// the agent can read. It is annotated ReadOnly, so the kernel may run
// several searches in parallel.
package grep

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"

	"github.com/xlanstar/harness/extension/internal/size"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/agent/tool"
	"github.com/xlanstar/harness/session"
)

// Defaults of Tool.Limit and Tool.MaxBytes.
const (
	defaultLimit    = 100
	defaultMaxBytes = 50 * 1024
)

// A line longer than maxLineLength characters is cut, so that one minified
// file cannot fill the context.
const maxLineLength = 500

// Query is a search.
type Query struct {
	// Path is the file or directory to search, as the model wrote it. An
	// empty path is the working directory.
	Path string
	// Pattern is a regular expression in RE2 syntax, or text when Literal.
	Pattern    string
	Literal    bool
	IgnoreCase bool
	// Glob, when set, keeps the files whose path below Path matches it, in
	// the syntax of the find tool: '*.go' matches names at any depth,
	// 'src/**/*.ts' paths.
	Glob string
	// ContextLines is the number of lines to yield before and after each match.
	ContextLines int
}

// Line is a line of a file that matches a Query, or one around a match.
type Line struct {
	// Path is Query.Path joined with the path of the file below it,
	// slash-separated, as ripgrep prints it; Query.Path itself when it
	// names a file.
	Path string `json:"path"`
	Num  int    `json:"line"` // 1-based
	// Text is the line without its line ending. The tool shows its first
	// 500 characters.
	Text      string `json:"text"`
	IsContext bool   `json:"context,omitempty"` // around a match, not a match
}

// Env is where files are searched. Implement it to search a container or
// over SSH, for example with ripgrep.
type Env interface {
	// Grep yields the lines matching q, file by file, each file's lines in
	// order, with q.ContextLines lines around them; a line is yielded once even
	// when it is near several matches. It should skip what the local Env
	// skips. An error ends the sequence.
	Grep(ctx context.Context, q Query) iter.Seq2[Line, error]
}

// Tool is an Extension that adds the grep tool.
type Tool struct {
	// Dir is the directory relative paths resolve against. Empty means the
	// current directory of the process. Unused when Env is set.
	Dir string
	// Env replaces the local file system.
	Env Env
	// Ignore lists gitignore patterns of paths never searched, relative to
	// the searched directory, besides .git and the .gitignore files. Nil
	// means the node_modules, .venv and __pycache__ directories; an empty
	// slice means none. Unused when Env is set.
	Ignore []string
	// Limit is the number of matching lines shown when the model sets no
	// limit. Zero means 100.
	Limit int
	// MaxBytes caps the output whatever the limit. Zero means 50KB.
	MaxBytes int
}

var _ session.Extension = Tool{}

// Name implements the optional extension name.
func (Tool) Name() string { return "grep" }

// Install implements session.Extension.
func (t Tool) Install(b *session.Builder) error {
	env := t.Env
	if env == nil {
		env = local{dir: t.Dir, ignore: t.Ignore}
	}
	b.AddTool(tool.MustNew(agent.ToolSpec{
		Name: "grep",
		Description: fmt.Sprintf("Search file contents for a regular expression "+
			"(RE2 syntax; set literal to search for plain text). "+
			"Returns matching lines as path:line: text, and context lines as path-line- text. "+
			"glob filters files ('*.go', 'src/**/*.ts'). Skips .git, binary files and what .gitignore excludes; "+
			"pass an ignored directory as path to search it. "+
			"Output is limited to %d matches or %s, and lines are cut at %d characters; "+
			"use limit for more, or narrow the pattern, path or glob. Prefer it to the grep and rg commands.",
			t.limit(), size.Format(t.maxBytes()), maxLineLength),
		Annotations: agent.Annotations{ReadOnly: true, Idempotent: true},
		Replay:      agent.ReplaySafe,
	}, run(env, t)))
	return nil
}

func (t Tool) limit() int    { return cmp.Or(t.Limit, defaultLimit) }
func (t Tool) maxBytes() int { return cmp.Or(t.MaxBytes, defaultMaxBytes) }

type args struct {
	Pattern      string `json:"pattern" jsonschema:"Regular expression (RE2 syntax), or plain text with literal"`
	Path         string `json:"path,omitempty" jsonschema:"File or directory to search (default: the working directory)"`
	Glob         string `json:"glob,omitempty" jsonschema:"Only search files matching this glob, e.g. '*.go' or 'src/**/*.ts'"`
	IgnoreCase   bool   `json:"ignoreCase,omitempty" jsonschema:"Case-insensitive search"`
	Literal      bool   `json:"literal,omitempty" jsonschema:"Treat pattern as plain text, not a regular expression"`
	ContextLines int    `json:"context,omitempty" jsonschema:"Number of lines to show before and after each match"`
	Limit        int    `json:"limit,omitempty" jsonschema:"Maximum number of matching lines"`
}

// Output is the Result.Data of a call, for programs: the lines the model
// sees, without notes. A line cut at 500 characters ends with
// "... [truncated]".
type Output struct {
	Lines     []Line `json:"lines"`
	Truncated bool   `json:"truncated"` // more lines match
}

func run(env Env, t Tool) tool.Func[args, agent.Result] {
	return func(ctx context.Context, in args) (agent.Result, error) {
		if in.Pattern == "" {
			return agent.Result{}, errors.New("pattern must not be empty")
		}
		if in.Limit < 0 || in.ContextLines < 0 {
			return agent.Result{}, errors.New("limit and context must not be negative")
		}
		q := Query{
			Path:         in.Path,
			Pattern:      in.Pattern,
			Literal:      in.Literal,
			IgnoreCase:   in.IgnoreCase,
			Glob:         in.Glob,
			ContextLines: in.ContextLines,
		}
		c := collector{limit: cmp.Or(in.Limit, t.limit()), maxBytes: t.maxBytes(), context: in.ContextLines}
		for l, err := range env.Grep(ctx, q) {
			if err != nil {
				return agent.Result{}, err
			}
			if !c.add(l) {
				break
			}
		}
		return c.result(), nil
	}
}

type collector struct {
	limit, maxBytes, context int

	out            Output
	text           strings.Builder
	matches        int
	lastMatch      Line
	hasHitMaxBytes bool
	hasCutLine     bool
}

// add reports whether to take more lines.
func (c *collector) add(l Line) bool {
	isAtLimit := c.matches == c.limit
	if !l.IsContext && isAtLimit {
		c.out.Truncated = true
		return false
	}
	// Past the limit, only the context after the last match is wanted.
	isAfterLastMatch := l.Path == c.lastMatch.Path && l.Num <= c.lastMatch.Num+c.context
	if l.IsContext && isAtLimit && !isAfterLastMatch {
		return true
	}
	text, isCut := cutLine(l.Text)
	sep := ":"
	if l.IsContext {
		sep = "-"
	}
	line := fmt.Sprintf("%s%s%d%s %s", l.Path, sep, l.Num, sep, text)
	if c.text.Len()+len(line)+1 > c.maxBytes {
		c.out.Truncated, c.hasHitMaxBytes = true, true
		return false
	}
	if c.text.Len() > 0 {
		c.text.WriteByte('\n')
	}
	c.text.WriteString(line)
	l.Text = text
	c.out.Lines = append(c.out.Lines, l)
	c.hasCutLine = c.hasCutLine || isCut
	if !l.IsContext {
		c.matches++
		c.lastMatch = l
	}
	return true
}

func (c *collector) result() agent.Result {
	if c.out.Lines == nil {
		c.out.Lines = []Line{}
	}
	if c.matches == 0 && !c.out.Truncated {
		return agent.Result{Content: agent.Text("No matches found"), Data: agent.JSON(c.out)}
	}
	text := c.text.String()
	switch {
	case c.hasHitMaxBytes:
		text += fmt.Sprintf("\n\n[Reached the %s output limit; more lines match. "+
			"Narrow the pattern, path or glob, or use less context.]", size.Format(c.maxBytes))
	case c.out.Truncated:
		text += fmt.Sprintf("\n\n[Reached limit=%d; more lines match. "+
			"Use limit=%d for more, or narrow the pattern, path or glob.]", c.limit, 2*c.limit)
	}
	if c.hasCutLine {
		text += fmt.Sprintf("\n\n[Some lines were cut at %d characters; read the file to see them in full.]",
			maxLineLength)
	}
	return agent.Result{Content: agent.Text(text), Data: agent.JSON(c.out)}
}

// cutLine cuts a line at maxLineLength characters and makes it valid UTF-8.
func cutLine(s string) (string, bool) {
	var n int
	for i := range s {
		if n == maxLineLength {
			return strings.ToValidUTF8(s[:i], "\uFFFD") + "... [truncated]", true
		}
		n++
	}
	return strings.ToValidUTF8(s, "\uFFFD"), false
}
