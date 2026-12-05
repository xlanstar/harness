package validate_test

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/agent/agenttest"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/validate"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

func exts(m *Model, v validate.Reply) []session.Extension {
	return []session.Extension{
		ext(func(b *session.Builder) error {
			b.AddModel("m", m)
			b.AddTool(Echo("echo"))
			return nil
		}),
		v,
	}
}

// cut answers with text cut at the output limit.
func cut(text string) Response {
	return func(ai.ChatRequest) (ai.Message, error) {
		msg := ai.AssistantText(text)
		msg.StopReason = ai.StopLength
		return msg, nil
	}
}

// emptyThen answers with only thinking until the user's message has been
// followed by n retry prompts, then with text. The empty replies are
// omitted from the context, so every retry gets this response again.
func emptyThen(n int, text string) Response {
	return func(req ai.ChatRequest) (ai.Message, error) {
		var retries int
		for i, m := range req.Messages {
			if m.Role != ai.RoleUser {
				continue
			}
			if !strings.Contains(m.Text(), "reply was empty") {
				retries = 0 // a new turn
				continue
			}
			retries++
			if prev := req.Messages[i-1]; prev.Role == ai.RoleAssistant && prev.Text() == "" {
				return ai.Message{}, stringError("the empty reply was sent back")
			}
		}
		if retries >= n {
			return ai.AssistantText(text), nil
		}
		return ai.Message{
			Role:       ai.RoleAssistant,
			Content:    []ai.Part{{Type: ai.PartThinking, Text: "hmm", Signature: "sig"}},
			StopReason: ai.StopEnd,
		}, nil
	}
}

type stringError string

func (e stringError) Error() string { return string(e) }

func turn(t *testing.T, sess *session.Session, id string) agent.Event {
	t.Helper()
	if err := sess.Do(t.Context(), session.Send{ID: id, Msg: ai.UserText("go")}); err != nil {
		t.Fatal(err)
	}
	evs, err := Drain(t.Context(), sess)
	if err != nil {
		t.Fatal(err)
	}
	return evs[len(evs)-1]
}

func open(t *testing.T, m *Model, v validate.Reply) *session.Session {
	t.Helper()
	sess, err := session.Open(t.Context(), memstore.New(), "", exts(m, v)...)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func countPrompts(st session.State, substr string) int {
	return countPromptMessages(st.Messages, substr)
}

func countPromptMessages(msgs []ai.Message, substr string) int {
	var n int
	for _, m := range msgs {
		if m.Role == ai.RoleUser && strings.Contains(m.Text(), substr) {
			n++
		}
	}
	return n
}

func TestCutReply(t *testing.T) {
	tests := []struct {
		name      string
		v         validate.Reply
		responses []Response
		reason    string
		continues int
	}{
		{
			name:      "ends",
			v:         validate.Reply{},
			responses: []Response{cut("Once upon")},
			reason:    validate.ReasonLength,
			continues: 0,
		},
		{
			name:      "continues",
			v:         validate.Reply{MaxContinues: 2},
			responses: []Response{cut("Once upon"), Reply(" a time.")},
			reason:    agent.ReasonStop,
			continues: 1,
		},
		{
			name:      "gives up",
			v:         validate.Reply{MaxContinues: 2},
			responses: []Response{cut("a"), cut("b"), cut("c")},
			reason:    validate.ReasonLength,
			continues: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sess := open(t, Script(tt.responses...), tt.v)
			if ev := turn(t, sess, "u"); ev.Kind != agent.EventDone || ev.Reason != tt.reason {
				t.Fatalf("last event = %v %q, want done %q", ev.Kind, ev.Reason, tt.reason)
			}
			if n := countPrompts(sess.State(), "cut off"); n != tt.continues {
				t.Fatalf("%d continue prompts, want %d", n, tt.continues)
			}
		})
	}
}

func TestCutToolCallIsNotChecked(t *testing.T) {
	calls := func(req ai.ChatRequest) (ai.Message, error) {
		msg, err := Calls("", Call("c1", "echo", `{"text":"hi"}`))(req)
		msg.StopReason = ai.StopLength
		return msg, err
	}
	sess := open(t, Script(calls, Reply("done")), validate.Reply{})
	if ev := turn(t, sess, "u"); ev.Reason != agent.ReasonStop || ev.Text != "done" {
		t.Fatalf("last event = %q %q", ev.Reason, ev.Text)
	}
}

