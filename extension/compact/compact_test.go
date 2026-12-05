package compact_test

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/compact"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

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

func send(id, text string) session.Send { return session.Send{ID: id, Msg: ai.UserText(text)} }

func open(t *testing.T, st session.Store, exts ...session.Extension) *session.Session {
	t.Helper()
	sess, err := session.Open(t.Context(), st, "", exts...)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func do(t *testing.T, sess *session.Session, cmds ...session.Command) {
	t.Helper()
	for _, c := range cmds {
		if err := sess.Do(t.Context(), c); err != nil {
			t.Fatalf("Do(%T): %v", c, err)
		}
	}
}

func drain(t *testing.T, sess *session.Session) []agent.Event {
	t.Helper()
	evs, err := Drain(t.Context(), sess)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return evs
}

func roles(msgs []ai.Message) string {
	var out []string
	for _, m := range msgs {
		out = append(out, string(m.Role))
	}
	return strings.Join(out, ",")
}

func countCompacted(evs []agent.Event) int {
	var n int
	for _, e := range evs {
		if e.Kind == agent.EventCompacted {
			n++
		}
	}
	return n
}

// fakeCompact records requests and answers SUMMARY1, SUMMARY2, ...
type fakeCompact struct {
	mu        sync.Mutex
	reqs      []compact.Request
	err       error
	errBilled ai.Usage // reported with err
}

func (f *fakeCompact) Compact(_ context.Context, req compact.Request) (compact.Summary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, req)
	if f.err != nil {
		return compact.Summary{Usage: f.errBilled}, f.err
	}
	return compact.Summary{Text: fmt.Sprintf("SUMMARY%d", len(f.reqs)), Usage: ai.Usage{Output: 3}}, nil
}

func (f *fakeCompact) compactor(p compact.Policy) compact.Compactor {
	return compact.Compactor{Compact: f.Compact, Policy: p}
}

func TestModel(t *testing.T) {
	var prompt string
	m := Script(func(req ai.ChatRequest) (ai.Message, error) {
		prompt = req.Messages[1].Text()
		return ai.AssistantText("the summary"), nil
	})
	sum, err := compact.Model(m)(context.Background(), compact.Request{
		Messages: []ai.Message{
			ai.UserText("fix the bug"),
			{Role: ai.RoleTool, ToolName: "read", Content: agent.Text(strings.Repeat("x", 5000))},
		},
		Previous:     "earlier",
		Instructions: "focus on files",
	})
	if err != nil || sum.Text != "the summary" {
		t.Fatalf("%+v %v", sum, err)
	}
	for _, want := range []string{"[user]: fix the bug", "earlier", "focus on files", "(truncated)"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	// A nil model is reported by Open, not at the first compaction.
	nilModel := compact.Compactor{Compact: compact.Model(nil)}
	if _, err := session.Open(t.Context(), memstore.New(), "", model(m), nilModel); err == nil {
		t.Fatal("Model(nil) accepted")
	}

	// A call billed before it failed reports the usage with the error.
	sum, err = compact.Model(billedFailure{usage: ai.Usage{Input: 50, Output: 7}})(context.Background(), compact.Request{
		Messages: []ai.Message{ai.UserText("fix the bug")},
	})
	if err == nil || sum.Usage != (ai.Usage{Input: 50, Output: 7}) {
		t.Fatalf("failed call: %+v %v", sum, err)
	}
}

// billedFailure is a summarizer whose reply, usage included, arrives
// before the stream fails.
type billedFailure struct{ usage ai.Usage }

func (billedFailure) Info() ai.ModelInfo { return ai.ModelInfo{Provider: "fake", ID: "billed-failure"} }

func (m billedFailure) Stream(context.Context, ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		if yield(ai.Chunk{StopReason: ai.StopEnd, Usage: &m.usage}, nil) {
			yield(ai.Chunk{}, errors.New("connection reset"))
		}
	}
}

