package session_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"iter"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

func TestBreakAborts(t *testing.T) {
	m := Script(Reply("a long answer"))
	sess := open(t, memstore.New(), model(m))
	do(t, sess, send("u", "go"))
	for ev, err := range sess.Run(context.Background()) {
		if err != nil {
			t.Fatal(err)
		}
		if ev.Kind == agent.EventTextDelta {
			break
		}
	}
	s := sess.State()
	if !s.Settled || s.Messages[len(s.Messages)-1].StopReason != ai.StopAborted {
		t.Fatalf("state after break: settled=%v %+v", s.Settled, s.Messages)
	}
}

func TestAbort(t *testing.T) {
	started := make(chan struct{})
	block := Tool{
		ToolSpec: agent.ToolSpec{Name: "wait"}, // not read-only: the batch runs sequentially
		Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
			close(started)
			<-ctx.Done()
			return agent.ErrorResult("cancelled")
		},
	}
	m := Script(Calls("", Call("c1", "wait", `{}`), Call("c2", "wait", `{}`)), Reply("never"))
	st := memstore.New()
	sess := open(t, st, model(m), tools(block))
	do(t, sess, send("u", "go"))
	go func() {
		<-started
		_ = sess.Do(context.Background(), session.Abort{Reason: "user"})
	}()
	evs := drain(t, sess)
	if e := last(evs); e.Kind != agent.EventDone || e.Reason != session.ReasonAborted {
		t.Fatalf("got %+v", e)
	}
	s := sess.State()
	if !s.Settled || roles(s.Messages) != "system,user,assistant,tool,tool" {
		t.Fatalf("state: %v %s", s.Settled, roles(s.Messages))
	}
	if s.Messages[3].Text() != "cancelled" { // c1 returned after cancellation
		t.Fatalf("c1 = %+v", s.Messages[3])
	}
	if !s.Messages[4].IsError || !strings.Contains(s.Messages[4].Text(), "aborted") { // c2 never started
		t.Fatalf("c2 = %+v", s.Messages[4])
	}
	results := s.ToolResults()
	if len(results) != 2 || agent.IsAborted(results[0].Result) || !agent.IsAborted(results[1].Result) {
		t.Fatalf("IsAborted of c1, c2 = %+v; want false, true", results)
	}
}

// chunkModel streams its chunks, then ends the reply.
type chunkModel struct{ chunks []ai.Chunk }

func (chunkModel) Info() ai.ModelInfo { return ai.ModelInfo{ID: "chunks"} }

func (m chunkModel) Stream(context.Context, ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		for _, c := range m.chunks {
			if !yield(c, nil) {
				return
			}
		}
		yield(ai.Chunk{StopReason: ai.StopEnd}, nil)
	}
}

func TestTextDeltaPartAndRedacted(t *testing.T) {
	m := chunkModel{chunks: []ai.Chunk{
		{Index: 0, Type: ai.PartThinking, Redacted: true, Text: "opaque"},
		{Index: 0, Text: "-data"},
		{Index: 1, Type: ai.PartThinking, Text: "let me"},
		{Index: 1, Text: " think"},
		{Index: 2, Type: ai.PartText, Text: "answer"},
	}}
	sess := open(t, memstore.New(), model(m))
	do(t, sess, send("u", "go"))
	type delta struct {
		text                   string
		isThinking, isRedacted bool
		part                   int
	}
	var got []delta
	for _, ev := range drain(t, sess) {
		if ev.Kind == agent.EventTextDelta {
			got = append(got, delta{text: ev.Text, isThinking: ev.Thinking, isRedacted: ev.Redacted, part: ev.Part})
		}
	}
	expected := []delta{
		{text: "opaque", isThinking: true, isRedacted: true, part: 0},
		{text: "-data", isThinking: true, isRedacted: true, part: 0},
		{text: "let me", isThinking: true, part: 1},
		{text: " think", isThinking: true, part: 1},
		{text: "answer", part: 2},
	}
	if !slices.Equal(got, expected) {
		t.Fatalf("deltas = %+v\nwant %+v", got, expected)
	}
}