func TestEmptyReply(t *testing.T) {
	tests := []struct {
		name    string
		v       validate.Reply
		empties int
		reason  string
		retries int
	}{
		{name: "retried", v: validate.Reply{}, empties: 1, reason: agent.ReasonStop, retries: 1},
		{
			name:    "default limit",
			v:       validate.Reply{},
			empties: 5,
			reason:  validate.ReasonEmpty,
			retries: validate.DefaultMaxEmpty,
		},
		{name: "limit", v: validate.Reply{MaxEmpty: 3}, empties: 3, reason: agent.ReasonStop, retries: 3},
		{name: "no retries", v: validate.Reply{MaxEmpty: -1}, empties: 1, reason: validate.ReasonEmpty, retries: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := Script(emptyThen(tt.empties, "hello"))
			sess := open(t, m, tt.v)
			ev := turn(t, sess, "u")
			if ev.Kind != agent.EventDone || ev.Reason != tt.reason {
				t.Fatalf("last event = %v %q, want done %q", ev.Kind, ev.Reason, tt.reason)
			}
			st := sess.State()
			if n := countPrompts(st, "reply was empty"); n != tt.retries {
				t.Fatalf("%d retries, want %d", n, tt.retries)
			}
			if len(m.Requests()) != tt.retries+1 {
				t.Fatalf("%d model calls, want %d", len(m.Requests()), tt.retries+1)
			}
			if tt.reason == agent.ReasonStop && st.LastAnswer() != "hello" {
				t.Fatalf("answer = %q", st.LastAnswer())
			}
		})
	}
}

func TestEmptyCountStartsAgainEachTurn(t *testing.T) {
	m := &Model{Responses: []Response{emptyThen(9, ""), emptyThen(1, "hello")}}
	sess := open(t, m, validate.Reply{MaxEmpty: 1})
	if ev := turn(t, sess, "u1"); ev.Reason != validate.ReasonEmpty {
		t.Fatalf("first turn: reason = %q", ev.Reason)
	}
	// The empty reply that ended the first turn stays in the context, so
	// the second turn gets the second response.
	if ev := turn(t, sess, "u2"); ev.Reason != agent.ReasonStop || ev.Text != "hello" {
		t.Fatalf("second turn: %q %q", ev.Reason, ev.Text)
	}
}

func TestRecoveryEquivalence(t *testing.T) {
	scenarios := map[string]func() []session.Extension{
		"empty retried": func() []session.Extension {
			return exts(Script(emptyThen(2, "hello")), validate.Reply{})
		},
		"empty gives up": func() []session.Extension {
			return exts(Script(emptyThen(9, "")), validate.Reply{})
		},
		"cut continued": func() []session.Extension {
			return exts(Script(cut("a"), cut("b"), Reply("c")), validate.Reply{MaxContinues: 3})
		},
	}
	for name, newExts := range scenarios {
		t.Run(name, func(t *testing.T) {
			CheckRecovery(t, Scenario{
				Extensions: newExts,
				Inputs:     []session.Command{session.Send{ID: "u", Msg: ai.UserText("go")}},
			})
		})
	}
}

