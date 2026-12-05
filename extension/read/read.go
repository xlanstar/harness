// Package read provides the read tool of a coding agent, after pi
// (earendil-works/pi): text files paged with offset and limit, and images.
//
//	session.Open(ctx, store, "", read.Tool{Dir: root}, ...)
//
// The tool does not confine paths; it reads anything the user running the
// agent can. It is annotated ReadOnly, so the kernel may run several reads
// in parallel.
package read

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/xlanstar/harness/extension/internal/size"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/agent/tool"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/extension/internal/workdir"
	"github.com/xlanstar/harness/session"
)

// Limits of one read. Text is cut at MaxLines lines or MaxBytes bytes,
// whichever is hit first; larger images are refused, as providers reject
// them.
const (
	MaxLines      = 2000
	MaxBytes      = 50 * 1024
	MaxImageBytes = 5 << 20
)

// Env is where files are read. Implement it to read in a container or over
// SSH. Paths are passed as the model wrote them.
type Env interface {
	ReadFile(ctx context.Context, path string) ([]byte, error)
}

// Tool is an Extension that adds the read tool.
type Tool struct {
	// Dir is the directory relative paths resolve against. Empty means the
	// current directory of the process. Unused when Env is set.
	Dir string
	// Env replaces the local file system.
	Env Env
}

var _ session.Extension = Tool{}

// Name implements the optional extension name.
func (Tool) Name() string { return "read" }

// Install implements session.Extension.
func (t Tool) Install(b *session.Builder) error {
	env := t.Env
	if env == nil {
		env = local(t.Dir)
	}
	b.AddTool(tool.MustNew(agent.ToolSpec{
		Name: "read",
		Description: fmt.Sprintf("Read the contents of a file. Supports text files and images (png, jpeg, gif, webp). "+
			"Images are sent as attachments. For text files, output is truncated to %d lines or %dKB (whichever is hit first). "+
			"Use offset/limit for large files. When you need the full file, continue with offset until complete. "+
			"Use read to examine files instead of cat or sed.", MaxLines, MaxBytes/1024),
		Annotations: agent.Annotations{ReadOnly: true, Idempotent: true},
		Replay:      agent.ReplaySafe,
	}, run(env)))
	return nil
}

type local string

func (dir local) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resolved, err := workdir.Resolve(string(dir), path)
	if err != nil {
		return nil, err
	}
	// Only regular files: a FIFO would block past ctx, and a device such
	// as /dev/zero would never end.
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return os.ReadFile(resolved) //nolint:gosec // G304: reading the model's path is this tool's purpose
}

// binarySniffLen is how much of a file is searched for a NUL byte to tell
// binary from text.
const binarySniffLen = 8000

type args struct {
	Path   string `json:"path" jsonschema:"Path to the file to read (relative or absolute)"`
	Offset int    `json:"offset,omitempty" jsonschema:"Line number to start reading from (1-indexed)"`
	Limit  int    `json:"limit,omitempty" jsonschema:"Maximum number of lines to read"`
}

func run(env Env) tool.Func[args, agent.Result] {
	return func(ctx context.Context, in args) (agent.Result, error) {
		if in.Offset < 0 || in.Limit < 0 {
			return agent.Result{}, errors.New("offset and limit must not be negative")
		}
		data, err := env.ReadFile(ctx, in.Path)
		if err != nil {
			return agent.Result{}, err
		}
		if mt := imageType(data); mt != "" {
			if len(data) > MaxImageBytes {
				return agent.Result{}, fmt.Errorf("%s is a %s image of %s, larger than the %s limit; shrink it first",
					in.Path, mt, size.Format(len(data)), size.Format(MaxImageBytes))
			}
			return agent.Result{Content: []ai.Part{
				ai.TextPart("Read image file [" + mt + "]"),
				{Type: ai.PartImage, MediaType: mt, Data: data},
			}}, nil
		}
		if bytes.IndexByte(data[:min(len(data), binarySniffLen)], 0) >= 0 {
			return agent.Result{}, fmt.Errorf("%s is a binary file", in.Path)
		}
		text, err := page(in, data)
		if err != nil {
			return agent.Result{}, err
		}
		return agent.TextResult(text), nil
	}
}

// page returns the lines selected by offset and limit, cut to MaxLines and
// MaxBytes, with a note telling the model how to continue. Lines are walked
// in place and only those examined are copied: splitting the whole file
// cost up to 18 times its size (a file of empty lines).
func page(in args, data []byte) (string, error) {
	if len(data) == 0 {
		return "(empty file)", nil
	}
	data = bytes.TrimSuffix(data, []byte("\n"))
	total := bytes.Count(data, []byte("\n")) + 1
	start := max(in.Offset-1, 0)
	if start >= total {
		return "", fmt.Errorf("offset %d is beyond the end of %s (%d lines total)", in.Offset, in.Path, total)
	}
	end := total
	if in.Limit > 0 {
		end = min(start+in.Limit, total)
	}
	rest := data
	for range start {
		rest = rest[bytes.IndexByte(rest, '\n')+1:] // start < total: the newline exists
	}
	// Lines are written from data: a string per line cost an allocation
	// for every line shown.
	next := func() []byte {
		line := rest
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line, rest = rest[:i], rest[i+1:]
		}
		if !utf8.Valid(line) {
			line = bytes.ToValidUTF8(line, []byte("\uFFFD"))
		}
		return line
	}

	var b strings.Builder
	var shown int
	var overflowLen int // only reported when the first line alone exceeds MaxBytes
	for i := start; i < end && shown < MaxLines; i++ {
		line := next()
		size := len(line)
		if shown > 0 {
			size++
		}
		if b.Len()+size > MaxBytes {
			overflowLen = len(line)
			break
		}
		if shown > 0 {
			b.WriteByte('\n')
		}
		b.Write(line)
		shown++
	}
	first, last := start+1, start+shown
	switch {
	case shown == 0:
		return fmt.Sprintf("[Line %d is %s, larger than the %s limit. Use bash: sed -n '%dp' %s | head -c %d]",
			first, size.Format(overflowLen), size.Format(MaxBytes), first, in.Path, MaxBytes), nil
	case last < end && shown == MaxLines:
		fmt.Fprintf(&b, "\n\n[Showing lines %d-%d of %d. Use offset=%d to continue.]", first, last, total, last+1)
	case last < end:
		fmt.Fprintf(&b, "\n\n[Showing lines %d-%d of %d (%s limit). Use offset=%d to continue.]",
			first, last, total, size.Format(MaxBytes), last+1)
	case end < total:
		fmt.Fprintf(&b, "\n\n[%d more lines in file. Use offset=%d to continue.]", total-end, end+1)
	}
	return b.String(), nil
}

// imageType returns the media type of an image format models accept, or "".
func imageType(b []byte) string {
	isWebP := len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP"
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(b, []byte("\xff\xd8\xff")):
		return "image/jpeg"
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return "image/gif"
	case isWebP:
		return "image/webp"
	}
	return ""
}