func TestStepAppendedRole(t *testing.T) {
	sess := open(t, memstore.New(), model(Script(Reply("hi"))))
	var roles []string
	do(t, sess, send("u", "go"))
	for _, ev := range drain(t, sess) {
		if ev.Kind == agent.EventStepAppended {
			roles = append(roles, ev.StepKind+":"+string(ev.Role))
		}
	}
	expected := []string{"loadout:", "message:assistant", "settled:"}
	if !slices.Equal(roles, expected) {
		t.Fatalf("EventStepAppended = %q, want %q", roles, expected)
	}
}

// blockingModel streams one text delta, then blocks until its call is
// cancelled and fails with failure, or ctx.Err() when it is nil.
type blockingModel struct {
	streaming chan struct{}
	failure   error
}

func (blockingModel) Info() ai.ModelInfo { return ai.ModelInfo{ID: "blocking"} }

func (m blockingModel) Stream(ctx context.Context, _ ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		if !yield(ai.Chunk{Type: ai.PartText, Text: "partial"}, nil) {
			return
		}
		close(m.streaming)
		<-ctx.Done()
		yield(ai.Chunk{}, cmp.Or(m.failure, ctx.Err()))
	}
}

func lastSettled(t *testing.T, st *memstore.Store) session.SettledBody {
	t.Helper()
	steps := stepsOf(t, st)
	step := steps[len(steps)-1]
	var body session.SettledBody
	if step.Kind != session.KindSettled || json.Unmarshal(step.Body, &body) != nil {
		t.Fatalf("last step = %s %s", step.Kind, step.Body)
	}
	return body
}

func TestAbortCauseIsAbort(t *testing.T) {
	abortDuringStream := func(
		t *testing.T,
		stop func(*session.Session, context.CancelCauseFunc),
	) (session.SettledBody, string) {
		t.Helper()
		m := blockingModel{streaming: make(chan struct{})}
		st := memstore.New()
		sess := open(t, st, model(m))
		do(t, sess, send("u", "go"))
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		go func() {
			<-m.streaming
			stop(sess, cancel)
		}()
		evs, err := Drain(ctx, sess)
		if err != nil {
			t.Fatal(err)
		}
		if e := last(evs); e.Kind != agent.EventDone || e.Reason != session.ReasonAborted {
			t.Fatalf("done = %+v", e)
		}
		msgs := sess.State().Messages
		if reply := msgs[len(msgs)-1]; reply.StopReason != ai.StopAborted || reply.Text() != "partial" {
			t.Fatalf("reply = %+v, want the aborted partial reply", reply)
		}
		return lastSettled(t, st), Snapshot(sess.State())
	}
	viaDo, doState := abortDuringStream(t, func(sess *session.Session, _ context.CancelCauseFunc) {
		if err := sess.Do(context.Background(), session.Abort{Reason: "user"}); err != nil {
			t.Errorf("Do(Abort): %v", err)
		}
	})
	viaCause, causeState := abortDuringStream(t, func(_ *session.Session, cancel context.CancelCauseFunc) {
		cancel(session.AbortError{Reason: "user"})
	})
	want := session.SettledBody{Reason: session.ReasonAborted, Error: "aborted: user"}
	if viaDo != want || viaCause != want {
		t.Fatalf("Settled via Do = %+v, via cause = %+v, want %+v", viaDo, viaCause, want)
	}
	if doState != causeState {
		t.Fatalf("states differ\n  via Do: %s\nvia cause: %s", doState, causeState)
	}
}

