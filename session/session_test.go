package session_test

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

// ext adapts a function to session.Extension.
type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

func model(m ai.ChatModel) session.Extension {
	return ext(func(b *session.Builder) error {
		b.AddModel("main", m)
		b.AddSection("base", "You are a test agent.")
		return nil
	})
}

func tools(ts ...agent.Tool) session.Extension {
	return ext(func(b *session.Builder) error {
		for _, t := range ts {
			b.AddTool(t)
		}
		return nil
	})
}

func send(id, text string) session.Send {
	return session.Send{ID: id, Msg: ai.UserText(text)}
}

func open(t *testing.T, st session.Store, exts ...session.Extension) *session.Session {
	t.Helper()
	sess, err := session.Open(context.Background(), st, "", exts...)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func do(t *testing.T, sess *session.Session, cmds ...session.Command) {
	t.Helper()
	for _, c := range cmds {
		if err := sess.Do(context.Background(), c); err != nil {
			t.Fatalf("Do(%T): %v", c, err)
		}
	}
}

func drain(t *testing.T, sess *session.Session) []agent.Event {
	t.Helper()
	evs, err := Drain(context.Background(), sess)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return evs
}

func last(evs []agent.Event) agent.Event { return evs[len(evs)-1] }

func roles(msgs []ai.Message) string {
	var out []string
	for _, m := range msgs {
		out = append(out, string(m.Role))
	}
	return strings.Join(out, ",")
}

// stepsOf returns every step of st in write order.
func stepsOf(t testing.TB, st session.Tree) []session.Step {
	t.Helper()
	steps, err := st.Steps(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return steps
}

func kinds(t testing.TB, st *memstore.Store) string {
	t.Helper()
	var out []string
	for _, s := range stepsOf(t, st) {
		out = append(out, string(s.Kind))
	}
	return strings.Join(out, ",")
}

func TestSimpleTurn(t *testing.T) {
	m := Script(Reply("hello there"))
	st := memstore.New()
	persona := ext(func(b *session.Builder) error { b.AddSection("persona", "You are terse."); return nil })
	sess := open(t, st, model(m), persona)
	want := "You are a test agent.\n\nYou are terse."
	do(t, sess, send("u1", "hi"))
	evs := drain(t, sess)

	if e := last(evs); e.Kind != agent.EventDone || e.Text != "hello there" || e.Reason != agent.ReasonStop {
		t.Fatalf("last event = %+v", e)
	}
	var text strings.Builder
	for _, e := range evs {
		if e.Kind == agent.EventTextDelta {
			text.WriteString(e.Text)
		}
	}
	if text.String() != "hello there" {
		t.Fatalf("deltas = %q", text.String())
	}
	s := sess.State()
	if !s.Settled || roles(s.Messages) != "system,user,assistant" {
		t.Fatalf("state: settled=%v roles=%s", s.Settled, roles(s.Messages))
	}
	if got := kinds(t, st); got != "message,loadout,message,settled" {
		t.Fatalf("steps = %s", got)
	}
	req := m.Requests()[0]
	if req.Messages[0].Text() != want || req.Model != "fake-1" {
		t.Fatalf("request = %+v", req)
	}

	// Settled and no new input: Done at once, nothing written.
	n := st.Len()
	evs = drain(t, open(t, st, model(m), persona))
	if e := last(evs); e.Kind != agent.EventDone || e.Reason != session.ReasonSettled || e.Text != "hello there" {
		t.Fatalf("rerun = %+v", e)
	}
	if st.Len() != n {
		t.Fatal("rerun wrote steps")
	}
	// Send is idempotent by ID.
	sess = open(t, st, model(m), persona)
	do(t, sess, send("u1", "hi"))
	if st.Len() != n {
		t.Fatal("duplicate send was written")
	}
}

func TestDoValidation(t *testing.T) {
	sess := open(t, memstore.New(), model(Script()))
	for _, c := range []session.Command{
		session.Continue{},
		session.End{},
		session.SetTools{Enable: []string{"x"}},
		session.EditContext{},
		session.AppendCustom{},
		session.Compact{},
		nil,
		session.Send{Msg: ai.UserText("hi"), Mode: session.Mode(42)},
	} {
		if err := sess.Do(context.Background(), c); err == nil {
			t.Errorf("Do(%T) accepted", c)
		}
	}
	if _, err := session.Open(context.Background(), memstore.New(), ""); err == nil {
		t.Error("Open without model succeeded")
	}
	dup := tools(Echo("x"), Echo("x"))
	if _, err := session.Open(context.Background(), memstore.New(), "", model(Script()), dup); err == nil {
		t.Error("duplicate tools accepted")
	}
}

func TestDoAbortWhileIdle(t *testing.T) {
	abortOnInput := ext(func(b *session.Builder) error {
		b.OnInput(func(context.Context, session.Input) session.InputAction {
			return session.InputAction{Commands: []session.Command{session.Abort{Reason: "hook"}}}
		})
		return nil
	})
	sess := open(t, memstore.New(), model(Script(Reply("hi"))), abortOnInput)
	if err := sess.Do(context.Background(), session.Abort{Reason: "user"}); !errors.Is(err, session.ErrNotRunning) {
		t.Fatalf("Do(Abort) while idle = %v, want ErrNotRunning", err)
	}
	// An Abort an OnInput hook attaches to an idle Send has no run to cancel.
	do(t, sess, send("u", "go"))
	if !sess.State().IsSent("u") {
		t.Fatal("the Send was not written")
	}
	if e := last(drain(t, sess)); e.Reason != agent.ReasonStop || e.Text != "hi" {
		t.Fatalf("run after the Send = %+v", e)
	}
}

func approval() session.Extension {
	return ext(func(b *session.Builder) error {
		b.ToolGate(func(ctx context.Context, call agent.Call) agent.Verdict {
			if !call.Spec.Annotations.MayDestroy() {
				return agent.Allow()
			}
			if p, ok := agent.ResumeFrom(ctx); ok {
				var d struct{ Approved bool }
				_ = json.Unmarshal(p, &d)
				if d.Approved {
					return agent.Allow()
				}
				return agent.Block("denied: " + call.Name)
			}
			return agent.Verdict{Suspend: &agent.Suspend{Reason: "approval", Detail: agent.JSON(call.Args)}}
		})
		return nil
	})
}

func TestGateSuspendResume(t *testing.T) {
	var deletes atomic.Int32
	del := Tool{
		ToolSpec: agent.ToolSpec{Name: "rm", Annotations: agent.Annotations{Destructive: true}},
		Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
			if _, ok := agent.ResumeFrom(ctx); ok {
				return agent.ErrorResult("tool must not see the gate's payload")
			}
			deletes.Add(1)
			return agent.TextResult("deleted")
		},
	}
	exts := func(m ai.ChatModel) []session.Extension {
		return []session.Extension{model(m), approval(), tools(del, Echo("echo"))}
	}
	for _, approve := range []bool{true, false} {
		deletes.Store(0)
		m := Script(Calls("", Call("c1", "rm", `{}`), Call("c2", "echo", `{"text":"hi"}`)), Reply("finished"))
		st := memstore.New()
		sess := open(t, st, exts(m)...)
		do(t, sess, send("u", "clean up"))
		evs := drain(t, sess)
		e := last(evs)
		if e.Kind != agent.EventDone ||
			e.Reason != session.ReasonSuspended ||
			len(e.Pending) != 1 ||
			e.Pending[0] != "c1" {
			t.Fatalf("expected suspension, got %+v", e)
		}
		isDone := func(ev agent.Event) bool { return ev.Kind == agent.EventDone }
		if i := slices.IndexFunc(evs, isDone); i != len(evs)-1 {
			t.Fatalf("Done at %d of %d events", i, len(evs))
		}
		s := sess.State()
		if len(s.Pending) != 1 || s.Pending[0].Reason != "approval" || s.Settled {
			t.Fatalf("pending = %+v", s.Pending)
		}
		if roles(s.Messages) != "system,user,assistant,tool" { // echo ran
			t.Fatalf("roles = %s", roles(s.Messages))
		}
		// Rerun without Resume: still suspended.
		if e := last(drain(t, open(t, st, exts(m)...))); e.Reason != session.ReasonSuspended {
			t.Fatalf("rerun = %+v", e)
		}

		// A new process resumes.
		sess = open(t, st, exts(m)...)
		do(t, sess, session.Resume{CallID: "c1", Payload: agent.JSON(map[string]bool{"Approved": approve})})
		evs = drain(t, sess)
		if e := last(evs); e.Kind != agent.EventDone || e.Text != "finished" {
			t.Fatalf("after resume = %+v", e)
		}
		s = sess.State()
		if roles(s.Messages) != "system,user,assistant,tool,tool,assistant" {
			t.Fatalf("roles = %s", roles(s.Messages))
		}
		// Results stay in the original order.
		if s.Messages[3].ToolCallID != "c1" || s.Messages[4].ToolCallID != "c2" {
			t.Fatalf("order = %s,%s", s.Messages[3].ToolCallID, s.Messages[4].ToolCallID)
		}
		if approve && (deletes.Load() != 1 || s.Messages[3].Text() != "deleted") {
			t.Fatalf("approved: deletes=%d result=%q", deletes.Load(), s.Messages[3].Text())
		}
		if !approve && (deletes.Load() != 0 || !strings.Contains(s.Messages[3].Text(), "denied")) {
			t.Fatalf("denied: deletes=%d result=%q", deletes.Load(), s.Messages[3].Text())
		}
	}
}

// ask suspends until resumed and answers with the resume payload.
var ask = Tool{
	ToolSpec: agent.ToolSpec{Name: "ask", Replay: agent.ReplaySafe},
	Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
		if p, ok := agent.ResumeFrom(ctx); ok {
			return agent.TextResult(string(p))
		}
		return agent.Result{Suspend: &agent.Suspend{Reason: "q", Token: "t1"}}
	},
}

