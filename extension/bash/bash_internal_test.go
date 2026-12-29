package bash

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/xlanstar/harness/agent"
)

func ending(s string) string {
	if len(s) > 300 {
		return "…" + s[len(s)-300:]
	}
	return s
}

func TestBash(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	dir := t.TempDir()
	bash := run(local{dir: dir, shell: "sh"}, Tool{})
	call := func(t *testing.T, in args) (agent.Result, Output) {
		t.Helper()
		res, err := bash(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		var out Output
		if err := json.Unmarshal(res.Data, &out); err != nil {
			t.Fatal(err)
		}
		return res, out
	}

	t.Run("output", func(t *testing.T) {
		res, out := call(t, args{Command: "pwd -P; echo err >&2"})
		resolved, _ := filepath.EvalSymlinks(dir)
		if res.IsError || res.Text() != resolved+"\n[stderr]\nerr" || out.ExitCode != 0 {
			t.Fatalf("result = %q", res.Text())
		}
		if out.Output != resolved || out.Stderr != "err" {
			t.Fatalf("data = %+v", out)
		}
	})
	t.Run("stderr only", func(t *testing.T) {
		if res, _ := call(t, args{Command: "echo err >&2"}); res.Text() != "[stderr]\nerr" {
			t.Fatalf("text = %q", res.Text())
		}
	})
	t.Run("no output", func(t *testing.T) {
		if res, _ := call(t, args{Command: "true"}); res.Text() != "(no output)" {
			t.Fatalf("text = %q", res.Text())
		}
	})
	t.Run("exit code", func(t *testing.T) {
		res, out := call(t, args{Command: "echo bad; exit 3"})
		if !res.IsError || res.Text() != "bad\n\nCommand exited with code 3" || out.ExitCode != 3 {
			t.Fatalf("result = %q %+v", res.Text(), out)
		}
	})
	t.Run("timeout kills children", func(t *testing.T) {
		start := time.Now()
		// The background sleep holds the output pipe: without killing the
		// process group the call would wait for it.
		res, _ := call(t, args{Command: "sleep 30 & echo started; sleep 30", Timeout: 1})
		if !res.IsError || !strings.Contains(res.Text(), "started\n\nCommand timed out after 1s") {
			t.Fatalf("text = %q", res.Text())
		}
		if d := time.Since(start); d > 10*time.Second {
			t.Fatalf("took %s", d)
		}
	})
	t.Run("default timeout", func(t *testing.T) {
		timed := run(local{dir: dir, shell: "sh"}, Tool{Timeout: 100 * time.Millisecond})
		res, err := timed(t.Context(), args{Command: "sleep 5"})
		if err != nil || !strings.Contains(res.Text(), "timed out after 100ms") {
			t.Fatalf("res = %q, err = %v", res.Text(), err)
		}
	})
	t.Run("max timeout", func(t *testing.T) {
		timed := run(local{dir: dir, shell: "sh"}, Tool{MaxTimeout: 100 * time.Millisecond})
		res, err := timed(t.Context(), args{Command: "sleep 5", Timeout: 60})
		if err != nil || !strings.Contains(res.Text(), "timed out after 100ms") {
			t.Fatalf("res = %q, err = %v", res.Text(), err)
		}
	})
	t.Run("abort", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		res, err := bash(ctx, args{Command: "sleep 5"})
		if err != nil || !res.IsError || res.Text() != "Command aborted" {
			t.Fatalf("res = %q, err = %v", res.Text(), err)
		}
	})
	t.Run("splits the limit", func(t *testing.T) {
		command := fmt.Sprintf("i=1; while [ $i -le %d ]; do echo line $i; i=$((i+1)); done; echo bad >&2", MaxLines+5)
		res, out := call(t, args{Command: command})
		wantEnd := "line 2005\n[stderr]\nbad\n\n[Showing stdout lines 7-2005 of 2005. Earlier output was dropped; " +
			"redirect the output to a file and read it to see everything.]"
		if !out.Truncated || out.Stderr != "bad" || !strings.HasPrefix(out.Output, "line 7\n") ||
			!strings.HasSuffix(res.Text(), wantEnd) {
			t.Fatalf("text = %q", ending(res.Text()))
		}
	})
	t.Run("keeps the tail", func(t *testing.T) {
		command := fmt.Sprintf("i=1; while [ $i -le %d ]; do echo line $i; i=$((i+1)); done", MaxLines+5)
		res, out := call(t, args{Command: command})
		if !out.Truncated || !strings.HasPrefix(out.Output, "line 6\n") || !strings.HasSuffix(out.Output, "line 2005") ||
			!strings.Contains(res.Text(), "[Showing stdout lines 6-2005 of 2005.") {
			t.Fatalf("text = %q", ending(res.Text()))
		}
	})
	t.Run("background child", func(t *testing.T) {
		start := time.Now()
		res, _ := call(t, args{Command: "(sleep 30 &) ; echo done"})
		if res.IsError || res.Text() != "done" || time.Since(start) > 10*time.Second {
			t.Fatalf("text = %q after %s", res.Text(), time.Since(start))
		}
	})
}