// TestAbortWithModelError: the error the model call ends with when it is
// cancelled does not change how the abort is recorded or reported.
func TestAbortWithModelError(t *testing.T) {
	tests := []struct {
		name    string
		failure error
	}{
		{name: "provider returns context canceled", failure: context.Canceled},
		{name: "provider fails otherwise", failure: errors.New("connection reset")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := blockingModel{streaming: make(chan struct{}), failure: tt.failure}
			st := memstore.New()
			sess := open(t, st, model(m))
			do(t, sess, send("u", "go"))
			go func() {
				<-m.streaming
				if err := sess.Do(context.Background(), session.Abort{Reason: "user"}); err != nil {
					t.Errorf("Do(Abort): %v", err)
				}
			}()

			evs := drain(t, sess)

			if e := last(evs); e.Kind != agent.EventDone || e.Reason != session.ReasonAborted || e.Err != nil {
				t.Fatalf("done = %+v, want aborted without Err", e)
			}
			want := session.SettledBody{Reason: session.ReasonAborted, Error: "aborted: user"}
			if got := lastSettled(t, st); got != want {
				t.Fatalf("Settled = %+v, want %+v", got, want)
			}
			steps := stepsOf(t, st)
			reply, ok := steps[len(steps)-2].Message()
			if !ok || reply.Msg.StopReason != ai.StopAborted || reply.Msg.Text() != "partial" || reply.Error != "" {
				t.Fatalf("reply step = %+v, want the aborted partial reply without an error", reply)
			}
		})
	}
}

func TestAbortCauseBeforeRun(t *testing.T) {
	m := Script(Reply("never"))
	st := memstore.New()
	sess := open(t, st, model(m))
	do(t, sess, send("u", "go"))
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(session.AbortError{Reason: "user"})
	evs, err := Drain(ctx, sess)
	if err != nil {
		t.Fatal(err)
	}
	if e := last(evs); e.Kind != agent.EventDone || e.Reason != session.ReasonAborted {
		t.Fatalf("done = %+v", e)
	}
	want := session.SettledBody{Reason: session.ReasonAborted, Error: "aborted: user"}
	if got := lastSettled(t, st); got != want {
		t.Fatalf("Settled = %+v, want %+v", got, want)
	}
	if n := len(m.Requests()); n != 0 {
		t.Fatalf("%d model calls after the ctx was cancelled", n)
	}
}

// TestAbortAfterCompleteReply: an Abort that comes after the model sent its
// final chunk keeps the reply as it completed; its calls are not run.
func TestAbortAfterCompleteReply(t *testing.T) {
	tests := []struct {
		name  string
		reply Response
		// expected
		stopReason ai.StopReason
		roles      string
	}{
		{name: "text reply", reply: Reply("done"), stopReason: ai.StopEnd, roles: "system,user,assistant"},
		{
			name:       "tool calls",
			reply:      Calls("", Call("c1", "echo", `{"text":"a"}`), Call("c2", "echo", `{"text":"b"}`)),
			stopReason: ai.StopToolUse,
			roles:      "system,user,assistant,tool,tool",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sess *session.Session
			abortAfterStream := ext(func(b *session.Builder) error {
				b.WrapModel(func(next agent.ModelFunc) agent.ModelFunc {
					return func(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
						return func(yield func(ai.Chunk, error) bool) {
							for chunk, err := range next(ctx, req) {
								if !yield(chunk, err) {
									return
								}
							}
							if err := sess.Do(ctx, session.Abort{Reason: "user"}); err != nil {
								t.Errorf("Do(Abort): %v", err)
							}
						}
					}
				})
				return nil
			})
			var echoes atomic.Int32
			echo := Echo("echo")
			echo.Fn = func(context.Context, json.RawMessage) agent.Result {
				echoes.Add(1)
				return agent.TextResult("echoed")
			}
			m := Script(tt.reply, Reply("never"))
			st := memstore.New()
			sess = open(t, st, model(m), tools(echo), abortAfterStream)
			do(t, sess, send("u", "go"))

			evs := drain(t, sess)

			if e := last(evs); e.Kind != agent.EventDone || e.Reason != session.ReasonAborted {
				t.Fatalf("done = %+v", e)
			}
			want := session.SettledBody{Reason: session.ReasonAborted, Error: "aborted: user"}
			if got := lastSettled(t, st); got != want {
				t.Fatalf("Settled = %+v, want %+v", got, want)
			}
			s := sess.State()
			if got := roles(s.Messages); got != tt.roles {
				t.Fatalf("roles = %s, want %s", got, tt.roles)
			}
			if reply := s.Messages[2]; reply.StopReason != tt.stopReason {
				t.Errorf("reply stop reason = %q, want %q", reply.StopReason, tt.stopReason)
			}
			for _, r := range s.ToolResults() {
				if !agent.IsAborted(r.Result) {
					t.Errorf("result of %s = %+v, want aborted", r.CallID, r.Result)
				}
			}
			if n := echoes.Load(); n != 0 {
				t.Errorf("echo ran %d times after the abort", n)
			}
			if n := len(m.Requests()); n != 1 {
				t.Errorf("%d model calls, want 1", n)
			}
		})
	}
}