func TestAutoCompaction(t *testing.T) {
	m := Script(Reply("first answer"), Reply("second answer"))
	m.ByCall = true
	m.ModelInfo.ContextWindow = 1000
	m.Usage = ai.Usage{Input: 900, Output: 10}
	f := &fakeCompact{}
	st := memstore.New()
	exts := []session.Extension{model(m), f.compactor(compact.Policy{ReserveTokens: 200, KeepRecentTokens: 10})}
	sess := open(t, st, exts...)
	do(t, sess, send("u1", "first question"))
	if evs := drain(t, sess); countCompacted(evs) != 0 {
		t.Fatal("compacted too early")
	}
	do(t, sess, send("u2", "second question"))
	evs := drain(t, sess)
	if countCompacted(evs) != 1 || len(f.reqs) != 1 {
		t.Fatalf("no compaction: %d requests", len(f.reqs))
	}
	if got := roles(f.reqs[0].Messages); got != "user" || f.reqs[0].Messages[0].Text() != "first question" {
		t.Fatalf("summarized %s", got)
	}
	req := m.Requests()[1]
	if roles(req.Messages) != "system,user,assistant,user" || !strings.Contains(req.Messages[1].Text(), "SUMMARY1") {
		t.Fatalf("request after compaction = %s", roles(req.Messages))
	}
	s := sess.State()
	if s.Usage.Output != 23 { // two answers (10 each) and the summary (3)
		t.Fatalf("usage = %+v", s.Usage)
	}
	if Snapshot(open(t, st, exts...).State()) != Snapshot(s) {
		t.Fatal("reopened state differs")
	}
}

// A failed summary that was billed still counts: the failure is recorded
// with its usage.
func TestAutoCompactionFailureUsage(t *testing.T) {
	emptySummarizer := Script(Reply(""))
	emptySummarizer.Usage = ai.Usage{Input: 50, Output: 7}
	tests := []struct {
		name       string
		summarizer ai.ChatModel
		expected   string
	}{
		{
			name:       "failed model call",
			summarizer: billedFailure{usage: ai.Usage{Input: 50, Output: 7}},
			expected:   "connection reset",
		},
		{name: "empty summary", summarizer: emptySummarizer, expected: "empty summary"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := Script(Reply("first answer"), Reply("second answer"))
			m.ByCall = true
			m.ModelInfo.ContextWindow = 1000
			m.Usage = ai.Usage{Input: 900, Output: 10}
			c := compact.Compactor{
				Compact: compact.Model(tt.summarizer),
				Policy:  compact.Policy{ReserveTokens: 200, KeepRecentTokens: 10},
			}
			sess := open(t, memstore.New(), model(m), c)
			do(t, sess, send("u1", "first question"))
			drain(t, sess)
			do(t, sess, send("u2", "second question"))
			if evs := drain(t, sess); countCompacted(evs) != 0 {
				t.Fatal("compacted with a failed summary")
			}
			s := sess.State()
			if failures := s.Custom(compact.FailedType); len(failures) != 1 ||
				!strings.Contains(string(failures[0]), tt.expected) {
				t.Fatalf("failures = %s", failures)
			}
			if s.Usage.Output != 27 || s.Turn.Usage.Output != 17 { // two answers (10 each) and the failed summary (7)
				t.Fatalf("usage = %+v, turn usage = %+v", s.Usage, s.Turn.Usage)
			}
		})
	}
}

func TestRecoveryEquivalenceWithBilledFailure(t *testing.T) {
	CheckRecovery(t, Scenario{
		Extensions: func() []session.Extension {
			c := compact.Compactor{
				Compact: compact.Model(billedFailure{usage: ai.Usage{Input: 50, Output: 7}}),
				Policy:  compact.Policy{ReserveTokens: 200, KeepRecentTokens: 300},
			}
			return futileCompaction(c, false)
		},
		Inputs: []session.Command{send("u", "go")},
	})
}

