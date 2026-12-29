package session_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

func TestContextEditAndCustom(t *testing.T) {
	m := Script(Calls("", Call("c1", "echo", `{"text":"secret=42"}`)), Reply("ok"), Reply("ok2"))
	redact := ext(func(b *session.Builder) error {
		b.AfterIteration(func(ctx context.Context, it session.Iteration) []session.Command {
			var cmds []session.Command
			for _, r := range it.Results {
				if strings.Contains(r.Text(), "secret") {
					cmds = append(cmds, session.EditContext{Target: r.StepID, Replace: agent.Text("[secret]")})
				}
			}
			return cmds
		})
		return nil
	})
	sess := open(t, memstore.New(), model(m), tools(Echo("echo")), redact)
	do(t, sess, send("u", "go"))
	drain(t, sess)
	req := m.Requests()[1]
	if got := req.Messages[3].Text(); got != "[secret]" {
		t.Fatalf("redacted = %q", got)
	}
	do(t, sess,
		session.AppendCustom{Type: "note", Data: json.RawMessage(`{"n":1}`)},
		session.AppendCustom{Type: "note", Data: json.RawMessage(`{"n":2}`), Content: agent.Text("remember this")},
	)
	if got := sess.State().Custom("note"); len(got) != 2 || string(got[1]) != `{"n":2}` {
		t.Fatalf("custom = %s", got)
	}
	msgs := sess.State().Messages
	if msgs[len(msgs)-1].Text() != "remember this" {
		t.Fatalf("custom message missing: %s", roles(msgs))
	}
	// Omit the custom message.
	head := sess.State().Head
	do(t, sess, session.EditContext{Target: head, Omit: true})
	msgs = sess.State().Messages
	if msgs[len(msgs)-1].Text() == "remember this" {
		t.Fatal("omit not applied")
	}
}

func TestToolResults(t *testing.T) {
	// note records its argument in Detail, as tools that keep state do.
	note := Echo("note")
	note.Fn = func(_ context.Context, args json.RawMessage) agent.Result {
		return agent.Result{Content: agent.Text("noted"), Detail: args}
	}
	m := Script(
		Calls("", Call("c1", "note", `{"text":"a"}`), Call("c2", "echo", `{"text":"hi"}`)), Reply("ok1"),
		Calls("", Call("c3", "note", `{"text":"b"}`)), Reply("ok2"),
	)
	sess := open(t, memstore.New(), model(m), tools(note, Echo("echo")))
	do(t, sess, send("u1", "one"))
	drain(t, sess)
	firstEnd := sess.State().Head
	do(t, sess, send("u2", "two"))
	drain(t, sess)

	details := func(st session.State, names ...string) string {
		var out []string
		for _, r := range st.ToolResults(names...) {
			out = append(out, r.CallID+"="+string(r.Result.Detail))
		}
		return strings.Join(out, " ")
	}
	st := sess.State()
	if got := details(st, "note"); got != `c1={"text":"a"} c3={"text":"b"}` {
		t.Fatalf("note results = %s", got)
	}
	if got := st.ToolResults(); len(got) != 3 ||
		got[1].Name != "echo" ||
		got[1].Text() != "hi" ||
		string(got[1].Args) != `{"text":"hi"}` {
		t.Fatalf("all results = %+v", got)
	}
	if got := st.ToolResults("echo", "note"); len(got) != 3 {
		t.Fatalf("two names = %d results", len(got))
	}
	if got := st.ToolResults("missing"); len(got) != 0 {
		t.Fatalf("missing = %+v", got)
	}

	// ContextEdit and compaction change what the model sees, not the record.
	do(t, sess, session.EditContext{Target: st.ToolResults("note")[0].StepID, Omit: true})
	do(t, sess, compactKeepLast(sess.State(), "summary"))
	st = sess.State()
	if slices.ContainsFunc(st.Messages, func(msg ai.Message) bool { return msg.Role == ai.RoleTool }) {
		t.Fatalf("tool results still in context: %s", roles(st.Messages))
	}
	if got := details(st, "note"); got != `c1={"text":"a"} c3={"text":"b"}` {
		t.Fatalf("after compaction = %s", got)
	}
	if got := st.ToolResults("note")[0].Text(); got != "noted" {
		t.Fatalf("omitted content = %q", got)
	}

	// The results follow the branch.
	checkout(t, sess, firstEnd)
	if got := details(sess.State(), "note"); got != `c1={"text":"a"}` {
		t.Fatalf("on the first branch = %s", got)
	}
}