// TestRecoveryEquivalenceAfterAbortOfCompleteReply crashes after every
// append of a turn aborted after its reply with tool calls completed. The
// abort is not on the Path, so after a crash the application aborts again
// (BeforeRun here); the calls the crash left without a result then get the
// same aborted results the uninterrupted run recorded.
func TestRecoveryEquivalenceAfterAbortOfCompleteReply(t *testing.T) {
	isReplyRecorded := func(st session.State) bool {
		n := len(st.Messages)
		return n > 0 && st.Messages[n-1].Role != ai.RoleUser
	}
	abortAfterReply := ext(func(b *session.Builder) error {
		abort := []session.Command{session.Abort{Reason: "user"}}
		// Aborts before the model call, which completes regardless: the
		// abort comes after the provider has answered.
		b.BeforeModel(func(_ context.Context, p session.ModelPoint) []session.Command {
			if isReplyRecorded(p.State) {
				return nil
			}
			return abort
		})
		b.WrapModel(func(next agent.ModelFunc) agent.ModelFunc {
			return func(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
				return next(context.WithoutCancel(ctx), req)
			}
		})
		b.BeforeRun(func(_ context.Context, run session.RunInfo) []session.Command {
			if !isReplyRecorded(run.State) {
				return nil
			}
			return abort
		})
		return nil
	})
	exts := func() []session.Extension {
		m := Script(Calls("", Call("c1", "echo", `{"text":"a"}`), Call("c2", "echo", `{"text":"b"}`)), Reply("never"))
		return []session.Extension{model(m), tools(Echo("echo")), abortAfterReply}
	}
	sess := open(t, memstore.New(), exts()...)
	do(t, sess, send("u", "go"))
	if e := last(drain(t, sess)); e.Reason != session.ReasonAborted {
		t.Fatalf("done = %+v", e)
	}
	if reply := sess.State().Messages[2]; reply.StopReason != ai.StopToolUse {
		t.Fatalf("reply stop reason = %q, want the completed %q", reply.StopReason, ai.StopToolUse)
	}
	CheckRecovery(t, Scenario{Extensions: exts, Inputs: []session.Command{send("u", "go")}})
}

func TestModelErrorEndsTurn(t *testing.T) {
	boom := errors.New("provider down")
	m := Script(Fail(boom))
	sess := open(t, memstore.New(), model(m))
	do(t, sess, send("u", "go"))
	evs, err := Drain(context.Background(), sess)
	if err != nil {
		t.Fatalf("a model error is reported in Done only, Run yielded %v", err)
	}
	if done := last(evs); done.Kind != agent.EventDone || done.Reason != session.ReasonError || !errors.Is(done.Err, boom) {
		t.Fatalf("done = %+v", done)
	}
	if !sess.State().Settled {
		t.Fatal("not settled")
	}
}