func TestToolSuspendResume(t *testing.T) {
	// Idle: the Run ends suspended and a Resume continues it.
	sess := open(t, memstore.New(), model(Script(Calls("", Call("c1", "ask", `{}`)), Reply("end"))), tools(ask))
	do(t, sess, send("u", "go"))
	if e := last(drain(t, sess)); e.Reason != session.ReasonSuspended {
		t.Fatalf("got %+v", e)
	}
	if p := sess.State().Pending; len(p) != 1 || p[0].Layer != agent.LayerTool || p[0].Token != "t1" {
		t.Fatalf("pending = %+v", p)
	}
	if err := sess.Do(context.Background(), session.Resume{CallID: "zzz"}); err == nil {
		t.Fatal("resume of unknown call accepted")
	}
	do(t, sess, session.Resume{CallID: "c1", Payload: json.RawMessage(`"blue"`)})
	if e := last(drain(t, sess)); e.Kind != agent.EventDone || sess.State().Messages[3].Text() != `"blue"` {
		t.Fatalf("after resume = %+v", e)
	}

	// Queued: the answer arrives while the rest of the batch is still running.
	slow := Tool{ToolSpec: agent.ToolSpec{Name: "slow"}, Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
		_ = sess.Do(ctx, session.Resume{CallID: "c1", Payload: json.RawMessage(`"yes"`)})
		return agent.TextResult("slow done")
	}}
	m := Script(Calls("", Call("c1", "ask", `{}`), Call("c2", "slow", `{}`)), Reply("end"))
	sess = open(t, memstore.New(), model(m), tools(ask, slow))
	do(t, sess, send("u", "go"))
	if e := last(drain(t, sess)); e.Kind != agent.EventDone || e.Text != "end" {
		t.Fatalf("last = %+v", e)
	}
	if got := sess.State().Messages[3].Text(); got != `"yes"` {
		t.Fatalf("c1 = %q", got)
	}
}