func TestToolResultsInWriteOrder(t *testing.T) {
	m := Script(Calls("", Call("c1", "ask", `{}`), Call("c2", "echo", `{"text":"x"}`)), Reply("end"))
	sess := open(t, memstore.New(), model(m), tools(ask, Echo("echo")))
	do(t, sess, send("u", "go"))
	drain(t, sess)
	if got := sess.State().ToolResults(); len(got) != 1 || got[0].CallID != "c2" {
		t.Fatalf("while suspended = %+v", got)
	}
	do(t, sess, session.Resume{CallID: "c1", Payload: json.RawMessage(`"answer"`)})
	drain(t, sess)
	st := sess.State()
	// The context keeps the call order; ToolResults keeps the write order.
	if st.Messages[3].ToolCallID != "c1" {
		t.Fatalf("context order = %s", st.Messages[3].ToolCallID)
	}
	if got := st.ToolResults(); len(got) != 2 ||
		got[0].CallID != "c2" ||
		got[1].CallID != "c1" ||
		got[1].Text() != `"answer"` {
		t.Fatalf("write order = %+v", got)
	}
}

// TestStateConversationKeptWhenResultInserted takes a State before a
// resumed call's result is placed ahead of a result written earlier: the
// State keeps the conversation it had.
func TestStateConversationKeptWhenResultInserted(t *testing.T) {
	m := Script(Calls("", Call("c1", "ask", `{}`), Call("c2", "echo", `{"text":"x"}`)), Reply("end"))
	sess := open(t, memstore.New(), model(m), tools(ask, Echo("echo")))
	// The custom message leaves the entries room to grow in place.
	do(t, sess, session.AppendCustom{Type: "note", Content: agent.Text("note")}, send("u", "go"))
	drain(t, sess)
	conversation := func(st session.State) string {
		var out []string
		for _, e := range st.Conversation() {
			out = append(out, string(e.Message.Role)+":"+e.Message.ToolCallID)
		}
		return strings.Join(out, " ")
	}
	suspended := sess.State()
	want := "user: user: assistant: tool:c2"
	if got := conversation(suspended); got != want {
		t.Fatalf("while suspended = %q, want %q", got, want)
	}
	do(t, sess, session.Resume{CallID: "c1", Payload: json.RawMessage(`"answer"`)})
	drain(t, sess)
	if got, answered := conversation(suspended), conversation(sess.State()); got != want {
		t.Fatalf(
			"State taken while suspended = %q after the result was inserted (now %q), want %q",
			got,
			answered,
			want,
		)
	}
}

// TestStateCustomAndSendsKept reads each State while later steps are
// written: it keeps the custom steps and Sends it had.
func TestStateCustomAndSendsKept(t *testing.T) {
	const appends = 20 // enough for the shared arrays to grow in place
	sess := open(t, memstore.New(), model(Script()))
	var readers sync.WaitGroup
	for i := range appends {
		do(t, sess, session.AppendCustom{Type: "note"}, send(fmt.Sprint("u", i), "hi"))
		st := sess.State()
		readers.Go(func() {
			if got := len(st.Custom("note")); got != i+1 {
				t.Errorf("State %d has %d custom steps, want %d", i, got, i+1)
			}
			if !st.IsSent(fmt.Sprint("u", i)) || st.IsSent(fmt.Sprint("u", i+1)) {
				t.Errorf("State %d does not report exactly the Sends up to u%d", i, i)
			}
		})
	}
	readers.Wait()
}