func TestOverflowCompactsAndRetries(t *testing.T) {
	overflow := fmt.Errorf("prompt too long: %w", ai.ErrContextOverflow)
	m := Script(Reply("a1"), Fail(overflow), Reply("a2"))
	m.ByCall = true
	f := &fakeCompact{}
	sess := open(t, memstore.New(), model(m), f.compactor(compact.Policy{KeepRecentTokens: 100_000}))
	do(t, sess, send("u1", "one"))
	drain(t, sess)
	do(t, sess, send("u2", "two"))
	evs := drain(t, sess)
	if e := evs[len(evs)-1]; e.Text != "a2" {
		t.Fatalf("last = %+v", e)
	}
	if len(f.reqs) != 1 || roles(f.reqs[0].Messages) != "user,assistant" {
		t.Fatalf("compaction requests = %+v", f.reqs)
	}
	if req := m.Requests()[2]; roles(req.Messages) != "system,user,user" || req.Messages[2].Text() != "two" {
		t.Fatalf("retry request = %s", roles(req.Messages))
	}

	// A failing summary ends the turn with the overflow.
	m = Script(Reply("a1"), Fail(overflow))
	m.ByCall = true
	f = &fakeCompact{err: errors.New("summarizer down")}
	sess = open(t, memstore.New(), model(m), f.compactor(compact.Policy{KeepRecentTokens: 100_000}))
	do(t, sess, send("u1", "one"))
	drain(t, sess)
	do(t, sess, send("u2", "two"))
	evs = drain(t, sess)
	if done := evs[len(evs)-1]; done.Reason != session.ReasonError || !errors.Is(done.Err, ai.ErrContextOverflow) {
		t.Fatalf("done = %+v", done)
	}
}

func TestNowAndFailure(t *testing.T) {
	m := Script(Reply("a1"), Reply("a2"), Reply("a3"))
	m.ByCall = true
	f := &fakeCompact{}
	c := f.compactor(compact.Policy{KeepRecentTokens: 1})
	st := memstore.New()
	sess := open(t, st, model(m), c)
	do(t, sess, send("u1", "one"))
	drain(t, sess)
	if err := c.Now(t.Context(), sess, "keep names"); err != nil {
		t.Fatal(err)
	}
	if len(f.reqs) != 1 || f.reqs[0].Instructions != "keep names" {
		t.Fatalf("reqs = %+v", f.reqs)
	}
	s := sess.State()
	if roles(s.Messages) != "system,user,assistant" || !s.Settled {
		t.Fatalf("after compact: %s settled=%v", roles(s.Messages), s.Settled)
	}
	// Iterative summary: the previous one is passed along.
	do(t, sess, send("u2", "two"))
	drain(t, sess)
	if err := c.Now(t.Context(), sess, ""); err != nil {
		t.Fatal(err)
	}
	if f.reqs[1].Previous != "SUMMARY1" {
		t.Fatalf("previous = %q", f.reqs[1].Previous)
	}

	// A failing summary that was not billed: Now returns the error and
	// records nothing.
	f.err = errors.New("summarizer down")
	n := st.Len()
	if err := c.Now(t.Context(), sess, ""); err == nil || st.Len() != n {
		t.Fatalf("failed compaction: err=%v steps %d→%d", err, n, st.Len())
	}
}

// summaryCall is what a model middleware saw of an auxiliary call.
type summaryCall struct {
	purpose string
	stepID  string
	head    string // StateFrom(ctx).Head
	modelID string // ModelInfoFrom(ctx).ID
}

func recordSummaryCalls(calls *[]summaryCall) session.Extension {
	return ext(func(b *session.Builder) error {
		b.WrapModel(func(next agent.ModelFunc) agent.ModelFunc {
			return func(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
				if step := agent.StepFrom(ctx); step.Purpose != "" {
					info, _ := session.ModelInfoFrom(ctx)
					*calls = append(*calls, summaryCall{
						purpose: step.Purpose,
						stepID:  step.StepID,
						head:    session.StateFrom(ctx).Head,
						modelID: info.ID,
					})
				}
				return next(ctx, req)
			}
		})
		return nil
	})
}

