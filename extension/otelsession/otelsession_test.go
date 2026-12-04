package otelsession_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/embedded"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/otelsession"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

// provider records the spans its tracers start. It stands in for the SDK,
// which this module does not depend on.
type provider struct {
	embedded.TracerProvider

	mu    sync.Mutex
	spans []*span
}

func (p *provider) Tracer(string, ...trace.TracerOption) trace.Tracer { return tracer{p: p} }

type tracer struct {
	embedded.Tracer

	p *provider
}

func (t tracer) Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	cfg := trace.NewSpanStartConfig(opts...)
	parent, _ := trace.SpanFromContext(ctx).(*span)
	s := &span{p: t.p, parent: parent, name: name, kind: cfg.SpanKind(), attrs: map[string]attribute.Value{}}
	s.setAttributes(cfg.Attributes())
	t.p.mu.Lock()
	t.p.spans = append(t.p.spans, s)
	t.p.mu.Unlock()
	return trace.ContextWithSpan(ctx, s), s
}

type event struct {
	name  string
	attrs map[string]attribute.Value
}

type span struct {
	noop.Span

	p      *provider
	parent *span
	name   string
	kind   trace.SpanKind
	attrs  map[string]attribute.Value
	events []event
	status codes.Code
	desc   string
	ended  bool
}

func (s *span) IsRecording() bool { return true }

func (s *span) SetAttributes(kv ...attribute.KeyValue) { s.setAttributes(kv) }

func (s *span) setAttributes(kv []attribute.KeyValue) {
	s.p.mu.Lock()
	defer s.p.mu.Unlock()
	for _, a := range kv {
		s.attrs[string(a.Key)] = a.Value
	}
}

func (s *span) AddEvent(name string, opts ...trace.EventOption) {
	attrs := map[string]attribute.Value{}
	cfg := trace.NewEventConfig(opts...)
	for _, a := range cfg.Attributes() {
		attrs[string(a.Key)] = a.Value
	}
	s.p.mu.Lock()
	defer s.p.mu.Unlock()
	s.events = append(s.events, event{name: name, attrs: attrs})
}

func (s *span) SetStatus(c codes.Code, desc string) {
	s.p.mu.Lock()
	defer s.p.mu.Unlock()
	s.status, s.desc = c, desc
}

func (s *span) End(...trace.SpanEndOption) {
	s.p.mu.Lock()
	defer s.p.mu.Unlock()
	s.ended = true
}

func (s *span) str(key string) string { return s.attrs[key].AsString() }

func (s *span) eventNames() []string {
	var names []string
	for _, e := range s.events {
		names = append(names, e.name)
	}
	return names
}

// named returns the ended spans called name, in start order.
func (p *provider) named(t *testing.T, name string) []*span {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []*span
	for _, s := range p.spans {
		if s.name == name {
			if !s.ended {
				t.Fatalf("span %q not ended", name)
			}
			out = append(out, s)
		}
	}
	return out
}

func (p *provider) one(t *testing.T, name string) *span {
	t.Helper()
	spans := p.named(t, name)
	if len(spans) != 1 {
		t.Fatalf("%d spans %q, want 1", len(spans), name)
	}
	return spans[0]
}

type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

var object = json.RawMessage(`{"type":"object"}`)

func tool(name string, fn func(ctx context.Context, args json.RawMessage) agent.Result) Tool {
	return Tool{ToolSpec: agent.ToolSpec{Name: name, Schema: object, Annotations: agent.Annotations{ReadOnly: true}, Replay: agent.ReplaySafe}, Fn: fn}
}

func setup(m ai.ChatModel, tools ...agent.Tool) session.Extension {
	return ext(func(b *session.Builder) error {
		b.AddModel("m", m)
		for _, t := range tools {
			b.AddTool(t)
		}
		return nil
	})
}