func TestReply_Decide(t *testing.T) {
	user := ai.UserText("go")
	answer := ai.AssistantText("hello")
	cutReply := ai.AssistantText("Once upon")
	cutReply.StopReason = ai.StopLength
	cutCall := ai.Message{
		Role:       ai.RoleAssistant,
		Content:    []ai.Part{{Type: ai.PartToolCall, ToolCall: &ai.ToolCall{ID: "c1", Name: "echo", Args: []byte(`{"te`)}}},
		StopReason: ai.StopLength,
	}
	empty := ai.Message{
		Role:       ai.RoleAssistant,
		Content:    []ai.Part{{Type: ai.PartThinking, Text: "hmm", Signature: "sig"}},
		StopReason: ai.StopEnd,
	}
	continuePrompt := ai.UserText(validate.Reply{MaxContinues: 1}.Decide([]ai.Message{user, cutReply}).Prompt)
	emptyPrompt := ai.UserText(validate.Reply{}.Decide([]ai.Message{user, empty}).Prompt)
	continues := validate.Decision{Control: agent.Control{Continue: true}, Prompt: continuePrompt.Text()}
	retries := validate.Decision{Control: agent.Control{Continue: true}, Prompt: emptyPrompt.Text(), OmitReply: true}
	endLength := validate.Decision{Control: agent.Control{End: true, Reason: validate.ReasonLength}}
	endEmpty := validate.Decision{Control: agent.Control{End: true, Reason: validate.ReasonEmpty}}

	tests := []struct {
		name     string
		v        validate.Reply
		msgs     []ai.Message
		expected validate.Decision
	}{
		{name: "no reply", v: validate.Reply{}, msgs: []ai.Message{user}},
		{name: "answer", v: validate.Reply{}, msgs: []ai.Message{user, answer}},
		{name: "cut tool call", v: validate.Reply{}, msgs: []ai.Message{user, cutCall}},
		{name: "cut ends by default", v: validate.Reply{}, msgs: []ai.Message{user, cutReply}, expected: endLength},
		{
			name:     "cut continues",
			v:        validate.Reply{MaxContinues: 1},
			msgs:     []ai.Message{user, cutReply},
			expected: continues,
		},
		{
			name:     "cut gives up",
			v:        validate.Reply{MaxContinues: 1},
			msgs:     []ai.Message{user, cutReply, continuePrompt, cutReply},
			expected: endLength,
		},
		{
			name:     "other prompt starts the count again",
			v:        validate.Reply{MaxContinues: 1},
			msgs:     []ai.Message{user, cutReply, ai.UserText("go on"), cutReply},
			expected: continues,
		},
		{
			name:     "messages after the reply ignored",
			v:        validate.Reply{MaxContinues: 1},
			msgs:     []ai.Message{user, cutReply, ai.UserText("added by another hook")},
			expected: continues,
		},
		{name: "empty retried", v: validate.Reply{}, msgs: []ai.Message{user, empty}, expected: retries},
		{
			name:     "empty gives up",
			v:        validate.Reply{MaxEmpty: 1},
			msgs:     []ai.Message{user, emptyPrompt, empty},
			expected: endEmpty,
		},
		{name: "empty without retries", v: validate.Reply{MaxEmpty: -1}, msgs: []ai.Message{user, empty}, expected: endEmpty},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.v.Decide(tt.msgs); got != tt.expected {
				t.Fatalf("Decide = %+v, want %+v", got, tt.expected)
			}
		})
	}
}

// executorHooks are the agent.Hooks of a turn executor that holds its
// context in msgs and checks its replies with Decide as the godoc says,
// without package session.
type executorHooks struct {
	model agent.ModelFunc
	tools []ai.ToolDecl
	v     validate.Reply
	msgs  []ai.Message
}

func (h *executorHooks) PrepareModel(context.Context, error) (agent.Prepared, error) {
	return agent.Prepared{Request: ai.ChatRequest{Messages: slices.Clone(h.msgs), Tools: h.tools}, Model: h.model}, nil
}

func (h *executorHooks) AfterIteration(context.Context, agent.Iteration) (agent.Control, error) {
	d := h.v.Decide(h.msgs)
	if d.OmitReply {
		h.msgs = h.msgs[:len(h.msgs)-1]
	}
	if d.Prompt != "" {
		h.msgs = append(h.msgs, ai.UserText(d.Prompt))
	}
	return d.Control, nil
}

func (*executorHooks) BeforeSettle(context.Context) (agent.Control, error) {
	return agent.Control{}, nil
}