// compactionParent returns the step the only compaction of st follows.
func compactionParent(t *testing.T, st *memstore.Store) string {
	t.Helper()
	steps, _ := st.Steps(t.Context())
	for _, s := range steps {
		if s.Kind == session.KindCompaction {
			return s.ParentID
		}
	}
	t.Fatal("no compaction step")
	return ""
}

// The summary call of Model goes through the session's model middleware,
// marked by Purpose and following the head the compaction is based on.
func TestModelCallsThroughMiddleware(t *testing.T) {
	tests := []struct {
		name    string
		compact func(t *testing.T, c compact.Compactor, sess *session.Session)
	}{
		{
			name: "automatic",
			compact: func(t *testing.T, _ compact.Compactor, sess *session.Session) {
				do(t, sess, send("u2", "second question"))
				if evs := drain(t, sess); countCompacted(evs) != 1 {
					t.Fatal("no automatic compaction")
				}
			},
		},
		{
			name: "Now",
			compact: func(t *testing.T, c compact.Compactor, sess *session.Session) {
				if err := c.Now(t.Context(), sess, ""); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := Script(Reply("first answer"), Reply("second answer"))
			m.ByCall = true
			m.ModelInfo.ContextWindow = 1000
			m.Usage = ai.Usage{Input: 900, Output: 10}
			summarizer := Script(Reply("the summary"))
			summarizer.ModelInfo.ID = "summary-1"
			c := compact.Compactor{
				Compact: compact.Model(summarizer),
				Policy:  compact.Policy{ReserveTokens: 200, KeepRecentTokens: 10},
			}
			var calls []summaryCall
			st := memstore.New()
			sess := open(t, st, model(m), recordSummaryCalls(&calls), c)
			do(t, sess, send("u1", "first question"))
			drain(t, sess)

			tt.compact(t, c, sess)
			head := compactionParent(t, st)
			want := summaryCall{purpose: compact.Purpose, stepID: head, head: head, modelID: "summary-1"}
			if len(calls) != 1 || calls[0] != want {
				t.Fatalf("middleware saw %+v, want %+v", calls, want)
			}
		})
	}
}

// A failed Now that was billed records its usage, without stopping
// automatic compaction in the turn.
func TestNowFailureWithUsage(t *testing.T) {
	m := Script(Reply("first answer"), Reply("second answer"))
	m.ByCall = true
	m.ModelInfo.ContextWindow = 1000
	m.Usage = ai.Usage{Input: 900, Output: 10}
	f := &fakeCompact{err: errors.New("summarizer down"), errBilled: ai.Usage{Output: 7}}
	c := f.compactor(compact.Policy{ReserveTokens: 200, KeepRecentTokens: 10})
	sess := open(t, memstore.New(), model(m), c)
	do(t, sess, send("u1", "first question"))
	drain(t, sess)
	do(t, sess, send("u2", "second question"))

	if err := c.Now(t.Context(), sess, ""); err == nil || !strings.Contains(err.Error(), "summarizer down") {
		t.Fatalf("Now = %v", err)
	}
	s := sess.State()
	if failures := s.Custom(compact.ManualFailedType); len(failures) != 1 || len(s.Custom(compact.FailedType)) != 0 {
		t.Fatalf("manual failures = %s, automatic failures = %s", failures, s.Custom(compact.FailedType))
	}
	if s.Usage.Output != 17 { // the first answer (10) and the failed summary (7)
		t.Fatalf("usage = %+v", s.Usage)
	}

	f.err = nil
	if evs := drain(t, sess); countCompacted(evs) != 1 {
		t.Fatal("automatic compaction did not run after a failed Now")
	}
}

