// Package bash provides the bash tool of a coding agent, after pi
// (earendil-works/pi): it runs a shell command and returns the end of its
// output.
//
//	session.Open(ctx, store, "", bash.Tool{Dir: root, Timeout: 2 * time.Minute}, ...)
//
// Stderr follows stdout under a "[stderr]" line when the Env keeps them
// apart (the local one does; Combined makes an Env of an ExecSplitter that
// does). While a command runs, the tool reports the same bounded view of its
// output with agent.Progress. Note tells the model about the environment,
// for example a sandbox's limits.
//
// The tool does not confine commands: they can do anything the user running
// the agent can. It is annotated Destructive and OpenWorld, so a ToolGate
// can ask for approval (approval.Gate does by default); gates see every
// call, whatever the order the tool and the gate are registered in.
package bash

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/agent/tool"
	"github.com/xlanstar/harness/extension/internal/workdir"
	"github.com/xlanstar/harness/session"
)

// The output keeps the last MaxLines lines or MaxBytes bytes, whichever is
// hit first.
const (
	MaxLines = 2000
	MaxBytes = 50 * 1024
)

// Env is where commands run. Implement it to run them in a container or
// over SSH.
type Env interface {
	// Exec runs a shell command and writes its stdout and stderr to out.
	// A command that runs and fails is not an error: Exec returns its exit
	// status (128+n when killed by signal n). When ctx is done the command
	// and its children are killed and Exec returns promptly.
	//
	// An error means the command did not run, unless it wraps
	// agent.ErrOutcomeUnknown: then the command may have run (for example
	// the connection to a container broke after it started), and the
	// result is ambiguous (see agent.IsAmbiguous).
	Exec(ctx context.Context, command string, out io.Writer) (exitCode int, err error)
}

// SplitEnv is an Env that keeps stdout and stderr apart. The tool uses
// ExecSplit when its Env implements it. Combined makes one of an
// ExecSplitter.
type SplitEnv interface {
	Env
	ExecSplitter
}

// ExecSplitter runs commands with stdout and stderr apart: a SplitEnv
// without Exec.
type ExecSplitter interface {
	// ExecSplit is Exec with stdout and stderr written to separate
	// writers, possibly concurrently.
	ExecSplit(ctx context.Context, command string, stdout, stderr io.Writer) (exitCode int, err error)
}

// Combined returns the SplitEnv of e: the tool calls e.ExecSplit, and its
// Exec runs e.ExecSplit with both streams written to out, one write at a
// time.
func Combined(e ExecSplitter) SplitEnv { return combined{ExecSplitter: e} }

type combined struct{ ExecSplitter }