// TestStateMatchesReopenedAfterEveryAppend compares the State a session
// keeps up to date after each append with the State of the same Path
// opened again, through context edits, results inserted out of order,
// compactions and loadout changes.
func TestStateMatchesReopenedAfterEveryAppend(t *testing.T) {
	ctx := context.Background()
	m := Script(
		Calls("", Call("c1", "ask", `{}`), Call("c2", "echo", `{"text":"x"}`)),
		Reply("end"),
		Reply("end2"),
		Reply("end3"),
	)
	exts := []session.Extension{model(m), tools(ask, Echo("echo"))}
	st := memstore.New()
	var sess *session.Session
	check := func(after string) {
		t.Helper()
		current := sess.State()
		reopened, err := session.Open(ctx, st, current.Head, exts...)
		if err != nil {
			t.Fatalf("reopen after %s: %v", after, err)
		}
		if got, want := Snapshot(current), Snapshot(reopened.State()); got != want {
			t.Errorf("after %s: State differs from the reopened one\n got: %s\nwant: %s", after, got, want)
		}
	}
	observe := ext(func(b *session.Builder) error {
		b.Observe(func(_ context.Context, ev agent.Event) {
			if ev.Kind == agent.EventStepAppended {
				check("appending a " + ev.StepKind + " step")
			}
		})
		return nil
	})
	sess = open(t, st, append(slices.Clone(exts), observe)...)
	do(t, sess, session.AppendCustom{Type: "note", Content: agent.Text("note")})
	note := sess.State().Head
	do(t, sess, send("u", "go"))
	check("Send")
	drain(t, sess)
	do(t, sess, session.EditContext{Target: note, Omit: true})
	check("EditContext")
	do(t, sess, session.Resume{CallID: "c1", Payload: json.RawMessage(`"answer"`)})
	drain(t, sess)
	conversation := sess.State().Conversation()
	answer := conversation[len(conversation)-1].StepID
	do(t, sess, session.Compact{Base: sess.State().CompactionID(), FirstKeptID: answer, Summary: "summary"})
	check("Compact")
	do(t, sess, send("u2", "more"))
	drain(t, sess)
	do(t, sess, session.SetSection{Name: "extra", Text: "Be brief."}, send("u3", "again"))
	drain(t, sess)
	if got := roles(sess.State().Messages); got != "system,user,assistant,user,assistant,user,system,assistant" {
		t.Fatalf("roles = %s", got)
	}
}

func TestStateToolCalls(t *testing.T) {
	m := Script(Calls("", Call("c1", "ask", `{}`), Call("c2", "echo", `{"text":"x"}`)), Reply("end"))
	sess := open(t, memstore.New(), model(m), tools(ask, Echo("echo")))
	do(t, sess, send("u", "go"))
	statuses := func(st session.State) string {
		var out []string
		for _, call := range st.ToolCalls() {
			out = append(out, fmt.Sprintf("%s:%d:%v", call.Call.ID, call.Status, call.Result != nil))
		}
		return strings.Join(out, " ")
	}
	if got := statuses(sess.State()); got != "" {
		t.Fatalf("before the reply = %q, want none", got)
	}
	drain(t, sess)
	suspended := sess.State()
	wantSuspended := fmt.Sprintf("c1:%d:false c2:%d:true", agent.CallSuspended, agent.CallDone)
	if got := statuses(suspended); got != wantSuspended {
		t.Fatalf("while suspended = %q, want %q", got, wantSuspended)
	}
	do(t, sess, session.Resume{CallID: "c1", Payload: json.RawMessage(`"answer"`)})
	want := fmt.Sprintf("c1:%d:false c2:%d:true", agent.CallResumed, agent.CallDone)
	if got := statuses(sess.State()); got != want {
		t.Fatalf("after Resume = %q, want %q", got, want)
	}
	drain(t, sess)
	want = fmt.Sprintf("c1:%d:true c2:%d:true", agent.CallDone, agent.CallDone)
	if got := statuses(sess.State()); got != want {
		t.Fatalf("answered = %q, want %q", got, want)
	}
	// A State keeps the calls as they were when it was taken.
	if got := statuses(suspended); got != wantSuspended {
		t.Fatalf("State taken while suspended, once answered = %q, want %q", got, wantSuspended)
	}
}

// TestStateToolCallsReusedID keeps both calls when a provider reuses a call
// ID in a later message, as ToolResults keeps both results.
func TestStateToolCallsReusedID(t *testing.T) {
	m := Script(
		Calls("", Call("c1", "echo", `{"text":"first"}`)),
		Calls("", Call("c1", "echo", `{"text":"second"}`)),
		Reply("end"),
	)
	sess := open(t, memstore.New(), model(m), tools(Echo("echo")))
	do(t, sess, send("u", "go"))
	drain(t, sess)
	var got []string
	for _, call := range sess.State().ToolCalls() {
		got = append(got, fmt.Sprintf("%s:%s:%s", call.Call.ID, call.Call.Args, call.Result.Text()))
	}
	want := []string{`c1:{"text":"first"}:first`, `c1:{"text":"second"}:second`}
	if !slices.Equal(got, want) {
		t.Fatalf("ToolCalls = %q, want %q", got, want)
	}
}

