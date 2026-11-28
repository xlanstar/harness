// Package find provides the find tool of a coding agent, after pi
// (earendil-works/pi): it lists the files and directories whose path
// matches a glob.
//
//	session.Open(ctx, store, "", find.Tool{Dir: root}, ...)
//
// Locally the tree is walked in Go rather than by fd: nothing needs to be
// installed, results come in the same lexical order on every machine, and
// tests do not depend on the host. The walk skips .git, what .gitignore
// files exclude and Tool.Ignore; it lists symbolic links without following
// them, so a link cycle cannot loop, and skips directories it cannot read.
//
// The tool does not confine paths; it searches anything the user running
// the agent can read. It is annotated ReadOnly, so the kernel may run
// several searches in parallel.
package find

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"os"
	"strings"

	"github.com/futurenestit/harness/extension/internal/size"

	"github.com/futurenestit/harness/agent"
	"github.com/futurenestit/harness/agent/tool"
	"github.com/futurenestit/harness/extension/internal/walk"
	"github.com/futurenestit/harness/extension/internal/workdir"
	"github.com/futurenestit/harness/session"
)

// Defaults of Tool.Limit and Tool.MaxBytes.
const (
	defaultLimit    = 200
	defaultMaxBytes = 50 * 1024
)

// Env is where files are found. Implement it to search a container or
// over SSH, for example with fd. Paths are passed as the model wrote them;
// an empty path is the working directory.
type Env interface {
	// Find yields the files and directories below dir whose path matches
	// pattern, in the syntax the tool describes. A path is dir joined with
	// the path below it, slash-separated, as fd prints it; directories end
	// with "/". It should skip what the local Env skips. An error ends the
	// sequence.
	Find(ctx context.Context, dir, pattern string) iter.Seq2[string, error]
}

// Tool is an Extension that adds the find tool.
type Tool struct {
	// Dir is the directory relative paths resolve against. Empty means the
	// current directory of the process. Unused when Env is set.
	Dir string
	// Env searches elsewhere than on the local file system; nil means the
	// local file system.
	Env Env
	// Ignore lists gitignore patterns of paths never searched, relative to
	// the searched directory, besides .git and the .gitignore files. Nil
	// means the node_modules, .venv and __pycache__ directories; an empty
	// slice means none. Unused when Env is set.
	Ignore []string
	// Limit is the number of results shown when the model sets no limit.
	// Zero means 200.
	Limit int
	// MaxBytes caps the output whatever the limit. Zero means 50KB.
	MaxBytes int
}

var _ session.Extension = Tool{}

// Name implements the optional extension name.
func (Tool) Name() string { return "find" }

// Install implements session.Extension.
func (t Tool) Install(b *session.Builder) error {
	env := t.Env
	if env == nil {
		env = local{dir: t.Dir, ignore: t.Ignore}
	}
	b.AddTool(tool.MustNew(agent.ToolSpec{
		Name: "find",
		Description: fmt.Sprintf("Find files and directories by glob pattern. "+
			"A pattern without '/' matches names at any depth ('*.go', 'Makefile'); "+
			"one with '/' matches paths below the search directory ('src/**/*_test.go': ** spans directories). "+
			"{a,b} matches either alternative. Returns paths, directories ending in '/'. "+
			"Skips .git and what .gitignore excludes; pass an ignored directory as path to search it. "+
			"Output is limited to %d results or %s; "+
			"use limit for more, or refine the pattern. Prefer it to the find and fd commands.",
			t.limit(), size.Format(t.maxBytes())),
		Annotations: agent.Annotations{ReadOnly: true, Idempotent: true},
		Replay:      agent.ReplaySafe,
	}, run(env, t)))
	return nil
}

func (t Tool) limit() int    { return cmp.Or(t.Limit, defaultLimit) }
func (t Tool) maxBytes() int { return cmp.Or(t.MaxBytes, defaultMaxBytes) }

type local struct {
	dir    string
	ignore []string
}

func (l local) Find(ctx context.Context, dir, pattern string) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		match, err := walk.Glob(pattern)
		if err != nil {
			yield("", fmt.Errorf("invalid pattern %q: %w", pattern, err))
			return
		}
		root, err := workdir.Resolve(l.dir, dir)
		if err != nil {
			yield("", err)
			return
		}
		info, err := os.Stat(root)
		if err != nil {
			yield("", err)
			return
		}
		if !info.IsDir() {
			yield("", fmt.Errorf("%s is not a directory", dir))
			return
		}
		for e, err := range walk.Walk(ctx, root, l.ignore) {
			if err != nil {
				yield("", err)
				return
			}
			if !match(e.Path) {
				continue
			}
			p := walk.Join(dir, e.Path)
			if e.IsDir() {
				p += "/"
			}
			if !yield(p, nil) {
				return
			}
		}
	}
}

type args struct {
	Pattern string `json:"pattern" jsonschema:"Glob pattern, e.g. '*.go', '**/*.json' or 'src/**/*_test.go'"`
	Path    string `json:"path,omitempty" jsonschema:"Directory to search in (default: the working directory)"`
	Limit   int    `json:"limit,omitempty" jsonschema:"Maximum number of results"`
}

// Output is the Result.Data of a call, for programs: the paths the model
// sees, without notes.
type Output struct {
	Paths     []string `json:"paths"`
	Truncated bool     `json:"truncated"` // more paths match
}

func run(env Env, t Tool) tool.Func[args, agent.Result] {
	return func(ctx context.Context, in args) (agent.Result, error) {
		if in.Pattern == "" {
			return agent.Result{}, errors.New("pattern must not be empty")
		}
		if in.Limit < 0 {
			return agent.Result{}, errors.New("limit must not be negative")
		}
		limit, maxBytes := cmp.Or(in.Limit, t.limit()), t.maxBytes()
		out := Output{Paths: []string{}}
		outputBytes := 0
		hitMaxBytes := false
		for p, err := range env.Find(ctx, in.Path, in.Pattern) {
			if err != nil {
				return agent.Result{}, err
			}
			if len(out.Paths) == limit {
				out.Truncated = true
				break
			}
			if outputBytes+len(p)+1 > maxBytes {
				out.Truncated, hitMaxBytes = true, true
				break
			}
			out.Paths = append(out.Paths, p)
			outputBytes += len(p) + 1
		}
		if len(out.Paths) == 0 && !out.Truncated {
			return agent.Result{Content: agent.Text("No files found matching pattern"), Data: agent.JSON(out)}, nil
		}
		text := strings.Join(out.Paths, "\n")
		switch {
		case hitMaxBytes:
			text += fmt.Sprintf("\n\n[Reached the %s output limit; more paths match. "+
				"Refine the pattern or search a subdirectory.]", size.Format(maxBytes))
		case out.Truncated:
			text += fmt.Sprintf("\n\n[Reached limit=%d; more paths match. "+
				"Use limit=%d for more, or refine the pattern.]", limit, 2*limit)
		}
		return agent.Result{Content: agent.Text(text), Data: agent.JSON(out)}, nil
	}
}