// futileCompaction is a tool loop whose policy keeps more than compaction
// can fit: the section and the KeepRecentTokens kept exceed the threshold
// (window 1000 − reserve 200), however much is summarized.
func futileCompaction(c compact.Compactor, isByCall bool) []session.Extension {
	payload := map[string]string{"text": strings.Repeat("word ", 160)} // ~200 tokens
	m := Script(
		Calls("", Call("c1", "echo", payload)),
		Calls("", Call("c2", "echo", payload)),
		Calls("", Call("c3", "echo", payload)),
		Calls("", Call("c4", "echo", payload)),
		Reply("done"),
	)
	m.ByCall = isByCall
	m.ModelInfo.ContextWindow = 1000
	m.Usage = ai.Usage{Input: 900, Output: 10}
	section := ext(func(b *session.Builder) error { b.AddSection("rules", strings.Repeat("rule ", 80)); return nil })
	return []session.Extension{model(m), tools(Echo("echo")), section, c}
}

func TestAutoCompactionThatCannotHelp(t *testing.T) {
	// Compacting cannot get under the threshold: no summary at every
	// iteration, one failure for the turn.
	f := &fakeCompact{}
	c := f.compactor(compact.Policy{ReserveTokens: 200, KeepRecentTokens: 700})
	var failures []error
	c.OnFailure = func(_ context.Context, err error) { failures = append(failures, err) }
	sess := open(t, memstore.New(), futileCompaction(c, false)...)
	do(t, sess, send("u", "go"))
	evs := drain(t, sess)
	if len(f.reqs) != 0 || countCompacted(evs) != 0 ||
		len(failures) != 1 || !strings.Contains(failures[0].Error(), "KeepRecentTokens") {
		t.Fatalf("summaries = %d, compacted = %d, failures = %v", len(f.reqs), countCompacted(evs), failures)
	}
	st := sess.State()
	if recorded := st.Custom(compact.FailedType); len(recorded) != 1 ||
		!strings.Contains(string(recorded[0]), st.Turn.StartID) {
		t.Fatalf("recorded failures = %s", recorded)
	}
	if st.LastAnswer() != "done" {
		t.Fatalf("answer = %q", st.LastAnswer())
	}

	// Keeping less fits: compaction still runs.
	f = &fakeCompact{}
	keepingLess := f.compactor(compact.Policy{ReserveTokens: 200, KeepRecentTokens: 300})
	sess = open(t, memstore.New(), futileCompaction(keepingLess, true)...)
	do(t, sess, send("u", "go"))
	drain(t, sess)
	if len(f.reqs) == 0 || len(sess.State().Custom(compact.FailedType)) != 0 {
		t.Fatalf("summaries = %d, failures = %d", len(f.reqs), len(sess.State().Custom(compact.FailedType)))
	}
}

func TestRecoveryEquivalenceWithCompactionThatCannotHelp(t *testing.T) {
	CheckRecovery(t, Scenario{
		Extensions: func() []session.Extension {
			return futileCompaction((&fakeCompact{}).compactor(compact.Policy{ReserveTokens: 200, KeepRecentTokens: 700}), false)
		},
		Inputs: []session.Command{send("u", "go")},
	})
}

