// Package ls provides the ls tool of a coding agent, after pi
// (earendil-works/pi): it lists the entries of a directory.
//
//	session.Open(ctx, store, "", ls.Tool{Dir: root}, ...)
//
// Entries are sorted by name, dotfiles included, and directories end with
// "/". Unlike find and grep, ls hides nothing: it shows what is there.
//
// The tool does not confine paths; it lists anything the user running the
// agent can read. It is annotated ReadOnly, so the kernel may run several
// listings in parallel.
package ls

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/futurenestit/harness/extension/internal/size"

	"github.com/futurenestit/harness/agent"
	"github.com/futurenestit/harness/agent/tool"
	"github.com/futurenestit/harness/extension/internal/workdir"
	"github.com/futurenestit/harness/session"
)

// Defaults of Tool.Limit and Tool.MaxBytes.
const (
	defaultLimit    = 500
	defaultMaxBytes = 50 * 1024
)

// Entry is an entry of a directory.
type Entry struct {
	Name  string `json:"name"`
	IsDir bool   `json:"isDir,omitempty"` // a directory, or a symbolic link to one
}

// Env is where directories are listed. Implement it to list them in a
// container or over SSH. Paths are passed as the model wrote them; an
// empty path is the working directory.
type Env interface {
	// ReadDir returns the entries of a directory, dotfiles included, in
	// any order.
	ReadDir(ctx context.Context, path string) ([]Entry, error)
}

// Tool is an Extension that adds the ls tool.
type Tool struct {
	// Dir is the directory relative paths resolve against. Empty means the
	// current directory of the process. Unused when Env is set.
	Dir string
	// Env replaces the local file system.
	Env Env
	// Limit is the number of entries shown when the model sets no limit.
	// Zero means 500.
	Limit int
	// MaxBytes caps the output whatever the limit. Zero means 50KB.
	MaxBytes int
}

var _ session.Extension = Tool{}

// Name implements the optional extension name.
func (Tool) Name() string { return "ls" }

// Install implements session.Extension.
func (t Tool) Install(b *session.Builder) error {
	env := t.Env
	if env == nil {
		env = local(t.Dir)
	}
	b.AddTool(tool.MustNew(agent.ToolSpec{
		Name: "ls",
		Description: fmt.Sprintf("List a directory. Returns entries sorted by name, dotfiles included, "+
			"directories ending in '/'. Output is limited to %d entries or %s; use limit for more. "+
			"Prefer it to the ls command.",
			t.limit(), size.Format(t.maxBytes())),
		Annotations: agent.Annotations{ReadOnly: true, Idempotent: true},
		Replay:      agent.ReplaySafe,
	}, run(env, t)))
	return nil
}

func (t Tool) limit() int    { return cmp.Or(t.Limit, defaultLimit) }
func (t Tool) maxBytes() int { return cmp.Or(t.MaxBytes, defaultMaxBytes) }

type local string

func (dir local) ReadDir(ctx context.Context, path string) ([]Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	abs, err := workdir.Resolve(string(dir), path)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", path)
	}
	dirEntries, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	entries := make([]Entry, 0, len(dirEntries))
	for _, d := range dirEntries {
		e := Entry{Name: d.Name(), IsDir: d.IsDir()}
		if d.Type()&os.ModeSymlink != 0 {
			// A broken link is listed as a file.
			if target, err := os.Stat(filepath.Join(abs, d.Name())); err == nil {
				e.IsDir = target.IsDir()
			}
		}
		entries = append(entries, e)
	}
	return entries, nil
}

type args struct {
	Path  string `json:"path,omitempty" jsonschema:"Directory to list (default: the working directory)"`
	Limit int    `json:"limit,omitempty" jsonschema:"Maximum number of entries"`
}

// Output is the Result.Data of a call, for programs: the entries the model
// sees.
type Output struct {
	Entries   []Entry `json:"entries"`
	Truncated bool    `json:"truncated"` // the directory has more entries
}

func run(env Env, t Tool) tool.Func[args, agent.Result] {
	return func(ctx context.Context, in args) (agent.Result, error) {
		if in.Limit < 0 {
			return agent.Result{}, errors.New("limit must not be negative")
		}
		entries, err := env.ReadDir(ctx, in.Path)
		if err != nil {
			return agent.Result{}, err
		}
		if len(entries) == 0 {
			empty := Output{Entries: []Entry{}}
			return agent.Result{Content: agent.Text("(empty directory)"), Data: agent.JSON(empty)}, nil
		}
		slices.SortFunc(entries, func(a, b Entry) int { return strings.Compare(a.Name, b.Name) })
		limit, maxBytes := cmp.Or(in.Limit, t.limit()), t.maxBytes()
		var b strings.Builder
		shown, hitMaxBytes := 0, false
		for _, e := range entries[:min(limit, len(entries))] {
			name := e.Name
			if e.IsDir {
				name += "/"
			}
			if b.Len()+len(name)+1 > maxBytes {
				hitMaxBytes = true
				break
			}
			if shown > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(name)
			shown++
		}
		total := len(entries)
		switch {
		case hitMaxBytes:
			fmt.Fprintf(&b, "\n\n[Reached the %s output limit; showing %d of %d. "+
				"Search by name pattern to see the others.]", size.Format(maxBytes), shown, total)
		case shown < total:
			fmt.Fprintf(&b, "\n\n[Reached limit=%d; the directory has %d entries. Use limit=%d to see all.]",
				limit, total, total)
		}
		out := Output{Entries: entries[:shown], Truncated: shown < total}
		return agent.Result{Content: agent.Text(b.String()), Data: agent.JSON(out)}, nil
	}
}