// TestStateToolCallsCopied changes a result ToolCalls returned: other
// callers of the same State, and later States, do not see it.
func TestStateToolCallsCopied(t *testing.T) {
	m := Script(Calls("", Call("c1", "echo", `{"text":"x"}`)), Reply("end"))
	sess := open(t, memstore.New(), model(m), tools(Echo("echo")))
	do(t, sess, send("u", "go"))
	drain(t, sess)
	st := sess.State()
	st.ToolCalls()[0].Result.Result.IsError = true
	if st.ToolCalls()[0].Result.Result.IsError {
		t.Fatal("a change to a returned result reached another caller of the same State")
	}
	do(t, sess, send("u2", "more")) // a new State, projected on from the same calls
	if sess.State().ToolCalls()[0].Result.Result.IsError {
		t.Fatal("a change to a returned result reached a later State")
	}
}

func TestConfigAndLoadoutDiff(t *testing.T) {
	small := Script(Reply("small 1"), Reply("small 2"), Reply("small 3"))
	big := Script(Reply("big 1"), Reply("big 2"), Reply("big 3"))
	big.ModelInfo.Provider, big.ModelInfo.ID = "other", "big-1"
	deferred := Echo("search")
	deferred.ToolSpec.Exposure = agent.ExposureDeferred
	exts := ext(func(b *session.Builder) error {
		b.AddModel("small", small)
		b.AddModel("big", big)
		b.AddSection("a", "Section A")
		b.AddTool(Echo("echo"))
		b.AddTool(deferred)
		return nil
	})
	st := memstore.New()
	sess := open(t, st, exts)
	do(t, sess, send("u1", "one"))
	drain(t, sess)
	do(t, sess,
		session.SetModel{Ref: "big", Thinking: ai.ThinkingHigh},
		session.SetSection{Name: "b", Text: "Section B"},
		session.SetTools{Enable: []string{"search"}, Disable: []string{"echo"}},
		send("u2", "two"),
	)
	drain(t, sess)
	if len(small.Requests()) != 1 || len(big.Requests()) != 1 {
		t.Fatalf("requests: small=%d big=%d", len(small.Requests()), len(big.Requests()))
	}
	req := big.Requests()[0]
	// The disabled declaration stays (cache prefix); the new one is appended.
	if req.Thinking != ai.ThinkingHigh || toolNames(req.Tools) != "echo,search" {
		t.Fatalf("request = %+v", req)
	}
	// Prefix unchanged; the diff is appended at the end.
	wantDiff := "Section B\n\n[tool \"echo\" is disabled; do not call it]"
	if roles(req.Messages) != "system,user,assistant,user,system" || req.Messages[4].Text() != wantDiff {
		t.Fatalf("messages = %s %q", roles(req.Messages), req.Messages[4].Text())
	}
	s := sess.State()
	if s.Model != "big" || len(s.Sections) != 2 || !slices.Equal(s.Tools, []string{"search"}) {
		t.Fatalf("state = %+v", s)
	}
	if err := sess.Do(context.Background(), session.SetModel{Ref: "nope"}); err == nil {
		t.Fatal("unknown model accepted")
	}
	if err := sess.Do(context.Background(), session.SetModel{Thinking: "maximum"}); err == nil {
		t.Fatal("unknown thinking effort accepted")
	}

	// Config follows the branch: reopening at the first answer brings back the defaults.
	var firstHead string
	for _, step := range stepsOf(t, st) {
		if step.Kind == session.KindSettled {
			firstHead = step.ID
			break
		}
	}
	old, err := session.Open(context.Background(), st, firstHead, exts)
	if err != nil {
		t.Fatal(err)
	}
	if s := old.State(); s.Model != "small" || len(s.Sections) != 1 || !slices.Equal(s.Tools, []string{"echo"}) {
		t.Fatalf("branch state = %+v", s)
	}
	do(t, old, send("u3", "three"))
	drain(t, old)
	if got := old.State().Messages; got[len(got)-1].Text() != "small 2" {
		t.Fatalf("branch answer = %q", got[len(got)-1].Text())
	}
}

func toolNames(decls []ai.ToolDecl) string {
	var names []string
	for _, decl := range decls {
		names = append(names, decl.Name)
	}
	return strings.Join(names, ",")
}

