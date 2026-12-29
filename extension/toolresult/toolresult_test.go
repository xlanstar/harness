package toolresult_test

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/agent/agenttest"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/bash"
	"github.com/xlanstar/harness/extension/toolresult"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/filestore"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

func TestTruncator(t *testing.T) {
	big := Tool{ToolSpec: agent.ToolSpec{Name: "big"}, Fn: func(context.Context, json.RawMessage) agent.Result {
		return agent.TextResult(strings.Repeat("line\n", 100))
	}}
	var saved string
	tr := toolresult.Truncator{MaxLines: 10, Save: func(_ context.Context, call agent.Call, full string) (string, error) {
		saved = full
		return "/tmp/" + call.ID, nil
	}}
	m := Script(Calls("", Call("c1", "big", `{}`)), Reply("ok"))
	st, err := filestore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	exts := []session.Extension{
		ext(func(b *session.Builder) error { b.AddModel("m", m); b.AddTool(big); return nil }),
		tr,
	}
	sess, err := session.Open(context.Background(), st, "", exts...)
	if err != nil {
		t.Fatal(err)
	}
	_ = sess.Do(context.Background(), session.Send{ID: "u", Msg: ai.UserText("go")})
	if _, err := Drain(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	out := sess.State().Messages[2].Text()
	hasKeptTen := strings.Count(out, "line\n") == 10 && strings.Contains(out, "first 8 and last 2 of 100 lines")
	if !hasKeptTen || !strings.Contains(out, "full output: /tmp/c1") || len(saved) != 500 {
		t.Fatalf("truncated = %q", out)
	}

	// The file store persists across opens.
	again, err := filestore.Open(st.Dir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = again.Close() }()
	reopened, err := session.Open(context.Background(), again, "", exts...)
	if err != nil {
		t.Fatal(err)
	}
	if Snapshot(reopened.State()) != Snapshot(sess.State()) {
		t.Fatal("reloaded state differs")
	}
}

func TestTruncator_Middleware_cutInsideALine(t *testing.T) {
	tests := []struct {
		name     string
		output   string
		expected string
	}{
		{
			name:     "rune split at the cut is dropped",
			output:   strings.Repeat("a", 9) + "é" + strings.Repeat("a", 20),
			expected: strings.Repeat("a", 9),
		},
		{
			name:     "invalid byte before the cut is kept",
			output:   "\xff" + strings.Repeat("a", 20),
			expected: "\xff" + strings.Repeat("a", 9),
		},
		{
			name:     "stray continuation bytes are kept",
			output:   strings.Repeat("\x80", 20),
			expected: strings.Repeat("\x80", 10),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			next := func(context.Context, agent.Call) agent.Result { return agent.TextResult(tt.output) }
			tr := toolresult.Truncator{MaxBytes: 10}

			got := tr.Middleware()(next)(t.Context(), agent.Call{ID: "c1"}).Text()

			kept, _, _ := strings.Cut(got, "\n[output truncated")
			if kept != tt.expected {
				t.Errorf("kept %q, want %q (result %q)", kept, tt.expected, got)
			}
		})
	}
}

func TestTruncator_Middleware_bothEnds(t *testing.T) {
	tests := []struct {
		name     string
		output   string
		expected string
	}{
		{
			name:   "the head gets what a short tail leaves",
			output: strings.Repeat("a\n", 30) + strings.Repeat("b", 9) + "\nend",
			expected: strings.Repeat("a\n", 18) +
				"[output truncated: showing the first 18 and last 1 of 32 lines (39 of 73 bytes)]\nend",
		},
		{
			name:   "a huge first line leaves the tail",
			output: strings.Repeat("a", 100) + "\n\nexit 1",
			expected: strings.Repeat("a", 33) +
				"\n[output truncated: showing the first 1 and last 2 of 3 lines (40 of 108 bytes)]\n\nexit 1",
		},
		{
			name:   "no tail without room for the last line",
			output: strings.Repeat("a\n", 30) + strings.Repeat("b", 11),
			expected: strings.Repeat("a\n", 20) +
				"[output truncated: showing the first 20 of 31 lines (40 of 71 bytes)]",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			next := func(context.Context, agent.Call) agent.Result { return agent.TextResult(tt.output) }
			tr := toolresult.Truncator{MaxBytes: 40}

			got := tr.Middleware()(next)(t.Context(), agent.Call{ID: "c1"}).Text()

			if got != tt.expected {
				t.Errorf("result = %q, want %q", got, tt.expected)
			}
		})
	}
}

// failingEnv is a bash.Env whose command prints more than the tool keeps
// and fails.
type failingEnv struct{}

func (failingEnv) Exec(_ context.Context, _ string, stdout, _ io.Writer) (int, error) {
	_, err := io.WriteString(stdout, strings.Repeat("x\n", bash.MaxLines+5))
	return 3, err
}