// run sends text and runs the turn under tracing.Run.
func run(t *testing.T, tracing otelsession.Tracing, exts ...session.Extension) (*session.Session, error) {
	t.Helper()
	sess, err := session.Open(t.Context(), memstore.New(), "", append([]session.Extension{tracing}, exts...)...)
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Do(t.Context(), session.Send{ID: "go", Msg: ai.UserText("go")}); err != nil {
		t.Fatal(err)
	}
	var runErr error
	for _, err := range tracing.Run(t.Context(), sess) {
		if err != nil {
			runErr = err
		}
	}
	return sess, runErr
}

func TestRun(t *testing.T) {
	p := &provider{}
	m := Script(Calls("", Call("c1", "echo", `{"text":"hi"}`)), Reply("done"))
	m.Usage = ai.Usage{Input: 10, CacheRead: 5, Output: 3}
	if _, err := run(t, otelsession.Tracing{TracerProvider: p, Agent: "helper"}, setup(m, Echo("echo"))); err != nil {
		t.Fatal(err)
	}

	agentSpan := p.one(t, "invoke_agent helper")
	if agentSpan.str("gen_ai.operation.name") != "invoke_agent" || agentSpan.str("gen_ai.agent.name") != "helper" {
		t.Fatalf("agent span attributes = %v", agentSpan.attrs)
	}
	if in, out := agentSpan.attrs["gen_ai.usage.input_tokens"].AsInt64(), agentSpan.attrs["gen_ai.usage.output_tokens"].AsInt64(); in != 30 || out != 6 {
		t.Fatalf("agent usage = %d in, %d out", in, out)
	}
	if got := agentSpan.eventNames(); !slices.Equal(got, []string{"run_start", "done"}) {
		t.Fatalf("agent events = %v", got)
	}
	if cause := agentSpan.events[0].attrs["agent.run.cause"].AsString(); cause != string(session.CauseInput) {
		t.Fatalf("cause = %q", cause)
	}

	chats := p.named(t, "chat fake-1")
	if len(chats) != 2 {
		t.Fatalf("%d chat spans", len(chats))
	}
	for _, c := range chats {
		if c.parent != agentSpan || c.kind != trace.SpanKindClient || c.str("gen_ai.provider.name") != "fake" ||
			c.attrs["gen_ai.usage.input_tokens"].AsInt64() != 15 {
			t.Fatalf("chat span = %+v", c)
		}
	}

	echo := p.one(t, "execute_tool echo")
	if echo.parent != agentSpan || echo.str("gen_ai.tool.call.id") != "c1" || echo.str("gen_ai.tool.name") != "echo" || echo.status != codes.Unset {
		t.Fatalf("tool span = %+v", echo)
	}
	for _, s := range p.spans {
		for k := range s.attrs {
			if strings.Contains(k, "messages") || strings.HasPrefix(k, "gen_ai.tool.call.") && k != "gen_ai.tool.call.id" {
				t.Errorf("content recorded by default: %s on %s", k, s.name)
			}
		}
	}
}

func TestRunError(t *testing.T) {
	p := &provider{}
	m := Script(Fail(fmt.Errorf("api: %w", ai.ErrTransient)))
	if _, err := run(t, otelsession.Tracing{TracerProvider: p}, setup(m)); err != nil {
		t.Fatalf("a model error ends the run with Done, Run yielded %v", err)
	}
	for _, name := range []string{"invoke_agent", "chat fake-1"} {
		if s := p.one(t, name); s.status != codes.Error || s.str("error.type") != "transient" {
			t.Fatalf("%s: status = %v, error.type = %q", name, s.status, s.str("error.type"))
		}
	}
}