// TestToolSuspendResume_index pins that a call resumed from the Path keeps
// its position in the assistant message, not the one among the calls left.
func TestToolSuspendResume_index(t *testing.T) {
	var resumedStep agent.StepInfo
	askStep := ask
	askStep.Fn = func(ctx context.Context, args json.RawMessage) agent.Result {
		if _, ok := agent.ResumeFrom(ctx); ok {
			resumedStep = agent.StepFrom(ctx)
		}
		return ask.Fn(ctx, args)
	}
	m := Script(Calls("", Call("c1", "echo", `{"text":"x"}`), Call("c2", "ask", `{}`)), Reply("end"))
	st := memstore.New()
	sess := open(t, st, model(m), tools(Echo("echo"), askStep))
	do(t, sess, send("u", "go"))
	if e := last(drain(t, sess)); e.Reason != session.ReasonSuspended {
		t.Fatalf("got %+v", e)
	}
	sess, err := session.Open(t.Context(), st, sess.State().Head, model(m), tools(Echo("echo"), askStep))
	if err != nil {
		t.Fatal(err)
	}
	do(t, sess, session.Resume{CallID: "c2", Payload: json.RawMessage(`"blue"`)})
	if e := last(drain(t, sess)); e.Kind != agent.EventDone || e.Text != "end" {
		t.Fatalf("after resume = %+v", e)
	}
	if resumedStep.CallID != "c2" || resumedStep.Index != 1 {
		t.Errorf("resumed call step = %+v, want call c2 at index 1", resumedStep)
	}
}