func (c combined) Exec(ctx context.Context, command string, out io.Writer) (int, error) {
	w := &lockedWriter{w: out} // ExecSplit may write both streams at once
	return c.ExecSplit(ctx, command, w, w)
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// Tool is an Extension that adds the bash tool.
type Tool struct {
	// Dir is the working directory of commands. Empty means the current
	// directory of the process. Unused when Env is set.
	Dir string
	// Shell runs commands as Shell -c command. Default: bash if it is in
	// PATH, otherwise sh. Unused when Env is set.
	Shell string
	// Environ is the environment of commands, as in exec.Cmd.Env. Nil
	// inherits the environment of the process. Unused when Env is set.
	Environ []string
	// Env runs commands elsewhere than on the local machine; nil means the
	// local machine.
	Env Env
	// Timeout limits a command when the model does not give a timeout.
	// Zero means no limit.
	Timeout time.Duration
	// MaxTimeout caps the limit of every command, whether it comes from
	// the model or Timeout. Zero means no cap, which suits a user who can
	// abort; an unattended agent should set one (for example 10 minutes).
	MaxTimeout time.Duration
	// Note, if set, is added to the tool's description as a paragraph of
	// its own: what the model must know about where commands run, for
	// example a sandbox without network access or the tools installed.
	Note string
}

var _ session.Extension = Tool{}

// Name implements the optional extension name.
func (Tool) Name() string { return "bash" }

// Install implements session.Extension.
func (t Tool) Install(b *session.Builder) error {
	env := t.Env
	if env == nil {
		env = local{dir: t.Dir, shell: t.Shell, environ: t.Environ}
	}
	b.AddTool(tool.MustNew(agent.ToolSpec{
		Name:        "bash",
		Description: t.description(),
		Annotations: agent.Annotations{Destructive: true, OpenWorld: true},
		// ReplayNever (the default): a command interrupted by a crash is
		// reported as possibly run, never repeated.
	}, run(env, t)))
	return nil
}

func (t Tool) description() string {
	timeout := "Optionally provide a timeout in seconds."
	if t.MaxTimeout > 0 {
		timeout = fmt.Sprintf("Optionally provide a timeout in seconds (at most %d).", int64(t.MaxTimeout/time.Second))
	}
	description := fmt.Sprintf("Execute a bash command in the working directory. Returns stdout and stderr. "+
		"Output is truncated to the last %d lines or %dKB (whichever is hit first); "+
		"redirect output to a file and read it when you need all of it. "+
		"%s Use it for git, builds, tests and other programs.", MaxLines, MaxBytes/1024, timeout)
	if note := strings.TrimSpace(t.Note); note != "" {
		description += "\n\n" + note
	}
	return description
}

// timeout returns the limit of a command for which the model gave seconds
// (0 when it gave none). The zero Duration means no limit.
func (t Tool) timeout(seconds int) time.Duration {
	limit := t.Timeout
	if seconds > 0 {
		const maxSeconds = math.MaxInt64 / int64(time.Second)
		limit = time.Duration(min(int64(seconds), maxSeconds)) * time.Second
	}
	isOverMax := limit == 0 || limit > t.MaxTimeout
	if t.MaxTimeout > 0 && isOverMax {
		limit = t.MaxTimeout
	}
	return limit
}

// waitDelay bounds the wait for output after a command exits or is killed:
// a background child still holding the output pipe must not hang the call.
const waitDelay = 2 * time.Second

// local runs commands on the local machine. On Unix a command runs in its
// own process group, which is killed as a whole when ctx is done.
type local struct {
	dir, shell string
	environ    []string
}

var _ SplitEnv = local{}

func (l local) Exec(ctx context.Context, command string, out io.Writer) (int, error) {
	// The same writer: os/exec uses one pipe, which keeps the order.
	return l.ExecSplit(ctx, command, out, out)
}

func (l local) ExecSplit(ctx context.Context, command string, stdout, stderr io.Writer) (int, error) {
	dir, err := workdir.Resolve(l.dir, ".")
	if err != nil {
		return 0, err
	}
	cmd := exec.CommandContext( //nolint:gosec // G204: running the model's command is this tool's purpose
		ctx,
		l.shellPath(),
		"-c",
		command,
	)
	cmd.Dir = dir
	cmd.Env = l.environ
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = waitDelay
	killGroup(cmd)
	err = cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case err == nil, errors.Is(err, exec.ErrWaitDelay):
		return 0, nil
	case errors.As(err, &exitErr):
		return exitCode(exitErr.ProcessState), nil
	}
	return 0, err
}

func (l local) shellPath() string {
	if l.shell != "" {
		return l.shell
	}
	if p, err := exec.LookPath("bash"); err == nil {
		return p
	}
	return "sh"
}

type args struct {
	Command string `json:"command" jsonschema:"Shell command to execute"`
	Timeout int    `json:"timeout,omitempty" jsonschema:"Timeout in seconds (optional)"`
}

// Output is the Result.Data of a call, for programs. Output and Stderr are
// the ends the model sees, without notes.
type Output struct {
	Output    string `json:"output"`           // stdout, with stderr when the Env does not split them
	Stderr    string `json:"stderr,omitempty"` // stderr, when the Env splits them
	Truncated bool   `json:"truncated"`
	ExitCode  int    `json:"exitCode"`
}