// TestTruncator_bash cuts a result the bash tool already cut to the same
// limits: the exit status after the output is kept.
func TestTruncator_bash(t *testing.T) {
	m := Script(Calls("", Call("c1", "bash", `{"command":"x"}`)), Reply("ok"))
	sess, err := session.Open(t.Context(), memstore.New(), "",
		ext(func(b *session.Builder) error { b.AddModel("m", m); return nil }),
		bash.Tool{Env: failingEnv{}},
		toolresult.Truncator{},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Do(t.Context(), session.Send{ID: "u", Msg: ai.UserText("go")}); err != nil {
		t.Fatal(err)
	}
	if _, err := Drain(t.Context(), sess); err != nil {
		t.Fatal(err)
	}
	out := sess.State().Messages[2].Text()
	if !strings.Contains(out, "[output truncated") || !strings.HasSuffix(out, "Command exited with code 3") {
		t.Fatalf("result ends with %q, want it truncated with the exit status kept", out[max(0, len(out)-200):])
	}
}

func TestTruncator_Middleware_textParts(t *testing.T) {
	image := ai.Part{Type: ai.PartImage, MediaType: "image/png", Data: []byte{1}}
	next := func(context.Context, agent.Call) agent.Result {
		return agent.Result{Content: []ai.Part{
			ai.TextPart(strings.Repeat("a\n", 6)),
			image,
			ai.TextPart(strings.Repeat("b\n", 6)),
		}}
	}
	tr := toolresult.Truncator{MaxLines: 10}

	got := tr.Middleware()(next)(t.Context(), agent.Call{ID: "c1"}).Content

	wantText := strings.Repeat("a\n", 6) + strings.Repeat("b\n", 2) +
		"[output truncated: showing the first 8 and last 2 of 12 lines (20 of 24 bytes)]\n" +
		strings.Repeat("b\n", 2)
	if len(got) != 2 || got[0].Text != wantText || got[1].Type != ai.PartImage {
		t.Fatalf("content = %+v, want the text %q and the image", got, wantText)
	}
}

// executorHooks are the agent.Hooks of a turn executor that only calls its
// model, without package session.
type executorHooks struct{ model agent.ModelFunc }

func (h executorHooks) PrepareModel(context.Context, error) (agent.Prepared, error) {
	return agent.Prepared{Model: h.model}, nil
}

func (executorHooks) AfterIteration(context.Context, agent.Iteration) (agent.Control, error) {
	return agent.Control{}, nil
}

func (executorHooks) BeforeSettle(context.Context) (agent.Control, error) {
	return agent.Control{}, nil
}

// TestTruncator_Middleware_turnExecutor runs a turn through agent.Loop with
// Middleware, without package session: the recorded result is the
// truncated one.
func TestTruncator_Middleware_turnExecutor(t *testing.T) {
	big := Tool{ToolSpec: agent.ToolSpec{Name: "big"}, Fn: func(context.Context, json.RawMessage) agent.Result {
		return agent.TextResult("first\n" + strings.Repeat("line\n", 99))
	}}
	var saved string
	tr := toolresult.Truncator{MaxLines: 10, Save: func(_ context.Context, call agent.Call, full string) (string, error) {
		saved = full
		return "/tmp/" + call.ID, nil
	}}
	exec, err := agent.NewExecutor([]agent.Tool{big}, nil, []agent.ToolMiddleware{tr.Middleware()})
	if err != nil {
		t.Fatal(err)
	}
	m := Script(Calls("", Call("c1", "big", `{}`)), Reply("ok"))
	m.ByCall = true // the hooks send an empty request every time
	rec := &agenttest.Recorder{}
	loop := agent.Loop{
		Exec:   exec,
		Hooks:  executorHooks{model: m.Stream},
		Commit: rec.Commit,
		Emit:   func(agent.Event) {},
	}
	outcome, err := loop.Run(t.Context(), agent.Start{})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Status != agent.StatusSettled {
		t.Fatalf("outcome = %+v", outcome)
	}
	var out string
	for _, f := range rec.Facts() {
		if f.Kind == agent.FactToolResult && f.CallID == "c1" {
			out = ai.PartsText(f.Message.Content)
		}
	}
	want := "first\n" + strings.Repeat("line\n", 7) +
		"[output truncated: showing the first 8 and last 2 of 100 lines (51 of 501 bytes); full output: /tmp/c1]\n" +
		strings.Repeat("line\n", 2)
	if out != want || len(saved) != 501 {
		t.Fatalf("recorded result = %q, saved %d bytes", out, len(saved))
	}
}

func FuzzTruncator_Middleware(f *testing.F) {
	f.Add("aaaaaaaaaé")
	f.Add("éaaaaaaaaaaa")
	f.Add("\xff\x80\x80aaaaaaaaaa")
	f.Add("line\nline\n世界世界世界")
	f.Add("世界世界世界世界\nend")
	f.Fuzz(func(t *testing.T, output string) {
		const maxBytes = 16
		next := func(context.Context, agent.Call) agent.Result { return agent.TextResult(output) }
		tr := toolresult.Truncator{MaxBytes: maxBytes, MaxLines: 4}

		got := tr.Middleware()(next)(t.Context(), agent.Call{ID: "c1"}).Text()

		if got == output {
			return
		}
		head, rest, _ := strings.Cut(got, "\n[output truncated")
		note, tail, _ := strings.Cut(rest, "]\n")
		if len(head)+len(tail) > maxBytes {
			t.Fatalf("kept %d bytes, more than %d (%q)", len(head)+len(tail), maxBytes, note)
		}
		if !strings.HasPrefix(output, head) || !strings.HasSuffix(output, tail) {
			t.Fatalf("kept %q and %q, want the two ends of %q", head, tail, output)
		}
		if utf8.ValidString(output) && !utf8.ValidString(head+tail) {
			t.Fatalf("kept %q and %q, not valid UTF-8", head, tail)
		}
	})
}