// Disabling a tool keeps its declaration so the cached prefix stays valid;
// calls to it are rejected, and compaction drops the declaration.
func TestDisabledToolKeepsDeclaration(t *testing.T) {
	m := Script(
		Reply("r1"),
		Calls("", Call("c1", "echo", `{"text":"x"}`)), Reply("r2"),
		Reply("r3"),
		Reply("r4"),
	)
	sess := open(t, memstore.New(), model(m), tools(Echo("echo"), Echo("other")))
	do(t, sess, send("u1", "one"))
	drain(t, sess)

	do(t, sess, session.SetTools{Disable: []string{"echo"}}, send("u2", "two"))
	drain(t, sess)
	reqs := m.Requests()
	if toolNames(reqs[1].Tools) != toolNames(reqs[0].Tools) {
		t.Fatalf("tools changed: %s -> %s", toolNames(reqs[0].Tools), toolNames(reqs[1].Tools))
	}
	if loadout := sess.State().Loadout(); loadout.IsCallable("echo") || !loadout.IsCallable("other") {
		t.Fatalf("loadout = %+v", loadout)
	}
	// The call to the disabled tool is rejected.
	result := reqs[2].Messages[len(reqs[2].Messages)-1]
	if result.Role != ai.RoleTool || !result.IsError || !strings.Contains(result.Text(), "unknown tool") {
		t.Fatalf("result = %+v", result)
	}

	// Enabling it again only appends a note.
	do(t, sess, session.SetTools{Enable: []string{"echo"}}, send("u3", "three"))
	drain(t, sess)
	req := m.Requests()[3]
	if toolNames(req.Tools) != "echo,other" || !sess.State().Loadout().IsCallable("echo") {
		t.Fatalf("tools = %s", toolNames(req.Tools))
	}
	if got := req.Messages[len(req.Messages)-1].Text(); got != `[tool "echo" is available again]` {
		t.Fatalf("note = %q", got)
	}

	// Compaction drops disabled declarations.
	do(t, sess, session.SetTools{Disable: []string{"echo"}})
	do(t, sess, compactKeepLast(sess.State(), "summary"), send("u4", "four"))
	drain(t, sess)
	req = m.Requests()[4]
	if toolNames(req.Tools) != "other" || len(sess.State().Loadout().Disabled) != 0 {
		t.Fatalf("after compaction: tools = %s, loadout = %+v", toolNames(req.Tools), sess.State().Loadout())
	}
}

func TestRecoveryEquivalence(t *testing.T) {
	sc := Scenario{
		Extensions: func() []session.Extension {
			m := Script(
				Calls("thinking...", Call("c1", "echo", `{"text":"a"}`), Call("c2", "echo", `{"text":"b"}`)),
				Calls("", Call("c3", "write", `{"text":"c"}`), Call("c4", "echo", `{"text":"d"}`)),
				Reply("all done"),
			)
			m.Usage = ai.Usage{Input: 10, Output: 5}
			write := Echo("write")
			write.ToolSpec.Annotations = agent.Annotations{Destructive: true}
			lint := ext(func(b *session.Builder) error {
				b.AddSection("persona", "be brief")
				b.AfterIteration(func(ctx context.Context, it session.Iteration) []session.Command {
					if it.HasCalled("write") {
						return []session.Command{session.AppendCustom{Type: "lint", Content: agent.Text("lint ok")}}
					}
					return nil
				})
				return nil
			})
			return []session.Extension{model(m), tools(Echo("echo"), write), lint}
		},
		Inputs: []session.Command{send("u1", "start")},
	}
	CheckRecovery(t, sc)
}

func TestRecoveryEquivalenceWithDisabledTool(t *testing.T) {
	sc := Scenario{
		Extensions: func() []session.Extension {
			m := Script(
				Calls("", Call("c1", "echo", `{"text":"a"}`)),
				Calls("", Call("c2", "echo", `{"text":"b"}`)),
				Reply("done"),
			)
			once := ext(func(b *session.Builder) error {
				b.AfterIteration(func(ctx context.Context, it session.Iteration) []session.Command {
					if it.HasCalled("echo") && session.StateFrom(ctx).Loadout().IsCallable("echo") {
						return []session.Command{session.SetTools{Disable: []string{"echo"}}}
					}
					return nil
				})
				return nil
			})
			return []session.Extension{model(m), tools(Echo("echo")), once}
		},
		Inputs: []session.Command{send("u1", "start")},
	}
	CheckRecovery(t, sc)
}