func run(env Env, t Tool) tool.Func[args, agent.Result] {
	return func(ctx context.Context, in args) (agent.Result, error) {
		if strings.TrimSpace(in.Command) == "" {
			return agent.Result{}, errors.New("command must not be empty")
		}
		if in.Timeout < 0 {
			return agent.Result{}, errors.New("timeout must be a positive number of seconds")
		}
		limit := t.timeout(in.Timeout)
		runCtx, cancel := ctx, context.CancelFunc(func() { /* no limit, no timer to release */ })
		if limit > 0 {
			runCtx, cancel = context.WithTimeout(ctx, limit)
		}
		defer cancel()

		out := newOutput(env)
		live := &progress{send: func() {
			if text := out.view().text(); text != "" {
				agent.Progress(ctx, agent.TextResult(text))
			}
		}}
		code, err := out.exec(runCtx, env, in.Command, live.notify)
		live.stop() // the result replaces the last snapshot

		v := out.view()
		switch {
		case ctx.Err() != nil:
			return v.fail(agent.Result{}, code, "Command aborted"), nil
		case runCtx.Err() != nil:
			return v.fail(agent.Result{}, code, fmt.Sprintf("Command timed out after %s", limit)), nil
		case err != nil:
			// Ambiguous when err wraps agent.ErrOutcomeUnknown.
			return v.fail(agent.ResultFromError(err), code, "Command failed: "+err.Error()), nil
		case code != 0:
			return v.fail(agent.Result{}, code, fmt.Sprintf("Command exited with code %d", code)), nil
		}
		text := v.text()
		if text == "" {
			text = "(no output)"
		}
		return agent.Result{Content: agent.Text(text), Data: v.data(code)}, nil
	}
}

// output collects the output of a command in bounded memory. stderr is nil
// when the Env does not split it from stdout.
type output struct {
	stdout, stderr *tail
}

func newOutput(env Env) *output {
	o := &output{stdout: &tail{max: MaxBytes}}
	if _, ok := env.(SplitEnv); ok {
		o.stderr = &tail{max: MaxBytes}
	}
	return o
}

func (o *output) exec(ctx context.Context, env Env, command string, onWrite func()) (int, error) {
	stdout := &notifyWriter{w: o.stdout, notify: onWrite}
	if o.stderr == nil {
		return env.Exec(ctx, command, stdout)
	}
	stderr := &notifyWriter{w: o.stderr, notify: onWrite}
	return env.(SplitEnv).ExecSplit(ctx, command, stdout, stderr)
}

// view returns the end of the output within MaxBytes and MaxLines. When
// both streams are long, each gets half; one that needs less leaves the
// rest to the other.
func (o *output) view() view {
	if o.stderr == nil {
		body, shown := o.stdout.text("", window{bytes: MaxBytes, lines: MaxLines})
		return view{stdout: body, note: droppedNote(shown)}
	}
	out, errs := o.stdout.size(), o.stderr.size()
	var outWin, errWin window
	outWin.bytes, errWin.bytes = share(out.bytes, errs.bytes, MaxBytes)
	outWin.lines, errWin.lines = share(out.lines, errs.lines, MaxLines)
	stdout, outShown := o.stdout.text("stdout ", outWin)
	stderr, errShown := o.stderr.text("stderr ", errWin)
	return view{stdout: stdout, stderr: stderr, note: droppedNote(outShown, errShown)}
}

// share splits limit between needs a and b, giving each what it needs when
// both fit and never less than half to one that needs more.
func share(a, b, limit int) (int, int) {
	half := limit / 2
	switch {
	case a+b <= limit:
		return a, b
	case a <= half:
		return a, limit - a
	case b <= half:
		return limit - b, b
	}
	return limit - half, half
}

// view is the shown end of a command's output.
type view struct {
	stdout, stderr string
	note           string // what was dropped; empty when nothing was
}

// text is what the model sees, before the status.
func (v view) text() string {
	text := v.stdout
	if v.stderr != "" {
		if text != "" {
			text += "\n"
		}
		text += "[stderr]\n" + v.stderr
	}
	if v.note != "" {
		if text != "" {
			text += "\n\n"
		}
		text += v.note
	}
	return text
}

// fail returns res as an error result: the output, then status.
func (v view) fail(res agent.Result, code int, status string) agent.Result {
	if text := v.text(); text != "" {
		status = text + "\n\n" + status
	}
	res.Content, res.Data, res.IsError = agent.Text(status), v.data(code), true
	return res
}

func (v view) data(code int) json.RawMessage {
	return agent.JSON(Output{Output: v.stdout, Stderr: v.stderr, Truncated: v.note != "", ExitCode: code})
}

func droppedNote(shown ...string) string {
	var parts []string
	for _, s := range shown {
		if s != "" {
			parts = append(parts, s)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "[Showing " + strings.Join(parts, " and ") +
		". Earlier output was dropped; redirect the output to a file and read it to see everything.]"
}

type notifyWriter struct {
	w      io.Writer
	notify func()
}

func (n *notifyWriter) Write(p []byte) (int, error) {
	written, err := n.w.Write(p)
	n.notify()
	return written, err
}