func TestSendWhileWaitingForResume(t *testing.T) {
	exts := func() []session.Extension {
		return []session.Extension{model(Script(Calls("", Call("c1", "ask", `{}`)), Reply("end"))), tools(ask)}
	}
	st := memstore.New()
	sess := open(t, st, exts()...)
	do(t, sess, send("u", "go"))
	if e := last(drain(t, sess)); e.Reason != session.ReasonSuspended {
		t.Fatalf("got %+v", e)
	}
	suspended := stepsOf(t, st)
	if err := sess.Do(context.Background(), send("u2", "and then?")); !errors.Is(err, session.ErrPending) {
		t.Fatalf("Send while a call waits = %v, want ErrPending", err)
	}
	if sess.State().IsSent("u2") {
		t.Fatal("the refused Send was written")
	}
	// Re-applied after a crash, a Send already written is still a no-op.
	do(t, sess, send("u", "go"))

	// A resumed call waits only to re-run: it does not block a Send.
	do(t, sess, session.Resume{CallID: "c1", Payload: json.RawMessage(`"blue"`)}, send("u2", "and then?"))
	if e := last(drain(t, sess)); e.Reason != agent.ReasonStop || e.Text != "end" {
		t.Fatalf("after resume = %+v", e)
	}
	if got := roles(sess.State().Messages); got != "system,user,assistant,tool,user,assistant" {
		t.Fatalf("roles = %s", got)
	}
	// Recovery re-applies the Resume, then the Send it no longer blocks.
	CheckRecovery(t, Scenario{
		Extensions: exts,
		Seed:       suspended,
		Inputs: []session.Command{
			session.Resume{CallID: "c1", Payload: json.RawMessage(`"blue"`)},
			send("u2", "and then?"),
		},
	})
}

func TestFollowUpLeftWhenRunSuspends(t *testing.T) {
	var sess *session.Session
	ask := ask
	ask.Fn = func(ctx context.Context, args json.RawMessage) agent.Result {
		// Queued during the Run, the FollowUp waits for safe point ③,
		// which a suspended turn never reaches.
		if err := sess.Do(ctx, session.Send{ID: "f", Msg: ai.UserText("also"), Mode: session.ModeFollowUp}); err != nil {
			t.Errorf("Do(FollowUp): %v", err)
		}
		return agent.Result{Suspend: &agent.Suspend{Reason: "q"}}
	}
	sess = open(t, memstore.New(), model(Script(Calls("", Call("c1", "ask", `{}`)))), tools(ask))
	do(t, sess, send("u", "go"))
	if e := last(drain(t, sess)); e.Reason != session.ReasonSuspended {
		t.Fatalf("got %+v", e)
	}
	if st := sess.State(); !st.IsSent("f") || len(st.Pending) != 1 {
		t.Fatalf("the FollowUp left when the Run ended was lost: sent=%v pending=%+v", st.IsSent("f"), st.Pending)
	}
}