func TestToolErrors(t *testing.T) {
	p := &provider{}
	m := Script(Calls("", Call("c1", "fail", `{}`), Call("c2", "unsure", `{}`)), Reply("done"))
	fail := tool("fail", func(context.Context, json.RawMessage) agent.Result { return agent.ErrorResult("secret failure") })
	unsure := tool("unsure", func(context.Context, json.RawMessage) agent.Result {
		return agent.ResultFromError(fmt.Errorf("send: %w", agent.ErrOutcomeUnknown))
	})
	if _, err := run(t, otelsession.Tracing{TracerProvider: p}, setup(m, fail, unsure)); err != nil {
		t.Fatal(err)
	}
	if s := p.one(t, "execute_tool fail"); s.status != codes.Error || s.str("error.type") != "tool_error" || s.desc != "" {
		t.Fatalf("fail: status = %v %q, error.type = %q", s.status, s.desc, s.str("error.type"))
	}
	if s := p.one(t, "execute_tool unsure"); s.status != codes.Error || s.str("error.type") != "outcome_unknown" {
		t.Fatalf("unsure: status = %v, error.type = %q", s.status, s.str("error.type"))
	}
}

func TestNestedCalls(t *testing.T) {
	p := &provider{}
	m := Script(Calls("", Call("c1", "outer", `{}`)), Reply("done"))
	outer := tool("outer", func(ctx context.Context, _ json.RawMessage) agent.Result {
		return agent.ExecuteTool(ctx, "echo", json.RawMessage(`{"text":"inner"}`))
	})
	if _, err := run(t, otelsession.Tracing{TracerProvider: p}, setup(m, outer, Echo("echo"))); err != nil {
		t.Fatal(err)
	}
	o, inner := p.one(t, "execute_tool outer"), p.one(t, "execute_tool echo")
	if inner.parent != o || inner.str("gen_ai.tool.call.id") != "c1/1" {
		t.Fatalf("nested span: parent %v, call id %q", inner.parent, inner.str("gen_ai.tool.call.id"))
	}
}

func TestParallelCalls(t *testing.T) {
	p := &provider{}
	m := Script(Calls("", Call("c1", "echo", `{"text":"a"}`), Call("c2", "echo", `{"text":"b"}`)), Reply("done"))
	if _, err := run(t, otelsession.Tracing{TracerProvider: p}, setup(m, Echo("echo"))); err != nil {
		t.Fatal(err)
	}
	if n := len(p.named(t, "execute_tool echo")); n != 2 {
		t.Fatalf("%d tool spans", n)
	}
}

func TestRecordContent(t *testing.T) {
	p := &provider{}
	m := Script(Calls("", Call("c1", "echo", `{"text":"`+strings.Repeat("x", 100)+`"}`), Call("c2", "fail", `{}`)), Reply("done"))
	fail := tool("fail", func(context.Context, json.RawMessage) agent.Result { return agent.ErrorResult("boom") })
	tracing := otelsession.Tracing{TracerProvider: p, RecordContent: true, MaxContentBytes: 40}
	if _, err := run(t, tracing, setup(m, Echo("echo"), fail)); err != nil {
		t.Fatal(err)
	}
	echo := p.one(t, "execute_tool echo")
	if args := echo.str("gen_ai.tool.call.arguments"); args != `{"text":"`+strings.Repeat("x", 31)+"…" {
		t.Fatalf("arguments = %q", args)
	}
	if res := echo.str("gen_ai.tool.call.result"); res != strings.Repeat("x", 40)+"…" {
		t.Fatalf("result = %q", res)
	}
	if s := p.one(t, "execute_tool fail"); s.desc != "boom" {
		t.Fatalf("error description = %q", s.desc)
	}
	for _, c := range p.named(t, "chat fake-1") {
		if c.str("gen_ai.input.messages") == "" || c.str("gen_ai.output.messages") == "" {
			t.Fatalf("chat content not recorded: %v", c.attrs)
		}
	}
}