func TestRecoveryEquivalenceWithCustomUsage(t *testing.T) {
	sc := Scenario{
		Extensions: func() []session.Extension {
			m := Script(Calls("", Call("c1", "echo", `{"text":"a"}`)), Reply("done"))
			m.Usage = ai.Usage{Input: 10, Output: 5}
			bill := ext(func(b *session.Builder) error {
				b.AfterIteration(func(ctx context.Context, it session.Iteration) []session.Command {
					if !it.HasCalled("echo") {
						return nil
					}
					billed := ai.Usage{Output: 3, CostUSD: 0.01}
					return []session.Command{session.AppendCustom{Type: "bill", Usage: billed}}
				})
				return nil
			})
			return []session.Extension{model(m), tools(Echo("echo")), bill}
		},
		Inputs: []session.Command{send("u1", "start")},
	}
	CheckRecovery(t, sc)
}

func TestRecoveryEquivalenceWithResume(t *testing.T) {
	exts := func() []session.Extension {
		m := Script(Calls("", Call("c1", "ask", `{}`), Call("c2", "echo", `{"text":"x"}`)), Reply("end"))
		return []session.Extension{model(m), tools(ask, Echo("echo")), approval()}
	}
	// Suspend first, then check recovery of the resumed part.
	st := memstore.New()
	sess := open(t, st, exts()...)
	do(t, sess, send("u", "go"))
	drain(t, sess)
	CheckRecovery(t, Scenario{
		Extensions: exts,
		Seed:       stepsOf(t, st),
		Inputs:     []session.Command{session.Resume{CallID: "c1", Payload: json.RawMessage(`"answer"`)}},
	})
}

// TestRecoveryEquivalenceWithUnknownThinking: a thinking effort recorded
// before SetModel checked it reads as the model default, as the adapters
// treated it then, instead of failing every later model call.
func TestRecoveryEquivalenceWithUnknownThinking(t *testing.T) {
	var m *Model
	exts := func() []session.Extension {
		m = Script(Reply("ok"))
		return []session.Extension{model(m)}
	}
	st := memstore.New()
	do(t, open(t, st, exts()...), session.SetModel{Thinking: ai.ThinkingHigh})
	steps := stepsOf(t, st)
	legacy := session.Step{
		ID:       "legacy",
		ParentID: steps[len(steps)-1].ID,
		Kind:     session.KindConfig,
		Body:     json.RawMessage(`{"thinking":"maximum"}`),
	}
	if err := st.Append(context.Background(), legacy); err != nil {
		t.Fatal(err)
	}

	sess := open(t, st, exts()...)
	if got := sess.State().Thinking; got != ai.ThinkingDefault {
		t.Fatalf("State.Thinking = %q, want the default", got)
	}
	do(t, sess, send("u", "go"))
	if e := last(drain(t, sess)); e.Reason == session.ReasonError {
		t.Fatalf("run failed: %+v", e)
	}
	if reqs := m.Requests(); len(reqs) != 1 || reqs[0].Thinking != ai.ThinkingDefault {
		t.Fatalf("requests = %+v", reqs)
	}
	CheckRecovery(t, Scenario{
		Extensions: exts,
		Seed:       append(steps, legacy),
		Inputs:     []session.Command{send("u", "go")},
	})
}

func TestAmbiguousOnRecovery(t *testing.T) {
	var calls atomic.Int32
	pay := Tool{
		ToolSpec: agent.ToolSpec{Name: "pay"}, // ReplayNever
		Fn: func(context.Context, json.RawMessage) agent.Result {
			calls.Add(1)
			return agent.TextResult("paid")
		},
	}
	m := Script(Calls("", Call("c1", "pay", `{}`)), Reply("ok"))
	base := memstore.New()
	// Crash right after ToolStarted (user, loadout, assistant, tool_started).
	sess := open(t, &CrashStore{Store: base, Limit: 4}, model(m), tools(pay))
	do(t, sess, send("u", "pay"))
	if _, err := Drain(context.Background(), sess); !errors.Is(err, ErrCrash) {
		t.Fatalf("expected crash, got %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d", calls.Load())
	}
	sess = open(t, base, model(m), tools(pay))
	drain(t, sess)
	if calls.Load() != 1 {
		t.Fatal("ReplayNever tool ran again")
	}
	if r := sess.State().Messages[3]; !r.IsError || !strings.Contains(r.Text(), "outcome is unknown") {
		t.Fatalf("result = %+v", r)
	}
}