// modelCall is what a model middleware saw of a call.
type modelCall struct {
	middleware string
	purpose    string
	stepID     string
	head       string // StateFrom(ctx).Head
	modelID    string // ModelInfoFrom(ctx).ID
}

func recordModelCalls(name string, calls *[]modelCall) session.Extension {
	return ext(func(b *session.Builder) error {
		b.WrapModel(func(next agent.ModelFunc) agent.ModelFunc {
			return func(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
				step := agent.StepFrom(ctx)
				info, _ := session.ModelInfoFrom(ctx)
				*calls = append(*calls, modelCall{
					middleware: name,
					purpose:    step.Purpose,
					stepID:     step.StepID,
					head:       session.StateFrom(ctx).Head,
					modelID:    info.ID,
				})
				return next(ctx, req)
			}
		})
		return nil
	})
}

func summaryModel() *Model {
	m := Script(Reply("summary"))
	m.ModelInfo.ID = "summary-1"
	return m
}

func summarize(ctx context.Context, m ai.ChatModel) (string, error) {
	req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("summarize")}}
	msg, err := ai.Collect(m.Stream(ctx, req))
	return msg.Text(), err
}

func TestAuxModel(t *testing.T) {
	aux := summaryModel()
	var calls []modelCall
	var hookHead string
	summarizeOnce := ext(func(b *session.Builder) error {
		b.BeforeModel(func(ctx context.Context, p session.ModelPoint) []session.Command {
			if hookHead != "" {
				return nil
			}
			hookHead = p.State.Head
			wrapped := session.AuxModel(ctx, "summary", aux)
			if wrapped.Info() != aux.Info() {
				t.Errorf("Info() = %+v, want the aux model's %+v", wrapped.Info(), aux.Info())
			}
			if text, err := summarize(ctx, wrapped); err != nil || text != "summary" {
				t.Errorf("aux call = %q, %v", text, err)
			}
			return nil
		})
		return nil
	})
	exts := []session.Extension{
		model(Script(Reply("done"))),
		recordModelCalls("outer", &calls),
		recordModelCalls("inner", &calls),
		summarizeOnce,
	}
	sess := open(t, memstore.New(), exts...)
	do(t, sess, send("u", "go"))
	if e := last(drain(t, sess)); e.Text != "done" {
		t.Fatalf("last = %+v", e)
	}
	if len(calls) != 4 {
		t.Fatalf("middleware saw %+v, want an aux call then the agent's, each through both", calls)
	}
	wantAux := modelCall{purpose: "summary", stepID: hookHead, head: hookHead, modelID: "summary-1"}
	for i, middleware := range []string{"outer", "inner"} {
		want := wantAux
		want.middleware = middleware
		if calls[i] != want {
			t.Errorf("aux call #%d = %+v, want %+v", i, calls[i], want)
		}
		agentCall := calls[2+i]
		isAgentCall := agentCall.middleware == middleware && agentCall.purpose == "" && agentCall.modelID == "fake-1"
		if !isAgentCall || agentCall.stepID != agentCall.head {
			t.Errorf("agent call #%d = %+v, want %s with no purpose", i, agentCall, middleware)
		}
	}
}