// fakeEnv writes out and errOut to stdout and stderr, and returns code and
// err.
type fakeEnv struct {
	out, errOut string
	code        int
	err         error
}

func (f fakeEnv) Exec(_ context.Context, _ string, stdout, stderr io.Writer) (int, error) {
	_, _ = io.WriteString(stdout, f.out)
	_, _ = io.WriteString(stderr, f.errOut)
	return f.code, f.err
}

func TestEnv(t *testing.T) {
	const redirect = " Earlier output was dropped; redirect the output to a file and read it to see everything.]"
	longOut := strings.Repeat("x\n", MaxLines+5)
	tests := []struct {
		name        string
		env         fakeEnv
		text        string
		isError     bool
		isAmbiguous bool
	}{
		{name: "combined output", env: fakeEnv{out: "out\nerr\n"}, text: "out\nerr"},
		{name: "streams apart", env: fakeEnv{out: "out\n", errOut: "err\n"}, text: "out\n[stderr]\nerr"},
		{
			name: "long combined output does not name a stream", env: fakeEnv{out: longOut},
			text: strings.Repeat("x\n", MaxLines) + "\n[Showing lines 6-2005 of 2005." + redirect,
		},
		{
			name: "long stdout next to stderr", env: fakeEnv{out: longOut, errOut: "err\n"},
			text: strings.Repeat("x\n", MaxLines-1) + "[stderr]\nerr\n\n[Showing stdout lines 7-2005 of 2005." + redirect,
		},
		{
			name: "did not run", env: fakeEnv{err: errors.New("no container")},
			text: "Command failed: no container", isError: true,
		},
		{
			name: "may have run", env: fakeEnv{out: "half", err: fmt.Errorf("exec stream lost: %w", agent.ErrOutcomeUnknown)},
			text: "half\n\nCommand failed: exec stream lost: agent: outcome unknown", isError: true, isAmbiguous: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := run(tt.env, Tool{})(t.Context(), args{Command: "x"})
			if err != nil || res.Text() != tt.text || res.IsError != tt.isError || agent.IsAmbiguous(res) != tt.isAmbiguous {
				t.Fatalf("res = %q error=%v ambiguous=%v, err = %v", res.Text(), res.IsError, agent.IsAmbiguous(res), err)
			}
		})
	}
}

func TestTool_timeout(t *testing.T) {
	tests := []struct {
		name    string
		tool    Tool
		seconds int
		want    time.Duration
	}{
		{name: "no limit", want: 0},
		{name: "default", tool: Tool{Timeout: time.Minute}, want: time.Minute},
		{name: "model", tool: Tool{Timeout: time.Minute}, seconds: 5, want: 5 * time.Second},
		{name: "capped model", tool: Tool{MaxTimeout: time.Minute}, seconds: 600, want: time.Minute},
		{name: "capped default", tool: Tool{Timeout: time.Hour, MaxTimeout: time.Minute}, want: time.Minute},
		{name: "cap when unlimited", tool: Tool{MaxTimeout: time.Minute}, want: time.Minute},
		{name: "huge", seconds: math.MaxInt, want: time.Duration(math.MaxInt64/int64(time.Second)) * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.tool.timeout(tt.seconds); got != tt.want {
				t.Fatalf("timeout = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestShare(t *testing.T) {
	tests := []struct {
		name               string
		a, b, wantA, wantB int
	}{
		{name: "both fit", a: 3, b: 4, wantA: 3, wantB: 4},
		{name: "a small", a: 2, b: 50, wantA: 2, wantB: 8},
		{name: "b small", a: 50, b: 2, wantA: 8, wantB: 2},
		{name: "both large", a: 50, b: 50, wantA: 5, wantB: 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if a, b := share(tt.a, tt.b, 10); a != tt.wantA || b != tt.wantB {
				t.Fatalf("share = %d, %d", a, b)
			}
		})
	}
}