func TestPolicyRatios(t *testing.T) {
	// KeepRecentTokens alone keeps too much for a 1000-token window; the
	// ratio scales it down so compaction can help.
	f := &fakeCompact{}
	scaled := f.compactor(compact.Policy{ReserveTokens: 200, KeepRecentTokens: 700, KeepRecentRatio: 0.3})
	sess := open(t, memstore.New(), futileCompaction(scaled, true)...)
	do(t, sess, send("u", "go"))
	drain(t, sess)
	if len(f.reqs) == 0 || len(sess.State().Custom(compact.FailedType)) != 0 {
		t.Fatalf("summaries = %d, failures = %d", len(f.reqs), len(sess.State().Custom(compact.FailedType)))
	}

	// The reserve ratio alone sets the threshold; with a token count too,
	// the smaller wins.
	compacts := func(policy compact.Policy) bool {
		m := Script(Reply("first answer"), Reply("second answer"))
		m.ByCall = true
		m.ModelInfo.ContextWindow = 1000
		m.Usage = ai.Usage{Input: 900, Output: 10}
		sess := open(t, memstore.New(), model(m), (&fakeCompact{}).compactor(policy))
		do(t, sess, send("u1", "first question"))
		drain(t, sess)
		do(t, sess, send("u2", "second question"))
		return countCompacted(drain(t, sess)) > 0
	}
	if !compacts(compact.Policy{ReserveRatio: 0.2, KeepRecentTokens: 10}) {
		t.Fatal("reserve ratio 0.2: no compaction")
	}
	if compacts(compact.Policy{ReserveTokens: 50, ReserveRatio: 0.2, KeepRecentTokens: 10}) {
		t.Fatal("reserve min(50, 20%): compacted")
	}

	for _, bad := range []float64{-0.1, 1, math.NaN()} {
		c := f.compactor(compact.Policy{KeepRecentRatio: bad})
		if _, err := session.Open(t.Context(), memstore.New(), "", model(Script()), c); err == nil {
			t.Fatalf("ratio %v accepted", bad)
		}
	}
}

func TestRecoveryEquivalenceWithPolicyRatios(t *testing.T) {
	payload := map[string]string{"text": strings.Repeat("word ", 160)} // ~200 tokens
	// Answer from the last message, not from how many replies the
	// request holds: compaction removes replies.
	next := func(req ai.ChatRequest) (ai.Message, error) {
		var n int
		if last := req.Messages[len(req.Messages)-1]; last.Role == ai.RoleTool {
			n, _ = strconv.Atoi(strings.TrimPrefix(last.ToolCallID, "c"))
		}
		if n == 3 {
			return ai.AssistantText("done"), nil
		}
		return Calls("", Call("c"+strconv.Itoa(n+1), "echo", payload))(req)
	}
	CheckRecovery(t, Scenario{
		Extensions: func() []session.Extension {
			m := Script(next, next, next, next)
			m.ModelInfo.ContextWindow = 1000
			m.Usage = ai.Usage{Input: 900, Output: 10}
			// The summary depends only on its input, so it is the same after recovery.
			c := compact.Compactor{
				Compact: func(_ context.Context, req compact.Request) (compact.Summary, error) {
					return compact.Summary{
						Text:  fmt.Sprintf("%s+%d", req.Previous, len(req.Messages)),
						Usage: ai.Usage{Output: 3},
					}, nil
				},
				Policy: compact.Policy{ReserveTokens: 200, KeepRecentTokens: 700, KeepRecentRatio: 0.3},
			}
			return []session.Extension{model(m), tools(Echo("echo")), c}
		},
		Inputs: []session.Command{send("u", "go")},
	})
}

// DefaultPolicy compacts small context windows too: with the token counts
// alone, a 32k window would keep the whole conversation and never compact.
func TestDefaultPolicySmallWindow(t *testing.T) {
	m := Script(Reply("first answer"), Reply("second answer"))
	m.ByCall = true
	m.ModelInfo.ContextWindow = 32_000
	m.Usage = ai.Usage{Input: 27_000, Output: 10}
	ctx := t.Context()
	sess, err := session.Open(ctx, memstore.New(), "",
		ext(func(b *session.Builder) error { b.AddModel("m", m); return nil }),
		compact.Compactor{Compact: compact.Model(Script(Reply("the summary")))})
	if err != nil {
		t.Fatal(err)
	}
	for i, text := range []string{"first question", strings.Repeat("long question ", 3000)} {
		if err := sess.Do(ctx, session.Send{ID: strconv.Itoa(i), Msg: ai.UserText(text)}); err != nil {
			t.Fatal(err)
		}
		if _, err := Drain(ctx, sess); err != nil {
			t.Fatal(err)
		}
	}
	if req := m.Requests()[1]; !strings.Contains(req.Messages[0].Text(), "the summary") {
		t.Fatalf("not compacted: %q", req.Messages[0].Text())
	}
}