func TestSuspended(t *testing.T) {
	p := &provider{}
	m := Script(Calls("", Call("c1", "ask", `{}`)), Reply("done"))
	ask := tool("ask", func(context.Context, json.RawMessage) agent.Result {
		return agent.Result{Suspend: &agent.Suspend{Reason: "question"}}
	})
	if _, err := run(t, otelsession.Tracing{TracerProvider: p}, setup(m, ask)); err != nil {
		t.Fatal(err)
	}
	s := p.one(t, "execute_tool ask")
	if len(s.events) != 1 || s.events[0].name != "suspended" || s.events[0].attrs["agent.suspend.reason"].AsString() != "question" {
		t.Fatalf("tool events = %+v", s.events)
	}
	agentSpan := p.one(t, "invoke_agent")
	i := slices.Index(agentSpan.eventNames(), "done")
	if i < 0 || agentSpan.events[i].attrs["agent.done.reason"].AsString() != session.ReasonSuspended ||
		!slices.Equal(agentSpan.events[i].attrs["agent.pending_calls"].AsStringSlice(), []string{"c1"}) {
		t.Fatalf("agent events = %+v", agentSpan.events)
	}
}

func TestCompacted(t *testing.T) {
	p := &provider{}
	m := Script(Calls("", Call("c1", "echo", `{"text":"hi"}`)), Reply("done"))
	// Compacts once, before the second model call, keeping the tool call.
	compactor := ext(func(b *session.Builder) error {
		b.BeforeModel(func(_ context.Context, mp session.ModelPoint) []session.Command {
			conv := mp.State.Conversation()
			if mp.State.CompactionID() != "" || len(conv) < 3 {
				return nil
			}
			return []session.Command{session.Compact{Base: "", FirstKeptID: conv[1].StepID, Summary: "asked"}}
		})
		return nil
	})
	sess, err := run(t, otelsession.Tracing{TracerProvider: p}, setup(m, Echo("echo")), compactor)
	if err != nil {
		t.Fatal(err)
	}
	agentSpan := p.one(t, "invoke_agent")
	i := slices.Index(agentSpan.eventNames(), "compacted")
	if i < 0 || agentSpan.events[i].attrs["agent.step.id"].AsString() != sess.State().CompactionID() {
		t.Fatalf("agent events = %+v", agentSpan.events)
	}
}

func TestConversation(t *testing.T) {
	p := &provider{}
	m := Script(Calls("", Call("c1", "echo", `{"text":"hi"}`)), Reply("done"))
	if _, err := run(t, otelsession.Tracing{TracerProvider: p, Conversation: "conv-1"}, setup(m, Echo("echo"))); err != nil {
		t.Fatal(err)
	}
	if got := p.one(t, "invoke_agent").str("gen_ai.conversation.id"); got != "conv-1" {
		t.Fatalf("agent conversation = %q", got)
	}
	for _, c := range p.named(t, "chat fake-1") {
		if got := c.str("gen_ai.conversation.id"); got != "conv-1" {
			t.Fatalf("chat conversation = %q", got)
		}
	}
	if _, ok := p.one(t, "execute_tool echo").attrs["gen_ai.conversation.id"]; ok {
		t.Fatal("tool span has gen_ai.conversation.id")
	}
}

func TestNoConversation(t *testing.T) {
	p := &provider{}
	if _, err := run(t, otelsession.Tracing{TracerProvider: p}, setup(Script(Reply("done")))); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"invoke_agent", "chat fake-1"} {
		if _, ok := p.one(t, name).attrs["gen_ai.conversation.id"]; ok {
			t.Fatalf("%s has gen_ai.conversation.id without Tracing.Conversation", name)
		}
	}
}