func TestToolsAndOrder(t *testing.T) {
	m := Script(
		Calls("", Call("c1", "echo", `{"text":"a"}`), Call("c2", "nope", `{}`), Call("c3", "echo", `{"x":1}`)),
		Reply("done"),
	)
	st := memstore.New()
	sess := open(t, st, model(m), tools(Echo("echo")))
	do(t, sess, send("u1", "go"))
	drain(t, sess)

	s := sess.State()
	if roles(s.Messages) != "system,user,assistant,tool,tool,tool,assistant" {
		t.Fatalf("roles = %s", roles(s.Messages))
	}
	r := s.Messages[3:6]
	if r[0].Text() != "a" || r[0].IsError || r[0].ToolCallID != "c1" {
		t.Fatalf("c1 = %+v", r[0])
	}
	if !r[1].IsError || !strings.Contains(r[1].Text(), "unknown tool") {
		t.Fatalf("c2 = %+v", r[1])
	}
	if !r[2].IsError || !strings.Contains(r[2].Text(), "missing required property") {
		t.Fatalf("c3 = %+v", r[2])
	}
	if len(m.Requests()[0].Tools) != 1 || m.Requests()[0].Tools[0].Name != "echo" {
		t.Fatalf("tools = %+v", m.Requests()[0].Tools)
	}
}

func TestParallelReadOnly(t *testing.T) {
	slow := func(name string, isReadOnly bool, p *peak) agent.Tool {
		return Tool{
			ToolSpec: agent.ToolSpec{
				Name:        name,
				Annotations: agent.Annotations{ReadOnly: isReadOnly, Destructive: !isReadOnly},
			},
			Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
				p.enter()
				defer p.exit()
				agent.Progress(ctx, agent.TextResult("working"))
				time.Sleep(20 * time.Millisecond)
				return agent.TextResult(name)
			},
		}
	}
	run := func(isReadOnly bool) (int32, []agent.Event) {
		var p peak
		m := Script(Calls("", Call("c1", "a", `{}`), Call("c2", "b", `{}`), Call("c3", "a", `{}`)), Reply("ok"))
		sess := open(t, memstore.New(), model(m), tools(slow("a", isReadOnly, &p), slow("b", isReadOnly, &p)))
		do(t, sess, send("u", "go"))
		evs := drain(t, sess)
		s := sess.State()
		if got := s.Messages[3].ToolCallID + s.Messages[4].ToolCallID + s.Messages[5].ToolCallID; got != "c1c2c3" {
			t.Fatalf("result order = %s", got)
		}
		return p.highest.Load(), evs
	}
	highest, evs := run(true)
	if highest < 2 {
		t.Fatalf("read-only batch peak concurrency = %d", highest)
	}
	if !slices.ContainsFunc(evs, func(e agent.Event) bool { return e.Kind == agent.EventToolUpdate }) {
		t.Fatal("no EventToolUpdate event")
	}
	if highest, _ := run(false); highest != 1 {
		t.Fatalf("mixed batch peak concurrency = %d", highest)
	}
}

func TestEndAndTerminateAndMaxIterations(t *testing.T) {
	stop := Tool{
		ToolSpec: agent.ToolSpec{Name: "finish"},
		Fn: func(context.Context, json.RawMessage) agent.Result {
			return agent.Result{Content: agent.Text("bye"), Terminate: true}
		},
	}
	m := Script(Calls("", Call("c1", "finish", `{}`)), Reply("unreachable"))
	sess := open(t, memstore.New(), model(m), tools(stop))
	do(t, sess, send("u", "go"))
	if e := last(drain(t, sess)); e.Reason != agent.ReasonTerminate || len(m.Requests()) != 1 {
		t.Fatalf("terminate: %+v, %d requests", e, len(m.Requests()))
	}

	ender := ext(func(b *session.Builder) error {
		b.AfterIteration(func(context.Context, session.Iteration) []session.Command {
			return []session.Command{session.End{Reason: "enough"}}
		})
		return nil
	})
	m = Script(Calls("", Call("c1", "echo", `{"text":"x"}`)), Reply("unreachable"))
	sess = open(t, memstore.New(), model(m), tools(Echo("echo")), ender)
	do(t, sess, send("u", "go"))
	if e := last(drain(t, sess)); e.Reason != "enough" || len(m.Requests()) != 1 {
		t.Fatalf("end: %+v", e)
	}

	loop := make([]Response, 10)
	for i := range loop {
		loop[i] = Calls("", Call("c"+string(rune('a'+i)), "echo", `{"text":"x"}`))
	}
	m = Script(loop...)
	limit := ext(func(b *session.Builder) error { b.SetMaxIterations(3); return nil })
	sess = open(t, memstore.New(), model(m), tools(Echo("echo")), limit)
	do(t, sess, send("u", "go"))
	if e := last(drain(t, sess)); e.Reason != agent.ReasonMaxIterations || len(m.Requests()) != 3 {
		t.Fatalf("max: %+v %d", e, len(m.Requests()))
	}
}

