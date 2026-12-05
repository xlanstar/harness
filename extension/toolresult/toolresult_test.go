package toolresult_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/agent/agenttest"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/toolresult"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/filestore"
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
	hasKeptTen := strings.Count(out, "line\n") == 10 && strings.Contains(out, "10 of 100 lines")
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
		keepTail bool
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
			name:     "keep tail: rune split at the cut is dropped",
			output:   strings.Repeat("a", 20) + "é" + strings.Repeat("a", 9),
			keepTail: true,
			expected: strings.Repeat("a", 9),
		},
		{
			name:     "keep tail: stray continuation bytes are kept",
			output:   strings.Repeat("\x80", 20),
			keepTail: true,
			expected: strings.Repeat("\x80", 10),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			next := func(context.Context, agent.Call) agent.Result { return agent.TextResult(tt.output) }
			tr := toolresult.Truncator{MaxBytes: 10, KeepTail: tt.keepTail}

			got := tr.Middleware()(next)(t.Context(), agent.Call{ID: "c1"}).Text()

			kept, _, _ := strings.Cut(got, "\n[output truncated")
			if tt.keepTail {
				_, kept, _ = strings.Cut(got, "]\n")
			}
			if kept != tt.expected {
				t.Errorf("kept %q, want %q (result %q)", kept, tt.expected, got)
			}
		})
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

	wantText := strings.Repeat("a\n", 6) + strings.Repeat("b\n", 4) +
		"[output truncated: showing the first 10 of 12 lines (20 of 24 bytes)]"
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
		return agent.TextResult(strings.Repeat("line\n", 99) + "last\n")
	}}
	var saved string
	tr := toolresult.Truncator{MaxLines: 10, KeepTail: true, Save: func(_ context.Context, call agent.Call, full string) (string, error) {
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
	wantNote := "[output truncated: showing the last 10 of 100 lines (50 of 500 bytes); full output: /tmp/c1]"
	if !strings.HasPrefix(out, wantNote+"\n") || !strings.HasSuffix(out, "line\nlast") || len(saved) != 500 {
		t.Fatalf("recorded result = %q, saved %d bytes", out, len(saved))
	}
}

func FuzzTruncator_Middleware(f *testing.F) {
	f.Add("aaaaaaaaaé", false)
	f.Add("éaaaaaaaaaaa", true)
	f.Add("\xff\x80\x80aaaaaaaaaa", false)
	f.Add("line\nline\n世界世界世界", true)
	f.Fuzz(func(t *testing.T, output string, keepTail bool) {
		const maxBytes = 10
		next := func(context.Context, agent.Call) agent.Result { return agent.TextResult(output) }
		tr := toolresult.Truncator{MaxBytes: maxBytes, MaxLines: 3, KeepTail: keepTail}

		got := tr.Middleware()(next)(t.Context(), agent.Call{ID: "c1"}).Text()

		kept, note, isTruncated := strings.Cut(got, "\n[output truncated")
		if keepTail {
			note, kept, isTruncated = strings.Cut(got, "]\n")
		}
		if !isTruncated {
			if got != output {
				t.Fatalf("untruncated result %q, want %q", got, output)
			}
			return
		}
		if len(kept) > maxBytes {
			t.Fatalf("kept %d bytes, more than %d (%q)", len(kept), maxBytes, note)
		}
		if utf8.ValidString(output) && !utf8.ValidString(kept) {
			t.Fatalf("kept %q is not valid UTF-8", kept)
		}
	})
}