func TestTurnStats(t *testing.T) {
	m := Script(
		Calls("", Call("c1", "rm", `{"text":"x"}`), Call("c2", "echo", `{"text":"y"}`)), // turn 1 suspends on rm
		Reply("removed"), // turn 2, after Resume
		Reply("one"),     // turn 3
		Reply("two"),     // turn 3, after a FollowUp
	)
	m.ByCall = true
	m.Usage = ai.Usage{Input: 10, Output: 1}
	rm := Echo("rm")
	rm.ToolSpec.Annotations = agent.Annotations{Destructive: true}
	followUp := ext(func(b *session.Builder) error {
		b.BeforeSettle(func(_ context.Context, st session.State) []session.Command {
			if st.LastUserText() != "third" || st.IsSent("f") {
				return nil
			}
			return []session.Command{session.Send{ID: "f", Msg: ai.UserText("more"), Mode: session.ModeFollowUp}}
		})
		return nil
	})
	exts := []session.Extension{model(m), approval(), tools(rm, Echo("echo")), followUp}
	st := memstore.New()
	sess := open(t, st, exts...)
	want := func(step string, modelCalls, toolCalls int) {
		t.Helper()
		turn := sess.State().Turn
		usage := ai.Usage{Input: 10 * modelCalls, Output: modelCalls}
		if turn.ModelCalls != modelCalls || turn.ToolCalls != toolCalls || turn.Usage != usage {
			t.Fatalf("%s: turn = %+v", step, turn)
		}
	}

	// StartID is the step that started the turn: the user message or the Resume.
	startsAtHead := func(step string) {
		t.Helper()
		head := sess.State().Head
		drain(t, sess)
		if got := sess.State().Turn.StartID; got != head {
			t.Fatalf("%s: StartID = %q, want %q", step, got, head)
		}
	}

	do(t, sess, send("u1", "first"))
	startsAtHead("first")
	want("suspended", 1, 1)
	do(t, sess, session.Resume{CallID: "c1", Payload: json.RawMessage(`{"Approved":true}`)})
	startsAtHead("resume")
	want("resumed", 1, 1)
	do(t, sess, compactAll(sess.State(), "summary")) // between turns: only in State.Usage
	want("compacted", 1, 1)
	if sess.State().Usage.Output != 2+3 {
		t.Fatalf("usage = %+v", sess.State().Usage)
	}
	do(t, sess, send("u3", "third"))
	startsAtHead("third")
	want("follow-up", 2, 0)
	if Snapshot(open(t, st, exts...).State()) != Snapshot(sess.State()) {
		t.Fatal("reopened state differs")
	}
}

// TestCustomUsage: custom steps count their usage as compactions do, in the
// turn only while one is in progress.
func TestCustomUsage(t *testing.T) {
	billed := ai.Usage{Input: 5, Output: 2, CostUSD: 0.01}
	custom := func(id, parentID string, kind session.StepKind) session.Step {
		return newStep(t, id, parentID, kind, session.CustomBody{Type: "bill", Content: agent.Text("x"), Usage: billed})
	}
	path := []session.Step{
		custom("before", "", session.KindCustom),
		messageStep(t, "u", "before", ai.UserText("go")),
		custom("in", "u", session.KindCustom),
		custom("in-message", "in", session.KindCustomMessage),
		settledStep(t, "s", "in-message", session.SettledBody{Reason: agent.ReasonStop}),
		custom("after", "s", session.KindCustom),
	}
	st := session.Project(path, session.Defaults{})
	if expected := billed.Add(billed); st.Turn.Usage != expected {
		t.Fatalf("Turn.Usage = %+v, want %+v", st.Turn.Usage, expected)
	}
	if expected := billed.Add(billed).Add(billed).Add(billed); st.Usage != expected {
		t.Fatalf("Usage = %+v, want %+v", st.Usage, expected)
	}
}