func TestStaleResumeQueuedDuringRunIsDropped(t *testing.T) {
	var sess *session.Session
	var once sync.Once
	tool := Tool{
		ToolSpec: agent.ToolSpec{Name: "work", Annotations: agent.Annotations{ReadOnly: true}},
		Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
			once.Do(func() { _ = sess.Do(ctx, session.Resume{CallID: "nope"}) })
			return agent.TextResult("worked")
		},
	}
	sess = open(t, memstore.New(), model(Script(Calls("", Call("c1", "work", `{}`)), Reply("done"))), tools(tool))
	do(t, sess, send("u", "start"))
	if e := last(drain(t, sess)); e.Text != "done" {
		t.Fatalf("last = %+v", e)
	}
}

func TestNestedExecuteTool(t *testing.T) {
	inner := Tool{
		ToolSpec: agent.ToolSpec{
			Name:     "inner",
			Exposure: agent.ExposureDeferred,
			Schema:   json.RawMessage(`{"type":"object","properties":{"x":{"type":"string"}}}`),
		},
		Fn: func(ctx context.Context, args json.RawMessage) agent.Result {
			if _, ok := agent.ResumeFrom(ctx); ok {
				return agent.ErrorResult("payload leaked")
			}
			text := "inner:" + string(args) + ":" + agent.StepFrom(ctx).CallID
			return agent.Result{Content: agent.Text(text), Usage: &ai.Usage{Output: 7}}
		},
	}
	outer := Tool{
		ToolSpec: agent.ToolSpec{Name: "outer"},
		Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
			a := agent.ExecuteTool(ctx, "inner", json.RawMessage(`{"x":"ok"}`))
			b := agent.ExecuteTool(ctx, "inner", json.RawMessage(`{"x":"bad"}`))
			c := agent.ExecuteTool(ctx, "hidden", nil)
			return agent.TextResult(strings.Join([]string{a.Text(), b.Text(), c.Text()}, "|"))
		},
	}
	hidden := Echo("hidden")
	hidden.ToolSpec.Exposure = agent.ExposureHidden
	gate := ext(func(b *session.Builder) error {
		b.ToolGate(func(ctx context.Context, call agent.Call) agent.Verdict {
			if strings.Contains(string(call.Args), "bad") {
				return agent.Block("blocked")
			}
			return agent.Allow()
		})
		return nil
	})
	m := Script(Calls("", Call("c1", "outer", `{}`)), Reply("ok"))
	sess := open(t, memstore.New(), model(m), tools(inner, outer, hidden), gate)
	do(t, sess, send("u", "go"))
	evs := drain(t, sess)
	got := sess.State().Messages[3].Text()
	if got != `inner:{"x":"ok"}:c1/1|blocked|unknown tool: hidden` {
		t.Fatalf("outer result = %q", got)
	}
	if u := sess.State().Usage.Output; u != 7 {
		t.Fatalf("nested usage = %d", u)
	}
	var nested int
	for _, e := range evs {
		if e.Kind == agent.EventToolDone && e.ParentCallID == "c1" {
			nested++
		}
	}
	if nested != 3 {
		t.Fatalf("nested EventToolDone events = %d", nested)
	}
	if tl := m.Requests()[0].Tools; len(tl) != 1 || tl[0].Name != "outer" {
		t.Fatalf("declared tools = %+v", tl)
	}
}