func TestAuxModelPurpose(t *testing.T) {
	p := &provider{}
	aux := Script(Reply("summary"))
	aux.ModelInfo.ID = "summary-1"
	summarizeOnce := ext(func(b *session.Builder) error {
		b.BeforeModel(func(ctx context.Context, _ session.ModelPoint) []session.Command {
			if len(aux.Requests()) > 0 {
				return nil
			}
			req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("summarize")}}
			if _, _, err := ai.Complete(ctx, session.AuxModel(ctx, "summary", aux), req); err != nil {
				t.Errorf("aux call: %v", err)
			}
			return nil
		})
		return nil
	})
	tracing := otelsession.Tracing{TracerProvider: p, Conversation: "conv-1"}
	if _, err := run(t, tracing, setup(Script(Reply("done"))), summarizeOnce); err != nil {
		t.Fatal(err)
	}
	agentSpan := p.one(t, "invoke_agent")
	summary := p.one(t, "chat summary-1")
	isTraced := summary.parent == agentSpan && summary.str("gen_ai.conversation.id") == "conv-1"
	if !isTraced || summary.str("agent.call.purpose") != "summary" {
		t.Fatalf("summary span = %+v", summary)
	}
	if _, ok := p.one(t, "chat fake-1").attrs["agent.call.purpose"]; ok {
		t.Fatal("the agent's chat span has agent.call.purpose")
	}
}

func TestModel(t *testing.T) {
	p := &provider{}
	tracing := otelsession.Tracing{TracerProvider: p, RecordContent: true}
	ctx, parent := p.Tracer("app").Start(t.Context(), "compact")
	text, _, err := ai.Complete(ctx, tracing.Model(Script(Reply("summary"))), ai.ChatRequest{Messages: []ai.Message{ai.UserText("summarize")}})
	if err != nil || text != "summary" {
		t.Fatalf("Complete = %q, %v", text, err)
	}
	c := p.one(t, "chat fake-1")
	if c.parent != parent || !strings.Contains(c.str("gen_ai.output.messages"), "summary") {
		t.Fatalf("chat span = %+v", c)
	}
}

func TestModelUnderMiddleware(t *testing.T) {
	// A summary model wrapped by the deprecated Model and called through the
	// middleware has the middleware's span only.
	p := &provider{}
	tracing := otelsession.Tracing{TracerProvider: p, Conversation: "conv-1"}
	aux := Script(Reply("summary"))
	aux.ModelInfo.ID = "summary-1"
	summarizeOnce := ext(func(b *session.Builder) error {
		b.BeforeModel(func(ctx context.Context, _ session.ModelPoint) []session.Command {
			if len(aux.Requests()) > 0 {
				return nil
			}
			req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("summarize")}}
			if _, _, err := ai.Complete(ctx, session.AuxModel(ctx, "summary", tracing.Model(aux)), req); err != nil {
				t.Errorf("aux call: %v", err)
			}
			return nil
		})
		return nil
	})
	if _, err := run(t, tracing, setup(Script(Reply("done"))), summarizeOnce); err != nil {
		t.Fatal(err)
	}
	if summary := p.one(t, "chat summary-1"); summary.str("agent.call.purpose") != "summary" {
		t.Fatalf("summary span = %+v", summary)
	}
}

func TestNoSpanInContext(t *testing.T) {
	// Without Run or a span of the application, model and tool spans are
	// roots and run events are dropped.
	p := &provider{}
	m := Script(Reply("done"))
	sess, err := session.Open(t.Context(), memstore.New(), "", otelsession.Tracing{TracerProvider: p}, setup(m))
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Do(t.Context(), session.Send{ID: "go", Msg: ai.UserText("go")}); err != nil {
		t.Fatal(err)
	}
	if _, err := Drain(t.Context(), sess); err != nil {
		t.Fatal(err)
	}
	if c := p.one(t, "chat fake-1"); c.parent != nil {
		t.Fatalf("chat parent = %v", c.parent)
	}
}

func TestRecovery(t *testing.T) {
	// Tracing writes nothing: recovery is the same with it.
	CheckRecovery(t, Scenario{
		Extensions: func() []session.Extension {
			m := Script(Calls("", Call("c1", "echo", `{"text":"hi"}`)), Reply("done"))
			return []session.Extension{otelsession.Tracing{TracerProvider: &provider{}}, setup(m, Echo("echo"))}
		},
		Inputs: []session.Command{session.Send{ID: "go", Msg: ai.UserText("go")}},
	})
}