// runExecutor runs a turn of a turn executor using v, recording its facts
// in a Recorder and adding the recorded messages to its context.
func runExecutor(t *testing.T, m *Model, v validate.Reply) agent.Outcome {
	t.Helper()
	exec, err := agent.NewExecutor([]agent.Tool{Echo("echo")}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var decls []ai.ToolDecl
	for _, spec := range exec.Specs() {
		decls = append(decls, spec.Decl())
	}
	hooks := &executorHooks{model: m.Stream, tools: decls, v: v, msgs: []ai.Message{ai.UserText("go")}}
	rec := &agenttest.Recorder{}
	loop := agent.Loop{
		Exec:  exec,
		Hooks: hooks,
		Commit: func(ctx context.Context, f agent.Fact) (string, error) {
			id, err := rec.Commit(ctx, f)
			if err == nil && (f.Kind == agent.FactAssistant || f.Kind == agent.FactToolResult) {
				hooks.msgs = append(hooks.msgs, f.Message)
			}
			return id, err
		},
		Emit: func(agent.Event) {},
	}
	outcome, err := loop.Run(t.Context(), agent.Start{})
	if err != nil {
		t.Fatal(err)
	}
	return outcome
}

// requestOutline returns the role and text of every message of every
// request, and the names of the tools called.
func requestOutline(m *Model) [][]string {
	var out [][]string
	for _, req := range m.Requests() {
		var msgs []string
		for _, msg := range req.Messages {
			line := string(msg.Role) + ": " + msg.Text()
			var lineSb388 strings.Builder
			for _, c := range msg.ToolCalls() {
				lineSb388.WriteString(" call " + c.Name)
			}
			line += lineSb388.String()
			msgs = append(msgs, line)
		}
		out = append(out, msgs)
	}
	return out
}

// TestReply_Decide_turnExecutor runs each turn once in a session and once
// in a turn executor following Decide's godoc: the executor sends the same
// requests and ends with the same reason.
func TestReply_Decide_turnExecutor(t *testing.T) {
	cutCall := func(req ai.ChatRequest) (ai.Message, error) {
		msg, err := Calls("", Call("c1", "echo", `{"text":"hi"}`))(req)
		msg.StopReason = ai.StopLength
		return msg, err
	}
	emptyThenCut := func(req ai.ChatRequest) (ai.Message, error) {
		if countPromptMessages(req.Messages, "reply was empty") > 0 {
			return cut("a")(req)
		}
		return emptyThen(1, "")(req)
	}
	tests := []struct {
		name      string
		v         validate.Reply
		responses func() []Response
		reason    string
		calls     int
	}{
		{
			name:      "cut ends by default",
			v:         validate.Reply{},
			responses: func() []Response { return []Response{cut("Once upon")} },
			reason:    validate.ReasonLength,
			calls:     1,
		},
		{
			name:      "cut continued",
			v:         validate.Reply{MaxContinues: 2},
			responses: func() []Response { return []Response{cut("Once upon"), Reply(" a time.")} },
			reason:    agent.ReasonStop,
			calls:     2,
		},
		{
			name:      "cut gives up",
			v:         validate.Reply{MaxContinues: 2},
			responses: func() []Response { return []Response{cut("a"), cut("b"), cut("c")} },
			reason:    validate.ReasonLength,
			calls:     3,
		},
		{
			name:      "cut tool call not checked",
			v:         validate.Reply{},
			responses: func() []Response { return []Response{cutCall, Reply("done")} },
			reason:    agent.ReasonStop,
			calls:     2,
		},
		{
			name:      "empty retried",
			v:         validate.Reply{},
			responses: func() []Response { return []Response{emptyThen(2, "hello")} },
			reason:    agent.ReasonStop,
			calls:     3,
		},
		{
			name:      "empty gives up",
			v:         validate.Reply{},
			responses: func() []Response { return []Response{emptyThen(9, "")} },
			reason:    validate.ReasonEmpty,
			calls:     validate.DefaultMaxEmpty + 1,
		},
		{
			name:      "empty without retries",
			v:         validate.Reply{MaxEmpty: -1},
			responses: func() []Response { return []Response{emptyThen(9, "")} },
			reason:    validate.ReasonEmpty,
			calls:     1,
		},
		{
			name:      "empty then cut",
			v:         validate.Reply{MaxContinues: 1},
			responses: func() []Response { return []Response{emptyThenCut, Reply("b")} },
			reason:    agent.ReasonStop,
			calls:     3,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sessionModel := Script(tt.responses()...)
			sess := open(t, sessionModel, tt.v)
			if ev := turn(t, sess, "u"); ev.Kind != agent.EventDone || ev.Reason != tt.reason {
				t.Fatalf("session: last event = %v %q, want done %q", ev.Kind, ev.Reason, tt.reason)
			}

			executorModel := Script(tt.responses()...)
			outcome := runExecutor(t, executorModel, tt.v)
			if outcome.Status != agent.StatusSettled || outcome.Reason != tt.reason {
				t.Fatalf("executor: outcome = %v %q, want settled %q", outcome.Status, outcome.Reason, tt.reason)
			}

			got, expected := requestOutline(executorModel), requestOutline(sessionModel)
			if len(got) != tt.calls {
				t.Fatalf("executor: %d model calls, want %d", len(got), tt.calls)
			}
			if !reflect.DeepEqual(got, expected) {
				t.Fatalf("executor requests = %q, want the session's %q", got, expected)
			}
		})
	}
}