func TestModelErrorKeepsPartialText(t *testing.T) {
	boom := errors.New("connection reset")
	var ran atomic.Bool
	echo := Echo("echo")
	echo.Fn = func(context.Context, json.RawMessage) agent.Result { ran.Store(true); return agent.TextResult("x") }
	partial := ai.Message{Role: ai.RoleAssistant, Content: []ai.Part{
		{Type: ai.PartThinking, Text: "let me think", Signature: "sig"},
		ai.TextPart("Hello, wor"),
		{Type: ai.PartToolCall, ToolCall: &ai.ToolCall{ID: "c1", Name: "echo", Args: json.RawMessage(`{"text":"a"}`)}},
	}}
	m := Script(FailAfter(partial, boom), Reply("again"))
	sess := open(t, memstore.New(), model(m), tools(echo))
	do(t, sess, send("u1", "hi"))
	evs := drain(t, sess)
	done := last(evs)
	if done.Reason != session.ReasonError || !errors.Is(done.Err, boom) || done.Text != "Hello, wor" {
		t.Fatalf("done = %+v", done)
	}
	st := sess.State()
	reply := st.Messages[len(st.Messages)-1]
	if roles(st.Messages) != "system,user,assistant" || !st.Settled || ran.Load() {
		t.Fatalf("messages = %s, settled = %v, tool ran = %v", roles(st.Messages), st.Settled, ran.Load())
	}
	if reply.StopReason != ai.StopError || len(reply.Content) != 1 || reply.Text() != "Hello, wor" {
		t.Fatalf("partial reply = %+v", reply)
	}

	// The next turn sends the partial reply as history.
	do(t, sess, send("u2", "go on"))
	drain(t, sess)
	req := m.Requests()[1]
	if roles(req.Messages) != "system,user,assistant,user" || req.Messages[2].Text() != "Hello, wor" {
		t.Fatalf("next request = %s", roles(req.Messages))
	}
}

func TestModelErrorWithoutTextRecordsNothing(t *testing.T) {
	blank := ai.Message{Content: []ai.Part{{Type: ai.PartThinking, Text: "hmm"}, ai.TextPart(" \n")}}
	sess := open(t, memstore.New(), model(Script(FailAfter(blank, errors.New("boom")))))
	do(t, sess, send("u", "hi"))
	if done := last(drain(t, sess)); done.Reason != session.ReasonError || done.Err == nil {
		t.Fatalf("done = %+v, want the model error", done)
	}
	if st := sess.State(); roles(st.Messages) != "system,user" || !st.Settled {
		t.Fatalf("messages = %s, settled = %v", roles(st.Messages), st.Settled)
	}
}

func TestRecoveryEquivalenceAfterModelError(t *testing.T) {
	CheckRecovery(t, Scenario{
		Extensions: func() []session.Extension {
			return []session.Extension{model(Script(FailAfter(ai.AssistantText("partial answer"), errors.New("boom"))))}
		},
		Inputs: []session.Command{send("u", "go")},
	})
}

// TestRecoveryEquivalenceAfterToolPanic pins that the mark of a tool's
// panic is recorded: State reads it back from the Path.
func TestRecoveryEquivalenceAfterToolPanic(t *testing.T) {
	exts := func() []session.Extension {
		boom := Tool{
			ToolSpec: agent.ToolSpec{Name: "boom", Replay: agent.ReplaySafe},
			Fn:       func(context.Context, json.RawMessage) agent.Result { panic("kaboom") },
		}
		return []session.Extension{model(Script(Calls("", Call("c1", "boom", `{}`)), Reply("done"))), tools(boom)}
	}
	sess := open(t, memstore.New(), exts()...)
	do(t, sess, send("u", "go"))
	drain(t, sess)
	results := sess.State().ToolResults()
	if len(results) != 1 || !agent.IsPanicked(results[0].Result) || results[0].Text() != "tool boom panicked: kaboom" {
		t.Fatalf("results = %+v, want the panicked result of boom", results)
	}
	CheckRecovery(t, Scenario{Extensions: exts, Inputs: []session.Command{send("u", "go")}})
}

