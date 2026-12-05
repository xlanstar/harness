// Package write provides the write tool of a coding agent, after pi
// (earendil-works/pi): it creates or overwrites a whole file.
//
//	session.Open(ctx, store, "", write.Tool{Dir: root}, ...)
//
// The tool does not confine paths; it writes anywhere the user running the
// agent can. It is annotated Destructive, so a ToolGate can ask for
// approval (approval.Gate does by default); gates see every call, whatever
// the order the tool and the gate are registered in.
package write

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/agent/tool"
	"github.com/xlanstar/harness/extension/internal/workdir"
	"github.com/xlanstar/harness/session"
)

// Env is where files are written. Implement it to write in a container or
// over SSH. Paths are passed as the model wrote them.
type Env interface {
	// WriteFile creates or truncates a file, creating its parent
	// directories as needed.
	WriteFile(ctx context.Context, path string, data []byte) error
}

// Tool is an Extension that adds the write tool.
type Tool struct {
	// Dir is the directory relative paths resolve against. Empty means the
	// current directory of the process. Unused when Env is set.
	Dir string
	// Env replaces the local file system.
	Env Env
}

var _ session.Extension = Tool{}

// Name implements the optional extension name.
func (Tool) Name() string { return "write" }

// Install implements session.Extension.
func (t Tool) Install(b *session.Builder) error {
	env := t.Env
	if env == nil {
		env = local(t.Dir)
	}
	b.AddTool(tool.MustNew(agent.ToolSpec{
		Name: "write",
		Description: "Write content to a file. Creates the file if it doesn't exist, overwrites if it does. " +
			"Automatically creates parent directories. Use write only for new files or complete rewrites; use edit for changes.",
		Annotations: agent.Annotations{Destructive: true, Idempotent: true},
		Replay:      agent.ReplaySafe, // writing the same content again is harmless
	}, run(env)))
	return nil
}

// local writes on the local file system; existing files keep their
// permissions.
type local string

func (dir local) WriteFile(ctx context.Context, path string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	resolved, err := workdir.Resolve(string(dir), path)
	if err != nil {
		return err
	}
	//nolint:gosec // G301: an ordinary project directory
	if err := os.MkdirAll(filepath.Dir(resolved), 0o755); err != nil {
		return err
	}
	return os.WriteFile(resolved, data, 0o644) //nolint:gosec // G306: an ordinary project file
}

type args struct {
	Path    string `json:"path" jsonschema:"Path to the file to write (relative or absolute)"`
	Content string `json:"content" jsonschema:"Content to write to the file"`
}

func run(env Env) tool.Func[args, string] {
	return func(ctx context.Context, in args) (string, error) {
		if err := env.WriteFile(ctx, in.Path, []byte(in.Content)); err != nil {
			return "", err
		}
		return fmt.Sprintf("Successfully wrote %d bytes to %s", len(in.Content), in.Path), nil
	}
}
