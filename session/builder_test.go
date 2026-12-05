package session_test

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"slices"
	"strings"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

func TestOnInputAndBeforeRun(t *testing.T) {
	var causes []session.Cause
	hooks := ext(func(b *session.Builder) error {
		b.OnInput(func(ctx context.Context, in session.Input) session.InputAction {
			if strings.HasPrefix(in.Msg.Text(), "/model ") {
				setThinking := session.SetModel{Thinking: ai.ThinkingLow}
				return session.InputAction{Handled: true, Commands: []session.Command{setThinking}}
			}
			msg := ai.UserText(strings.ToUpper(in.Msg.Text()))
			return session.InputAction{Msg: &msg}
		})
		b.BeforeRun(func(ctx context.Context, run session.RunInfo) []session.Command {
			causes = append(causes, run.Cause)
			if run.Cause != session.CauseInput {
				return nil
			}
			return []session.Command{session.AppendCustom{Type: "now", Content: agent.Text("time: noon")}}
		})
		return nil
	})
	m := Script(Reply("ok"))
	sess := open(t, memstore.New(), model(m), hooks)
	do(t, sess, send("u0", "/model low"))
	if e := last(drain(t, sess)); e.Reason != session.ReasonIdle {
		t.Fatalf("handled input ran the model: %+v", e)
	}
	if sess.State().Thinking != ai.ThinkingLow {
		t.Fatal("OnInput command not applied")
	}
	do(t, sess, send("u1", "hello"))
	drain(t, sess)
	req := m.Requests()[0]
	if roles(req.Messages) != "system,user,user" ||
		req.Messages[1].Text() != "HELLO" ||
		req.Messages[2].Text() != "time: noon" {
		t.Fatalf("request = %s %q", roles(req.Messages), req.Messages[1].Text())
	}
	if !slices.Equal(causes, []session.Cause{session.CauseInput}) {
		t.Fatalf("causes = %v", causes)
	}
}

// rejectBad rejects arguments that contain "bad".
type rejectBad struct{}

func (rejectBad) Validate(_ agent.ToolSpec, args json.RawMessage) error {
	if strings.Contains(string(args), "bad") {
		return errors.New("rejected")
	}
	return nil
}

// fallbackAndValidator installs a fallback twice, so the last one must win,
// and an argument validator.
func fallbackAndValidator() []session.Extension {
	fallback := func(label string) session.Extension {
		return ext(func(b *session.Builder) error {
			spec := agent.ToolSpec{Replay: agent.ReplaySafe}
			b.SetToolFallback(spec, func(_ context.Context, call agent.Call) agent.Result {
				return agent.TextResult(label + " " + call.Name + " " + string(call.Args))
			})
			return nil
		})
	}
	m := Script(
		Calls("", Call("c1", "remote", `{"x":1}`), Call("c2", "echo", `{"text":"bad"}`)),
		Reply("done"),
	)
	validator := ext(func(b *session.Builder) error {
		b.SetArgsValidator(rejectBad{})
		return nil
	})
	return []session.Extension{model(m), tools(Echo("echo")), fallback("first"), fallback("last"), validator}
}

// TestSetToolFallbackAndSetArgsValidator pins that both setters reach the
// Executor, the last SetToolFallback winning.
func TestSetToolFallbackAndSetArgsValidator(t *testing.T) {
	sess := open(t, memstore.New(), fallbackAndValidator()...)
	do(t, sess, send("u", "go"))
	drain(t, sess)

	results := sess.State().ToolResults()
	if len(results) != 2 {
		t.Fatalf("results = %+v, want two", results)
	}
	if got, expected := results[0].Text(), `last remote {"x":1}`; got != expected {
		t.Errorf("fallback result = %q, want %q", got, expected)
	}
	if got, expected := results[1].Text(), "invalid arguments for echo: rejected"; got != expected {
		t.Errorf("validated result = %q, want %q", got, expected)
	}
	if got := sess.State().Tools; !slices.Equal(got, []string{"echo"}) {
		t.Errorf("active tools = %q, want only echo", got)
	}
}