// TestAuxModel_insideToolCall pins that model calls carry no CallID and so
// an Index of 0, which means nothing without one: an auxiliary call made
// from a tool call keeps only its StepID.
func TestAuxModel_insideToolCall(t *testing.T) {
	aux := summaryModel()
	var toolStep agent.StepInfo
	summarizing := Tool{ToolSpec: agent.ToolSpec{Name: "summarize"}, Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
		toolStep = agent.StepFrom(ctx)
		text, err := summarize(ctx, session.AuxModel(ctx, "summary", aux))
		if err != nil {
			return agent.ResultFromError(err)
		}
		return agent.TextResult(text)
	}}
	var modelSteps []agent.StepInfo
	recordSteps := ext(func(b *session.Builder) error {
		b.WrapModel(func(next agent.ModelFunc) agent.ModelFunc {
			return func(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
				modelSteps = append(modelSteps, agent.StepFrom(ctx))
				return next(ctx, req)
			}
		})
		return nil
	})
	m := Script(Calls("", Call("c1", "echo", `{"text":"x"}`), Call("c2", "summarize", `{}`)), Reply("done"))
	sess := open(t, memstore.New(), model(m), tools(Echo("echo"), summarizing), recordSteps)
	do(t, sess, send("u", "go"))
	if e := last(drain(t, sess)); e.Text != "done" {
		t.Fatalf("last = %+v", e)
	}
	if toolStep.CallID != "c2" || toolStep.Index != 1 {
		t.Fatalf("tool step = %+v, want call c2 at index 1", toolStep)
	}
	if len(modelSteps) != 3 {
		t.Fatalf("model calls = %+v, want the agent's, the aux call, the agent's", modelSteps)
	}
	if expected := (agent.StepInfo{StepID: toolStep.StepID, Purpose: "summary"}); modelSteps[1] != expected {
		t.Errorf("aux call step = %+v, want %+v", modelSteps[1], expected)
	}
	for _, step := range []agent.StepInfo{modelSteps[0], modelSteps[2]} {
		if step.CallID != "" || step.Index != 0 || step.Purpose != "" {
			t.Errorf("agent model call step = %+v, want only a StepID", step)
		}
	}
}

func TestAuxModelOutsideSession(t *testing.T) {
	m := summaryModel()
	if got := session.AuxModel(t.Context(), "summary", m); got != ai.ChatModel(m) {
		t.Errorf("AuxModel outside a session = %v, want m", got)
	}
	if _, err := summarize(t.Context(), session.AuxModel(t.Context(), "", m)); err == nil {
		t.Error("a call with an empty purpose succeeded")
	}
	if len(m.Requests()) != 0 {
		t.Errorf("a call with an empty purpose reached the model: %+v", m.Requests())
	}
}

func TestSessionContext(t *testing.T) {
	var calls []modelCall
	sess := open(t, memstore.New(), model(Script(Reply("hi"))), recordModelCalls("mw", &calls))
	do(t, sess, send("u", "go"))
	drain(t, sess)
	calls = nil

	ctx := sess.Context(t.Context())
	head := sess.State().Head
	if got := session.StateFrom(ctx).Head; got != head {
		t.Errorf("StateFrom(ctx).Head = %q, want %q", got, head)
	}
	if info, ok := session.ModelInfoFrom(ctx); !ok || info.ID != "fake-1" {
		t.Errorf("ModelInfoFrom(ctx) = %+v, %v, want the effective model", info, ok)
	}
	aux := summaryModel()
	if _, err := summarize(ctx, session.AuxModel(ctx, "summary", aux)); err != nil {
		t.Fatal(err)
	}
	inStep := agent.WithStep(ctx, agent.StepInfo{StepID: "s1"})
	if _, err := summarize(ctx, session.AuxModel(inStep, "summary", aux)); err != nil {
		t.Fatal(err)
	}
	if _, err := summarize(ctx, session.AuxModel(ctx, "", aux)); err == nil {
		t.Error("a call with an empty purpose succeeded")
	}
	want := []modelCall{
		{middleware: "mw", purpose: "summary", stepID: head, head: head, modelID: "summary-1"},
		{middleware: "mw", purpose: "summary", stepID: "s1", head: head, modelID: "summary-1"},
	}
	if !slices.Equal(calls, want) {
		t.Errorf("middleware saw %+v, want %+v", calls, want)
	}
}