func TestStateOutcome(t *testing.T) {
	stopped := session.SettledBody{Reason: agent.ReasonStop}
	failed := session.SettledBody{Reason: session.ReasonError, Error: "boom"}
	user := func(id, parentID string) session.Step { return messageStep(t, id, parentID, ai.UserText("hi")) }
	answer := func(id, parentID string) session.Step { return messageStep(t, id, parentID, ai.AssistantText("ok")) }
	partial := ai.AssistantText("partial")
	partial.StopReason = ai.StopError
	cutShort := newStep(t, "a", "u", session.KindMessage, session.MessageBody{Msg: partial, Error: "boom"})
	tests := []struct {
		name       string
		path       []session.Step
		expected   session.SettledBody
		expectedOK bool
	}{
		{name: "empty path"},
		{name: "turn in progress", path: []session.Step{user("u", ""), answer("a", "u")}},
		{
			name:       "settled",
			path:       []session.Step{user("u", ""), answer("a", "u"), settledStep(t, "s", "a", stopped)},
			expected:   stopped,
			expectedOK: true,
		},
		{
			name:       "model error settled",
			path:       []session.Step{user("u", ""), cutShort, settledStep(t, "s", "a", failed)},
			expected:   failed,
			expectedOK: true,
		},
		{name: "model error not settled yet", path: []session.Step{user("u", ""), cutShort}},
		{
			name: "written after settled",
			path: []session.Step{
				user("u", ""), answer("a", "u"), settledStep(t, "s", "a", stopped),
				newStep(t, "c", "s", session.KindCustom, session.CustomBody{Type: "note"}),
			},
			expected:   stopped,
			expectedOK: true,
		},
		{
			name: "new input since",
			path: []session.Step{
				user("u", ""), answer("a", "u"), settledStep(t, "s", "a", stopped), user("u2", "s"),
			},
		},
		{
			name: "last settled wins",
			path: []session.Step{
				user("u", ""), answer("a", "u"), settledStep(t, "s", "a", stopped),
				user("u2", "s"), answer("a2", "u2"), settledStep(t, "s2", "a2", failed),
			},
			expected:   failed,
			expectedOK: true,
		},
		{
			name: "settled body does not decode",
			path: []session.Step{
				user("u", ""), answer("a", "u"), settledStep(t, "s", "a", stopped),
				user("u2", "s"), answer("a2", "u2"),
				{ID: "s2", ParentID: "a2", Kind: session.KindSettled, Body: json.RawMessage(`"stop"`)},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, ok := session.Project(tt.path, session.Defaults{}).Outcome()
			if ok != tt.expectedOK || body != tt.expected {
				t.Fatalf("Outcome() = %+v, %v; want %+v, %v", body, ok, tt.expected, tt.expectedOK)
			}
		})
	}
}

func TestStateOutcomeAfterRun(t *testing.T) {
	boom := errors.New("provider down")
	sess := open(t, memstore.New(), model(Script(Reply("ok"), Fail(boom))))
	do(t, sess, send("1", "a"))
	drain(t, sess)
	if body, ok := sess.State().Outcome(); !ok || body.Reason != agent.ReasonStop {
		t.Fatalf("after a reply: Outcome() = %+v, %v", body, ok)
	}
	do(t, sess, send("2", "b"))
	if body, ok := sess.State().Outcome(); ok {
		t.Fatalf("after new input: Outcome() = %+v, want none", body)
	}
	evs, err := Drain(context.Background(), sess)
	if err != nil {
		t.Fatalf("run error = %v, want the model error in Done.Err", err)
	}
	if done := evs[len(evs)-1]; done.Kind != agent.EventDone || !errors.Is(done.Err, boom) {
		t.Fatalf("last event = %+v, want Done with %v", done, boom)
	}
	want := session.SettledBody{Reason: session.ReasonError, Error: boom.Error()}
	if body, ok := sess.State().Outcome(); !ok || body != want {
		t.Fatalf("after a model error: Outcome() = %+v, %v; want %+v", body, ok, want)
	}
}

func TestAmbiguousMarkSurvivesStore(t *testing.T) {
	charge := Tool{
		ToolSpec: agent.ToolSpec{Name: "charge"},
		Fn: func(context.Context, json.RawMessage) agent.Result {
			return agent.ResultFromError(fmt.Errorf("charge: request timed out: %w", agent.ErrOutcomeUnknown))
		},
	}
	var ambiguous []bool
	inspect := ext(func(b *session.Builder) error {
		b.AfterIteration(func(_ context.Context, it session.Iteration) []session.Command {
			for _, r := range it.Results {
				ambiguous = append(ambiguous, agent.IsAmbiguous(r.Result))
			}
			return nil
		})
		return nil
	})
	m := Script(Calls("", Call("c1", "charge", `{}`)), Reply("ok"))
	base := memstore.New()
	// Crash right after the result (user, loadout, assistant, tool_started, result).
	sess := open(t, &CrashStore{Store: base, Limit: 5}, model(m), tools(charge), inspect)
	do(t, sess, send("u", "pay"))
	if _, err := Drain(context.Background(), sess); !errors.Is(err, ErrCrash) {
		t.Fatalf("expected crash, got %v", err)
	}
	// Recovery runs AfterIteration with the results read back from the Store.
	ambiguous = nil
	drain(t, open(t, base, model(m), tools(charge), inspect))
	if !slices.Equal(ambiguous, []bool{true}) {
		t.Fatalf("ambiguous after recovery = %v", ambiguous)
	}
}