// peak tracks the highest number of concurrent calls.
type peak struct{ running, highest atomic.Int32 }

func (p *peak) enter() {
	n := p.running.Add(1)
	for {
		m := p.highest.Load()
		if n <= m || p.highest.CompareAndSwap(m, n) {
			return
		}
	}
}

func (p *peak) exit() { p.running.Add(-1) }

// slowTool is not read-only, so only Parallel lets it run concurrently.
func slowTool(name string, p *peak, isParallel bool) Tool {
	return Tool{
		ToolSpec: agent.ToolSpec{
			Name:        name,
			Annotations: agent.Annotations{Destructive: true},
			Parallel:    isParallel,
			Replay:      agent.ReplaySafe,
		},
		Fn: func(context.Context, json.RawMessage) agent.Result {
			p.enter()
			defer p.exit()
			time.Sleep(20 * time.Millisecond)
			return agent.TextResult(name)
		},
	}
}

func maxParallel(n int) session.Extension {
	return ext(func(b *session.Builder) error { b.SetMaxParallelTools(n); return nil })
}

func TestParallelToolsAndLimit(t *testing.T) {
	run := func(isParallel bool, limit int) int32 {
		var p peak
		var calls []ai.ToolCall
		for _, id := range []string{"c1", "c2", "c3", "c4"} {
			calls = append(calls, Call(id, "put", `{}`))
		}
		m := Script(Calls("", calls...), Reply("done"))
		sess := open(t, memstore.New(), model(m), tools(slowTool("put", &p, isParallel)), maxParallel(limit))
		do(t, sess, send("u", "go"))
		drain(t, sess)
		return p.highest.Load()
	}
	if got := run(false, 0); got != 1 {
		t.Fatalf("not parallel: peak = %d", got)
	}
	if got := run(true, 0); got < 3 {
		t.Fatalf("parallel, unlimited: peak = %d", got)
	}
	if got := run(true, 2); got != 2 {
		t.Fatalf("parallel, limit 2: peak = %d", got)
	}
}

func TestNestedParallelLimit(t *testing.T) {
	run := func(limit, fans int) (int32, string) {
		var p peak
		leaf := slowTool("leaf", &p, true)
		leaf.ToolSpec.Exposure = agent.ExposureDeferred
		fan := Tool{
			ToolSpec: agent.ToolSpec{Name: "fan", Parallel: true},
			Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
				var wg sync.WaitGroup
				for range 4 {
					wg.Go(func() { agent.ExecuteTool(ctx, "leaf", nil) })
				}
				wg.Wait()
				return agent.TextResult("fanned")
			},
		}
		var calls []ai.ToolCall
		for i := range fans {
			calls = append(calls, Call("c"+strconv.Itoa(i), "fan", `{}`))
		}
		m := Script(Calls("", calls...), Reply("done"))
		sess := open(t, memstore.New(), model(m), tools(leaf, fan), maxParallel(limit))
		do(t, sess, send("u", "go"))
		drain(t, sess)
		return p.highest.Load(), sess.State().Messages[3].Text()
	}
	if got, _ := run(2, 1); got != 2 {
		t.Fatalf("limit 2: nested peak = %d", got)
	}
	// Each fan holds the batch's only slot while its leaves wait for its own.
	if got, text := run(1, 2); got != 1 || text != "fanned" {
		t.Fatalf("limit 1: nested peak = %d, result = %q", got, text)
	}
}

func TestRecoveryEquivalenceWithParallelLimit(t *testing.T) {
	CheckRecovery(t, Scenario{
		Extensions: func() []session.Extension {
			var p peak
			m := Script(
				Calls("", Call("c1", "put", `{}`), Call("c2", "put", `{}`), Call("c3", "put", `{}`)),
				Reply("done"),
			)
			return []session.Extension{model(m), tools(slowTool("put", &p, true)), maxParallel(2)}
		},
		Inputs: []session.Command{send("u", "go")},
	})
}