// TestRecoveryEquivalenceWithToolFallback pins that a fallback call that
// started before a crash is replayed by FallbackSpec.Replay.
func TestRecoveryEquivalenceWithToolFallback(t *testing.T) {
	CheckRecovery(t, Scenario{Extensions: fallbackAndValidator, Inputs: []session.Command{send("u", "go")}})
}

func TestBeforeSettleContinue(t *testing.T) {
	guard := ext(func(b *session.Builder) error {
		b.BeforeSettle(func(ctx context.Context, st session.State) []session.Command {
			if len(st.Custom("reminder")) >= 2 {
				return nil
			}
			return []session.Command{
				session.AppendCustom{Type: "reminder", Content: agent.Text("keep going")},
				session.Continue{},
			}
		})
		return nil
	})
	m := Script(Reply("one"), Reply("two"), Reply("three"))
	sess := open(t, memstore.New(), model(m), guard)
	do(t, sess, send("u", "go"))
	if e := last(drain(t, sess)); e.Text != "three" {
		t.Fatalf("last = %+v", e)
	}
	if got := len(sess.State().Custom("reminder")); got != 2 {
		t.Fatalf("reminders = %d", got)
	}
}

func TestBeforeSettleEnd(t *testing.T) {
	exts := func() []session.Extension {
		end := ext(func(b *session.Builder) error {
			b.BeforeSettle(func(context.Context, session.State) []session.Command {
				return []session.Command{session.Continue{}, session.End{Reason: "done"}}
			})
			return nil
		})
		return []session.Extension{model(Script(Reply("one"), Reply("never"))), end}
	}
	sess := open(t, memstore.New(), exts()...)
	do(t, sess, send("u", "go"))
	if e := last(drain(t, sess)); e.Reason != "done" || e.Text != "one" {
		t.Fatalf("last = %+v", e)
	}
	CheckRecovery(t, Scenario{Extensions: exts, Inputs: []session.Command{send("u", "go")}})
}

func TestModelInfoFrom(t *testing.T) {
	if _, ok := session.ModelInfoFrom(context.Background()); ok {
		t.Fatal("ModelInfoFrom outside a session reported a model")
	}
	var seen []string
	record := func(ctx context.Context, where string) {
		if info, ok := session.ModelInfoFrom(ctx); ok && info.ID == "fake-1" && info.ContextWindow == 100_000 {
			seen = append(seen, where)
		}
	}
	probe := Echo("probe")
	probe.Fn = func(ctx context.Context, _ json.RawMessage) agent.Result {
		record(ctx, "tool")
		return agent.TextResult("ok")
	}
	hooks := ext(func(b *session.Builder) error {
		b.BeforeRun(func(ctx context.Context, _ session.RunInfo) []session.Command {
			record(ctx, "before run")
			return nil
		})
		b.WrapModel(func(next agent.ModelFunc) agent.ModelFunc {
			return func(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
				record(ctx, "model")
				return next(ctx, req)
			}
		})
		b.ToolGate(func(ctx context.Context, _ agent.Call) agent.Verdict { record(ctx, "gate"); return agent.Allow() })
		b.AfterIteration(func(ctx context.Context, _ session.Iteration) []session.Command {
			record(ctx, "after iteration")
			return nil
		})
		b.BeforeSettle(func(ctx context.Context, _ session.State) []session.Command {
			record(ctx, "before settle")
			return nil
		})
		b.BeforeModel(func(ctx context.Context, _ session.ModelPoint) []session.Command {
			record(ctx, "before model")
			return nil
		})
		return nil
	})
	m := Script(Calls("", Call("c1", "probe", `{"text":"x"}`)), Reply("done"))
	sess := open(t, memstore.New(), model(m), tools(probe), hooks)
	do(t, sess, send("u", "go"))
	drain(t, sess)
	for _, where := range []string{
		"before run", "before model", "model", "gate", "tool", "after iteration", "before settle",
	} {
		if !slices.Contains(seen, where) {
			t.Errorf("no model info in %s (seen in %v)", where, seen)
		}
	}
}
