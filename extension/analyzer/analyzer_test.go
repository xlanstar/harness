package analyzer_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/analyzer"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

func echo() agent.Tool {
	return Tool{ToolSpec: agent.ToolSpec{Name: "echo", Description: "Echo the input."}, Fn: func(context.Context, json.RawMessage) agent.Result {
		return agent.TextResult(strings.Repeat("result ", 50))
	}}
}

func TestAnalyzerRecordsSessionCalls(t *testing.T) {
	m := Script(Calls("", Call("c1", "echo", `{"x":1}`)), Reply("done"))
	m.Usage = ai.Usage{Input: 10, CacheRead: 30, Output: 5, CostUSD: 0.002}
	m.ModelInfo.ContextWindow = 1000
	var log bytes.Buffer
	rec := &analyzer.Recorder{Log: &log}
	sess, err := session.Open(t.Context(), memstore.New(), "",
		ext(func(b *session.Builder) error {
			b.AddModel("main", m)
			b.AddSection("system", "You are a test.")
			b.AddTool(echo())
			return nil
		}),
		analyzer.Analyzer{Recorder: rec},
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

	records := rec.Records()
	if len(records) != 2 {
		t.Fatalf("records = %d, want 2", len(records))
	}
	first, second := records[0], records[1]
	if first.Label != analyzer.DefaultLabel || first.ModelRef != "main" || first.Model != "fake-1" ||
		first.Provider != "fake" || first.ContextWindow != 1000 || first.Step == "" {
		t.Fatalf("first = %+v", first)
	}
	if p := first.Analysis.Prefix; p.Status != analyzer.StatusFirst || p.Added != len(first.Messages) {
		t.Fatalf("first prefix = %+v", p)
	}
	a := second.Analysis
	if a.Prefix.Status != analyzer.StatusAppend || a.Prefix.Previous != first.Seq ||
		a.Prefix.Kept != len(first.Messages) || a.Prefix.Added != 2 || a.Prefix.Dropped != 0 || a.Prefix.KeptTokens == 0 {
		t.Fatalf("second prefix = %+v (first had %d messages)", a.Prefix, len(first.Messages))
	}
	for _, c := range []analyzer.Category{
		analyzer.CategoryTools, analyzer.CategorySystem, analyzer.CategoryUser,
		analyzer.CategoryToolCall, analyzer.CategoryToolResult,
	} {
		if a.Composition[c] == 0 {
			t.Errorf("composition[%s] = 0: %v", c, a.Composition)
		}
	}
	sum := 0
	for _, n := range a.Composition {
		sum += n
	}
	if sum != a.EstimatedTokens || a.EstimatedTokens != ai.EstimateTokens(m.Requests()[1]) {
		t.Fatalf("composition sums to %d, estimated %d, want %d", sum, a.EstimatedTokens, ai.EstimateTokens(m.Requests()[1]))
	}
	if a.InputTokens != 40 || a.CacheHitRate != 0.75 || a.ContextTokens != 45 || a.WindowUsage != 0.045 {
		t.Fatalf("usage analysis = %+v", a)
	}
	// The first response is what the second request carries.
	if first.Response != second.Messages[len(first.Messages)] {
		t.Fatal("the response is not the next request's assistant message")
	}
	msg, ok := rec.Message(second.Messages[len(second.Messages)-1])
	if !ok || msg.Role != ai.RoleTool || msg.ToolName != "echo" || msg.Parts[0].Category != analyzer.CategoryToolResult {
		t.Fatalf("tool result = %+v", msg)
	}
	if tool, ok := rec.Tool(second.Tools[0]); !ok || tool.Name != "echo" || tool.Tokens == 0 {
		t.Fatalf("tool = %+v", tool)
	}

	// The log reloads to the same records, and the next call is compared
	// with the last loaded one.
	again := &analyzer.Recorder{}
	if err := again.Load(bytes.NewReader(append(log.Bytes(), `{"record":{"seq":`...))); err != nil {
		t.Fatal(err)
	}
	if !slices.EqualFunc(again.Records(), records, func(x, y analyzer.Record) bool {
		bx, _ := json.Marshal(x)
		by, _ := json.Marshal(y)
		return bytes.Equal(bx, by)
	}) {
		t.Fatal("reloaded records differ")
	}
	d, ok := again.Detail(second.Seq)
	if !ok || slices.Contains(d.Messages, nil) || slices.Contains(d.Tools, nil) || len(d.Sections) != 1 || d.Sections[0] == nil ||
		d.Response == nil || d.Response.Parts[0].Text != "done" {
		t.Fatalf("reloaded detail = %+v", d)
	}
	req := m.Requests()[1]
	req.Messages = append(req.Messages, ai.AssistantText("done"), ai.UserText("more"))
	drain(again.Wrap(analyzer.DefaultLabel, Script(Reply("ok"))).Stream(t.Context(), req))
	last := again.Records()[2]
	if last.Seq != 3 || last.Analysis.Prefix.Status != analyzer.StatusAppend || last.Analysis.Prefix.Previous != 2 {
		t.Fatalf("after reload = %+v", last)
	}
	if c := last.Analysis.Cache; c.Source != 2 || c.Verdict != analyzer.CacheUnknown {
		t.Fatalf("cache after reload = %+v, want the loaded record as the source", c)
	}
}

// TestModelRef checks that session calls take the ref and context window of
// the model they are made with, and that wrapped calls take neither from
// the session.
func TestModelRef(t *testing.T) {
	small := Script(Reply("1"))
	small.ModelInfo.ContextWindow = 1000
	big := Script(Calls("", Call("c1", "aside", `{}`)), Reply("2"))
	big.ByCall = true // first called in the second turn
	big.ModelInfo.ID, big.ModelInfo.ContextWindow = "fake-big", 5000
	sideModel := Script(Reply("aside"))
	sideModel.ModelInfo.ContextWindow = 200
	rec := &analyzer.Recorder{}
	aside := Tool{ToolSpec: agent.ToolSpec{Name: "aside", Description: "Ask a side model."}, Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
		drain(rec.Wrap("side", sideModel).Stream(ctx, ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}))
		return agent.TextResult("ok")
	}}
	sess, err := session.Open(t.Context(), memstore.New(), "",
		ext(func(b *session.Builder) error {
			b.AddModel("small", small)
			b.AddModel("big", big)
			b.AddTool(aside)
			return nil
		}),
		analyzer.Analyzer{Recorder: rec},
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []session.Command{
		session.Send{Msg: ai.UserText("go")},
		session.SetModel{Ref: "big"},
		session.Send{Msg: ai.UserText("again")},
	} {
		if err := sess.Do(t.Context(), cmd); err != nil {
			t.Fatal(err)
		}
		if _, err := Drain(t.Context(), sess); err != nil {
			t.Fatal(err)
		}
	}

	type call struct {
		label, modelRef string
		window          int
	}
	var got []call
	for _, r := range rec.Records() {
		got = append(got, call{r.Label, r.ModelRef, r.ContextWindow})
	}
	want := []call{
		{analyzer.DefaultLabel, "small", 1000},
		{analyzer.DefaultLabel, "big", 5000},
		{"side", "", 200},
		{analyzer.DefaultLabel, "big", 5000},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("calls = %+v, want %+v", got, want)
	}
}

// TestDeprecatedModelsWindow checks that the deprecated Analyzer.Models
// still gives the window of a session model that reports none, and does not
// override one that does.
func TestDeprecatedModelsWindow(t *testing.T) {
	unknown := Script(Reply("1"))
	unknown.ModelInfo.ContextWindow = 0
	known := Script(Reply("2"))
	known.ModelInfo.ContextWindow = 1000
	rec := &analyzer.Recorder{}
	sess, err := session.Open(t.Context(), memstore.New(), "",
		ext(func(b *session.Builder) error {
			b.AddModel("unknown", unknown)
			b.AddModel("known", known)
			return nil
		}),
		analyzer.Analyzer{Recorder: rec, Models: map[string]ai.ModelInfo{
			"unknown": {ContextWindow: 3000},
			"known":   {ContextWindow: 3000},
		}},
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []session.Command{
		session.Send{Msg: ai.UserText("go")},
		session.SetModel{Ref: "known"},
		session.Send{Msg: ai.UserText("again")},
	} {
		if err := sess.Do(t.Context(), cmd); err != nil {
			t.Fatal(err)
		}
		if _, err := Drain(t.Context(), sess); err != nil {
			t.Fatal(err)
		}
	}

	got := []int{}
	for _, r := range rec.Records() {
		got = append(got, r.ContextWindow)
	}
	if want := []int{3000, 1000}; !slices.Equal(got, want) {
		t.Fatalf("windows = %v, want %v", got, want)
	}
}

// TestAuxiliaryCallLabel checks that a call made through session.AuxModel
// is labeled by its purpose and compared with the previous call of that
// purpose, without the session's model ref or sections.
func TestAuxiliaryCallLabel(t *testing.T) {
	summarizer := &Model{Responses: []Response{Reply("s1"), Reply("s2")}, ByCall: true}
	summarizer.ModelInfo.ContextWindow = 200
	rec := &analyzer.Recorder{}
	sess, err := session.Open(t.Context(), memstore.New(), "",
		ext(func(b *session.Builder) error {
			b.AddModel("main", &Model{Responses: []Response{Reply("1"), Reply("2")}, ByCall: true})
			b.AddSection("system", "You are a test.")
			return nil
		}),
		analyzer.Analyzer{Recorder: rec, Scope: "conv-1", Label: "main"},
	)
	if err != nil {
		t.Fatal(err)
	}
	summarize := func() {
		ctx := sess.Context(t.Context())
		req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("summarize")}}
		drain(session.AuxModel(ctx, "compact", summarizer).Stream(ctx, req))
	}
	for _, text := range []string{"go", "again"} {
		if err := sess.Do(t.Context(), session.Send{Msg: ai.UserText(text)}); err != nil {
			t.Fatal(err)
		}
		if _, err := Drain(t.Context(), sess); err != nil {
			t.Fatal(err)
		}
		summarize()
	}

	records := rec.Records()
	if len(records) != 4 {
		t.Fatalf("records = %d, want 4", len(records))
	}
	for i, want := range []struct {
		label, modelRef string
		previous        int64
	}{
		{"main", "main", 0},
		{"compact", "", 0},
		{"main", "main", 1},
		{"compact", "", 2},
	} {
		r := records[i]
		if r.Scope != "conv-1" {
			t.Errorf("record %d scope = %q, want the analyzer's", i, r.Scope)
		}
		if r.Label != want.label || r.ModelRef != want.modelRef || r.Analysis.Prefix.Previous != want.previous {
			t.Errorf("record %d = label %q, model ref %q, previous %d; want %+v",
				i, r.Label, r.ModelRef, r.Analysis.Prefix.Previous, want)
		}
		isSummary := want.label == "compact"
		if hasSections := r.Sections != nil; hasSections == isSummary {
			t.Errorf("record %d sections = %v", i, r.Sections)
		}
		if isSummary && (r.ContextWindow != 200 || r.Step == "") {
			t.Errorf("summary %d = window %d, step %q; want the summarizer's window and a step", i, r.ContextWindow, r.Step)
		}
	}
}

// TestWrapUnderAnalyzer checks that a model wrapped by Recorder.Wrap and
// called through the session's middleware is recorded once, by the
// Analyzer with that Recorder, and that the wrapper still records when no
// Analyzer with its Recorder is in the chain.
func TestWrapUnderAnalyzer(t *testing.T) {
	rec, other := &analyzer.Recorder{}, &analyzer.Recorder{}
	sess, err := session.Open(t.Context(), memstore.New(), "",
		ext(func(b *session.Builder) error {
			b.AddModel("main", Script(Reply("1")))
			return nil
		}),
		analyzer.Analyzer{Recorder: rec, Scope: "conv-1"},
	)
	if err != nil {
		t.Fatal(err)
	}
	ctx := sess.Context(t.Context())
	req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("summarize")}}
	drain(session.AuxModel(ctx, "compact", rec.Wrap("compact", Script(Reply("s")))).Stream(ctx, req))
	drain(session.AuxModel(ctx, "compact", other.Wrap("side", Script(Reply("s")))).Stream(ctx, req))

	type call struct{ scope, label string }
	gotRec := []call{}
	for _, r := range rec.Records() {
		gotRec = append(gotRec, call{r.Scope, r.Label})
	}
	wantRec := []call{{"conv-1", "compact"}, {"conv-1", "compact"}}
	if !slices.Equal(gotRec, wantRec) {
		t.Errorf("analyzer's recorder calls = %+v, want %+v", gotRec, wantRec)
	}
	gotOther := []call{}
	for _, r := range other.Records() {
		gotOther = append(gotOther, call{r.Scope, r.Label})
	}
	wantOther := []call{{"", "side"}}
	if !slices.Equal(gotOther, wantOther) {
		t.Errorf("other recorder calls = %+v, want %+v", gotOther, wantOther)
	}
}

// TestScopes checks that two conversations sharing a Recorder and starting
// alike, so with the same step IDs, are each compared within their scope.
func TestScopes(t *testing.T) {
	rec := &analyzer.Recorder{}
	openSession := func(scope string) *session.Session {
		t.Helper()
		sess, err := session.Open(t.Context(), memstore.New(), "",
			ext(func(b *session.Builder) error {
				b.AddModel("main", &Model{Responses: []Response{Reply("1"), Reply("2")}, ByCall: true})
				return nil
			}),
			analyzer.Analyzer{Recorder: rec, Scope: scope},
		)
		if err != nil {
			t.Fatal(err)
		}
		return sess
	}
	turn := func(sess *session.Session, text string) {
		t.Helper()
		if err := sess.Do(t.Context(), session.Send{ID: text, Msg: ai.UserText(text)}); err != nil {
			t.Fatal(err)
		}
		if _, err := Drain(t.Context(), sess); err != nil {
			t.Fatal(err)
		}
	}
	a, b := openSession("a"), openSession("b")
	turn(a, "go")
	turn(b, "go")
	turn(a, "again")
	turn(b, "again")

	type call struct {
		scope    string
		status   analyzer.Status
		previous int64
	}
	var got []call
	for _, r := range rec.Records() {
		got = append(got, call{r.Scope, r.Analysis.Prefix.Status, r.Analysis.Prefix.Previous})
	}
	want := []call{
		{"a", analyzer.StatusFirst, 0},
		{"b", analyzer.StatusFirst, 0},
		{"a", analyzer.StatusAppend, 1},
		{"b", analyzer.StatusAppend, 2},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("calls = %+v, want %+v", got, want)
	}
	if first := rec.Records(); first[0].Step != first[1].Step {
		t.Fatalf("steps %q and %q differ: the conversations do not start alike", first[0].Step, first[1].Step)
	}
}

func TestSections(t *testing.T) {
	m := &Model{Responses: []Response{Reply("1"), Reply("2")}, ByCall: true, ModelInfo: ai.ModelInfo{Provider: "fake", ID: "fake-1"}}
	rec := &analyzer.Recorder{}
	sess, err := session.Open(t.Context(), memstore.New(), "",
		ext(func(b *session.Builder) error {
			b.AddModel("main", m)
			b.AddSection("system", "You are a test.")
			b.AddSection("notes", "Notes v1.")
			b.AddSection("old", "Old rules.")
			return nil
		}),
		analyzer.Analyzer{Recorder: rec},
	)
	if err != nil {
		t.Fatal(err)
	}
	turn := func(cmds ...session.Command) {
		t.Helper()
		for _, cmd := range cmds {
			if err := sess.Do(t.Context(), cmd); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := Drain(t.Context(), sess); err != nil {
			t.Fatal(err)
		}
	}
	turn(session.Send{Msg: ai.UserText("go")})
	turn(
		session.SetSection{Name: "notes", Text: "Notes v2."},
		session.SetSection{Name: "old"},
		session.SetSection{Name: "new", Text: "New rules."},
		session.Send{Msg: ai.UserText("again")},
	)

	records := rec.Records()
	first, second := records[0].Analysis, records[1].Analysis
	if len(first.Sections) != 3 || first.SectionsRemoved != nil {
		t.Fatalf("first sections = %+v", first.Sections)
	}
	for _, s := range first.Sections {
		if s.Location != analyzer.SectionInPrefix || s.Message != 0 || s.Change != "" || s.Tokens == 0 {
			t.Fatalf("first section = %+v", s)
		}
	}
	got := map[string]analyzer.SectionStat{}
	for _, s := range second.Sections {
		got[s.Name] = s
	}
	last := len(records[1].Messages) - 1 // the loadout difference, written just before the call
	want := map[string]analyzer.SectionStat{
		"system": {Name: "system", Location: analyzer.SectionInPrefix, Message: 0},
		"notes":  {Name: "notes", Location: analyzer.SectionAppended, Message: last, Change: analyzer.SectionChanged},
		"new":    {Name: "new", Location: analyzer.SectionAppended, Message: last, Change: analyzer.SectionAdded},
	}
	if len(got) != len(want) {
		t.Fatalf("second sections = %+v", second.Sections)
	}
	for name, w := range want {
		g := got[name]
		g.Tokens = 0
		if g != w {
			t.Errorf("section %s = %+v, want %+v", name, g, w)
		}
	}
	if !slices.Equal(second.SectionsRemoved, []string{"old"}) {
		t.Fatalf("removed = %v", second.SectionsRemoved)
	}
	sec, ok := rec.Section(records[1].Sections[1])
	if !ok || sec.Name != "notes" || sec.Text != "Notes v2." || sec.Tokens == 0 {
		t.Fatalf("section = %+v", sec)
	}

	// A middleware outside the analyzer rewrote the instructions.
	rec = &analyzer.Recorder{}
	sess, err = session.Open(t.Context(), memstore.New(), "",
		ext(func(b *session.Builder) error {
			b.AddModel("main", Script(Reply("ok")))
			b.AddSection("system", "You are a test.")
			b.WrapModel(func(next agent.ModelFunc) agent.ModelFunc {
				return func(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
					return next(ctx, req.MapText(strings.ToUpper))
				}
			})
			return nil
		}),
		analyzer.Analyzer{Recorder: rec},
	)
	if err != nil {
		t.Fatal(err)
	}
	turn(session.Send{Msg: ai.UserText("go")})
	if s := rec.Records()[0].Analysis.Sections[0]; s.Location != analyzer.SectionMissing || s.Message != -1 {
		t.Fatalf("rewritten section = %+v", s)
	}

	// A wrapped model is not the session's: no sections.
	drain(rec.Wrap("compact", Script(Reply("summary"))).Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("x")}}))
	if r := rec.Records()[1]; r.Sections != nil || r.Analysis.Sections != nil {
		t.Fatalf("wrapped call sections = %+v", r)
	}
}

// drain reads a stream to the end, ignoring its errors: the Recorder
// records failed calls too, and the tests check them there.
func drain(seq iter.Seq2[ai.Chunk, error]) {
	for _, err := range seq {
		_ = err
	}
}

// replyModel answers every request with the same message, without keeping
// the requests as aitest.Model does.
type replyModel struct{ reply ai.Message }

func (replyModel) Info() ai.ModelInfo { return ai.ModelInfo{Provider: "fake", ID: "fake-1"} }

func (m replyModel) Stream(ctx context.Context, _ ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	return StreamMessage(ctx, m.reply)
}

func decl(name, desc string) ai.ToolDecl {
	return ai.ToolDecl{Name: name, Description: desc, Schema: json.RawMessage(`{"type":"object"}`)}
}

func TestPrefixChanges(t *testing.T) {
	rec := &analyzer.Recorder{}
	m := rec.Wrap("x", &Model{Responses: []Response{Reply("1"), Reply("2"), Reply("3"), Reply("4")}, ByCall: true})
	sys, u1, u2, u3 := ai.SystemText("s"), ai.UserText("a"), ai.UserText("b"), ai.UserText("c")
	call := func(tools []ai.ToolDecl, msgs ...ai.Message) analyzer.Prefix {
		drain(m.Stream(t.Context(), ai.ChatRequest{Messages: msgs, Tools: tools}))
		r := rec.Records()
		return r[len(r)-1].Analysis.Prefix
	}
	tools := []ai.ToolDecl{decl("a", "A"), decl("b", "B")}
	call(tools, sys, u1)

	p := call(tools, sys, u2, u3) // the second message changed
	if p.Status != analyzer.StatusRewritten || p.Kept != 1 || p.Dropped != 1 || p.Added != 2 {
		t.Fatalf("rewritten = %+v", p)
	}
	p = call([]ai.ToolDecl{decl("b", "B2"), decl("c", "C")}, sys, u2, u3, u1)
	if p.Status != analyzer.StatusToolsChanged || p.Kept != 3 || p.KeptTokens != 0 ||
		!slices.Equal(p.ToolsAdded, []string{"c"}) || !slices.Equal(p.ToolsRemoved, []string{"a"}) ||
		!slices.Equal(p.ToolsModified, []string{"b"}) || p.ToolsMoved {
		t.Fatalf("tools changed = %+v", p)
	}
	p = call([]ai.ToolDecl{decl("c", "C"), decl("b", "B2")}, sys, u2, u3, u1)
	if p.Status != analyzer.StatusToolsChanged || !p.ToolsMoved || len(p.ToolsAdded)+len(p.ToolsRemoved)+len(p.ToolsModified) != 0 {
		t.Fatalf("tools moved = %+v", p)
	}
}

// slowModel takes d to answer.
type slowModel struct {
	ai.ChatModel
	d time.Duration
}

func (m slowModel) Stream(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		time.Sleep(m.d)
		for c, err := range m.ChatModel.Stream(ctx, req) {
			if !yield(c, err) {
				return
			}
		}
	}
}

// TestCacheKeyAndGap checks that a record keeps the request's cache key and
// the time since the previous call of its label ended, also across a
// reloaded log without these fields.
func TestCacheKeyAndGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now().Add(-time.Hour)
		oldLog := fmt.Sprintf(`{"record":{"seq":1,"label":"x","start":%q,"durationMs":1000,"analysis":{"prefix":{"status":"first"}}}}`+"\n",
			start.Format(time.RFC3339Nano))
		rec := &analyzer.Recorder{}
		if err := rec.Load(strings.NewReader(oldLog)); err != nil {
			t.Fatal(err)
		}
		m := rec.Wrap("x", slowModel{ChatModel: &Model{Responses: []Response{Reply("1"), Reply("2")}, ByCall: true}, d: time.Second})
		call := func(key string) analyzer.Record {
			drain(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("a")}, CacheKey: key}))
			r := rec.Records()
			return r[len(r)-1]
		}
		first := call("")
		time.Sleep(3 * time.Minute)
		second := call("session-1")

		loaded := rec.Records()[0]
		if loaded.CacheKey != "" || loaded.Analysis.Prefix.GapMS != 0 || loaded.Analysis.Cache != (analyzer.CachePrediction{}) {
			t.Fatalf("loaded = %+v", loaded)
		}
		if first.CacheKey != "" || first.Analysis.Prefix.GapMS != (time.Hour-time.Second).Milliseconds() {
			t.Fatalf("first after the loaded one = %+v", first)
		}
		if second.CacheKey != "session-1" || second.Analysis.Prefix.GapMS != (3*time.Minute).Milliseconds() {
			t.Fatalf("second = %+v", second)
		}

		// The first call of a label has no gap, whatever other labels did.
		drain(rec.Wrap("y", Script(Reply("ok"))).Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("a")}}))
		if p := rec.Records()[3].Analysis.Prefix; p.Status != analyzer.StatusFirst || p.GapMS != 0 {
			t.Fatalf("first of another label = %+v", p)
		}
	})
}

// TestCachePrediction checks that a call is matched with the kept call
// sharing its longest prefix, of any scope, with the same model and cache
// key, ended within the cache lifetime, and that the verdict compares it
// with the reported cache read.
func TestCachePrediction(t *testing.T) {
	sys, ok := ai.SystemText(strings.Repeat("rules ", 100)), ai.AssistantText("ok")
	a1, a2, a3 := ai.UserText("a1"), ai.UserText("a2"), ai.UserText("a3")
	tools := []ai.ToolDecl{decl("a", "A")}
	type request struct {
		scope, model, key string
		tools             []ai.ToolDecl
		msgs              []ai.Message
	}
	read := func(n int) *ai.Usage { return &ai.Usage{Input: 10, CacheRead: n} }
	call := func(t *testing.T, rec *analyzer.Recorder, req request, usage *ai.Usage, err error) analyzer.CachePrediction {
		t.Helper()
		m := Script(func(ai.ChatRequest) (ai.Message, error) {
			reply := ai.AssistantText("ok")
			reply.Usage = usage
			return reply, err
		})
		m.ByCall = true // answer requests that hold earlier replies
		stream := analyzer.Analyzer{Recorder: rec, Scope: req.scope}.Middleware()(m.Stream)
		drain(stream(t.Context(), ai.ChatRequest{Model: req.model, CacheKey: req.key, Tools: req.tools, Messages: req.msgs}))
		r := rec.Records()
		return r[len(r)-1].Analysis.Cache
	}
	prefixTokens := func(tools []ai.ToolDecl, msgs ...ai.Message) int {
		n := 0
		if len(tools) > 0 {
			n = ai.EstimateTokens(ai.ChatRequest{Tools: tools})
		}
		for _, m := range msgs {
			n += ai.EstimateMessageTokens(m)
		}
		return n
	}

	t.Run("sources", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rec := &analyzer.Recorder{}
			steps := []struct {
				name     string
				wait     time.Duration // before the call
				req      request
				usage    *ai.Usage
				err      error
				expected analyzer.CachePrediction
			}{
				{
					name:     "first call",
					req:      request{scope: "a", model: "m1", key: "k", tools: tools, msgs: []ai.Message{sys, a1}},
					usage:    read(0),
					expected: analyzer.CachePrediction{Verdict: analyzer.CacheNoPrefix},
				},
				{
					name:  "hit across scopes",
					req:   request{scope: "b", model: "m1", key: "k", tools: tools, msgs: []ai.Message{sys, ai.UserText("b1")}},
					usage: read(500),
					expected: analyzer.CachePrediction{
						Source: 1, CrossScope: true, PrefixTokens: prefixTokens(tools, sys), Verdict: analyzer.CacheHit,
					},
				},
				{
					name:     "another cache key",
					req:      request{scope: "a", model: "m1", key: "k2", tools: tools, msgs: []ai.Message{sys, a1}},
					usage:    read(0),
					expected: analyzer.CachePrediction{Verdict: analyzer.CacheNoPrefix},
				},
				{
					name:     "another model",
					req:      request{scope: "a", model: "m2", key: "k", tools: tools, msgs: []ai.Message{sys, a1}},
					usage:    read(0),
					expected: analyzer.CachePrediction{Verdict: analyzer.CacheNoPrefix},
				},
				{
					name:     "other tool declarations",
					req:      request{scope: "a", model: "m1", key: "k", tools: []ai.ToolDecl{decl("a", "A2")}, msgs: []ai.Message{sys, a1}},
					usage:    read(0),
					expected: analyzer.CachePrediction{Verdict: analyzer.CacheNoPrefix},
				},
				{
					name:  "longest prefix missed",
					req:   request{scope: "a", model: "m1", key: "k", tools: tools, msgs: []ai.Message{sys, a1, ok, a2}},
					usage: read(0),
					expected: analyzer.CachePrediction{
						Source: 1, PrefixTokens: prefixTokens(tools, sys, a1), Verdict: analyzer.CacheMissed,
					},
				},
				{
					name: "without usage",
					req:  request{scope: "a", model: "m1", key: "k", tools: tools, msgs: []ai.Message{sys, a1, ok, a2, ok, a3}},
					expected: analyzer.CachePrediction{
						Source: 6, PrefixTokens: prefixTokens(tools, sys, a1, ok, a2), Verdict: analyzer.CacheUnknown,
					},
				},
				{
					name:     "expired",
					wait:     analyzer.DefaultCacheTTL + time.Second,
					req:      request{scope: "a", model: "m1", key: "k", tools: tools, msgs: []ai.Message{sys, a1, ok, a2, ok, a3}},
					usage:    read(0),
					expected: analyzer.CachePrediction{Verdict: analyzer.CacheNoPrefix},
				},
				{
					name:     "failed",
					req:      request{scope: "c", model: "m1", key: "k", msgs: []ai.Message{ai.UserText("c1")}},
					err:      errors.New("boom"),
					expected: analyzer.CachePrediction{Verdict: analyzer.CacheUnknown},
				},
				{
					name:     "hit after a failed call",
					req:      request{scope: "c", model: "m1", key: "k", msgs: []ai.Message{ai.UserText("c1")}},
					usage:    read(100),
					expected: analyzer.CachePrediction{Verdict: analyzer.CacheUnpredicted},
				},
				{
					name:  "at the end of the cache lifetime",
					wait:  analyzer.DefaultCacheTTL,
					req:   request{scope: "c", model: "m1", key: "k", msgs: []ai.Message{ai.UserText("c1"), ok, ai.UserText("c2")}},
					usage: read(100),
					expected: analyzer.CachePrediction{
						Source: 10, PrefixTokens: prefixTokens(nil, ai.UserText("c1")), Verdict: analyzer.CacheHit,
					},
				},
			}
			for i, step := range steps {
				time.Sleep(step.wait)
				if got := call(t, rec, step.req, step.usage, step.err); got != step.expected {
					t.Errorf("call %d (%s) = %+v, want %+v", i+1, step.name, got, step.expected)
				}
			}
		})
	})

	t.Run("cache ttl", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rec := &analyzer.Recorder{CacheTTL: time.Minute}
			req := request{scope: "a", model: "m1", msgs: []ai.Message{a1}}
			call(t, rec, req, read(0), nil)
			time.Sleep(2 * time.Minute)
			if got := call(t, rec, req, read(0), nil); got.Source != 0 || got.Verdict != analyzer.CacheNoPrefix {
				t.Fatalf("after the cache ttl = %+v", got)
			}
		})
	})

	t.Run("evicted", func(t *testing.T) {
		rec := &analyzer.Recorder{Max: 1}
		call(t, rec, request{msgs: []ai.Message{a1}}, read(0), nil)
		call(t, rec, request{msgs: []ai.Message{a2}}, read(0), nil)
		if got := call(t, rec, request{msgs: []ai.Message{a1}}, read(0), nil); got.Source != 0 {
			t.Fatalf("source = %d, an evicted record", got.Source)
		}
	})
}

func TestErrorsAndAborts(t *testing.T) {
	rec := &analyzer.Recorder{}
	boom := errors.New("boom")
	drain(rec.Wrap("x", Script(Fail(boom))).Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("a")}}))
	for _, err := range rec.Wrap("x", Script(Reply("a long answer"))).Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("a")}}) {
		if err != nil {
			t.Fatal(err)
		}
		break // stop reading early
	}
	r := rec.Records()
	if len(r) != 2 || r[0].Error != "boom" || r[0].Aborted || r[0].Response != "" {
		t.Fatalf("failed call = %+v", r[0])
	}
	if !r[1].Aborted || r[1].Error != "" {
		t.Fatalf("stopped call = %+v", r[1])
	}
}

func TestEviction(t *testing.T) {
	rec := &analyzer.Recorder{Max: 2}
	m := rec.Wrap("x", &Model{Responses: []Response{Reply("1"), Reply("2"), Reply("3")}, ByCall: true})
	shared := ai.UserText("shared")
	var onlyFirst string
	for i, text := range []string{"a", "b", "c"} {
		drain(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{shared, ai.UserText(text)}}))
		if i == 0 {
			onlyFirst = rec.Records()[0].Messages[1]
		}
	}
	r := rec.Records()
	if len(r) != 2 || r[0].Seq != 2 {
		t.Fatalf("kept = %+v", r)
	}
	if _, ok := rec.Record(1); ok {
		t.Fatal("record 1 still kept")
	}
	if _, ok := rec.Message(onlyFirst); ok {
		t.Fatal("message of the evicted record still kept")
	}
	for _, h := range r[0].Messages {
		if _, ok := rec.Message(h); !ok {
			t.Fatalf("message %s of a kept record evicted", h)
		}
	}
	if d, _ := rec.Detail(2); d.Messages[1].Parts[0].Text != "b" {
		t.Fatalf("detail = %+v", d)
	}
}

// TestLoadAfterTornLine checks the log stays loadable when a run appends
// to a log whose last line a crash cut off.
func TestLoadAfterTornLine(t *testing.T) {
	call := func(rec *analyzer.Recorder, text string) {
		req := ai.ChatRequest{Messages: []ai.Message{ai.UserText(text)}}
		drain(rec.Wrap(analyzer.DefaultLabel, Script(Reply("ok"))).Stream(t.Context(), req))
	}
	var log bytes.Buffer
	call(&analyzer.Recorder{Log: &log}, "one")
	log.WriteString(`{"record":{"seq":`) // cut off by a crash

	rec := &analyzer.Recorder{}
	if err := rec.Load(bytes.NewReader(log.Bytes())); err != nil {
		t.Fatal(err)
	}
	rec.Log = &log
	call(rec, "two")

	again := &analyzer.Recorder{}
	if err := again.Load(bytes.NewReader(log.Bytes())); err != nil {
		t.Fatal(err)
	}
	records := again.Records()
	if len(records) != 2 {
		t.Fatalf("records = %d, want 2", len(records))
	}
	// The values written with the second record are not lost to the cut line.
	if d, ok := again.Detail(records[1].Seq); !ok || slices.Contains(d.Messages, nil) || d.Response == nil {
		t.Fatalf("second detail = %+v", d)
	}
	// A malformed line, not a cut one, is still an error.
	bad := append(bytes.Clone(log.Bytes()), "{\"rec{\"a\":1}\n{}\n"...)
	if err := (&analyzer.Recorder{}).Load(bytes.NewReader(bad)); err == nil {
		t.Fatal("malformed line loaded")
	}
}

// TestLoadLogWithoutScope checks that the records of a log written before
// scopes load with an empty scope, so the next call without a scope is
// compared with them and a call of a scope is not.
func TestLoadLogWithoutScope(t *testing.T) {
	oldLog := `{"record":{"seq":1,"label":"agent","start":"2025-01-01T00:00:00Z","durationMs":10,"analysis":{"prefix":{"status":"first"}}}}` + "\n"
	rec := &analyzer.Recorder{}
	if err := rec.Load(strings.NewReader(oldLog)); err != nil {
		t.Fatal(err)
	}
	if loaded := rec.Records()[0]; loaded.Scope != "" {
		t.Fatalf("loaded scope = %q", loaded.Scope)
	}
	call := func(scope string) analyzer.Prefix {
		model := analyzer.Analyzer{Recorder: rec, Scope: scope}.Middleware()(Script(Reply("ok")).Stream)
		drain(model(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("a")}}))
		r := rec.Records()
		return r[len(r)-1].Analysis.Prefix
	}
	if p := call("conv-1"); p.Status != analyzer.StatusFirst {
		t.Fatalf("call of a scope = %+v, want first", p)
	}
	if p := call(""); p.Status != analyzer.StatusAppend || p.Previous != 1 {
		t.Fatalf("call without a scope = %+v, want compared with the loaded record", p)
	}
}

// TestRecorder_OpenLog checks that a log opened by OpenLog survives runs:
// each run loads the calls of the earlier ones and appends its own.
func TestRecorder_OpenLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "analyzer.jsonl")
	run := func() *analyzer.Recorder {
		t.Helper()
		rec := &analyzer.Recorder{}
		closeLog, err := rec.OpenLog(path)
		if err != nil {
			t.Fatal(err)
		}
		recordCall(t.Context(), rec)
		if err := closeLog(); err != nil {
			t.Fatal(err)
		}
		return rec
	}

	run()
	if info, err := os.Stat(path); err != nil {
		t.Fatal(err)
	} else if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
	}
	records := run().Records()
	if len(records) != 2 || records[1].Seq != 2 {
		t.Fatalf("records = %+v, want the earlier run's and a new one", records)
	}
	if p := records[1].Analysis.Prefix; p.Previous != 1 {
		t.Fatalf("prefix = %+v, want compared with the earlier run's call", p)
	}
	log, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	again := &analyzer.Recorder{}
	if err := again.Load(bytes.NewReader(log)); err != nil {
		t.Fatal(err)
	}
	if n := len(again.Records()); n != 2 {
		t.Fatalf("log holds %d records, want 2", n)
	}
}

func TestRecorder_OpenLog_Errors(t *testing.T) {
	t.Run("malformed log", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "analyzer.jsonl")
		if err := os.WriteFile(path, []byte("{\"rec{\"a\":1}\n{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := (&analyzer.Recorder{}).OpenLog(path); err == nil {
			t.Fatal("malformed log opened")
		}
	})
	t.Run("missing directory", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing", "analyzer.jsonl")
		if _, err := (&analyzer.Recorder{}).OpenLog(path); err == nil {
			t.Fatal("log opened in a missing directory")
		}
	})
	t.Run("write error reported on close", func(t *testing.T) {
		rec := &analyzer.Recorder{}
		closeLog, err := rec.OpenLog(filepath.Join(t.TempDir(), "analyzer.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		if err := closeLog(); err != nil {
			t.Fatal(err)
		}
		// Writing to the closed file fails.
		recordCall(t.Context(), rec)
		if err := closeLog(); err == nil || !strings.Contains(err.Error(), "write log") {
			t.Fatalf("close = %v, want the write error", err)
		}
	})
}

// TestHashes pins the hashes to those of the logs written before: the first
// 8 bytes of the SHA-256 of what json.Marshal writes (or of %#v when that
// fails), without who answered a message.
func TestHashes(t *testing.T) {
	want := func(b []byte) string {
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:8])
	}
	marshal := func(v any) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	answer := ai.AssistantText("<b>done</b> & more")
	answer.Provider, answer.Model, answer.Usage = "p", "m", &ai.Usage{Input: 3}
	badCall := ai.ToolCall{ID: "c1", Name: "echo", Args: json.RawMessage(`{`)}
	badArgs := ai.Message{Role: ai.RoleAssistant, Content: []ai.Part{{Type: ai.PartToolCall, ToolCall: &badCall}}}
	msgs := []ai.Message{ai.SystemText("s"), ai.UserText("a <&> b"), answer, badArgs}
	tools := []ai.ToolDecl{decl("echo", "Echo <it>.")}

	rec := &analyzer.Recorder{}
	drain(rec.Wrap("x", replyModel{reply: ai.AssistantText("ok")}).Stream(t.Context(), ai.ChatRequest{Messages: msgs, Tools: tools}))
	r := rec.Records()[0]

	sent := answer
	sent.Provider, sent.Model, sent.StopReason, sent.Usage = "", "", "", nil
	wantMessages := []string{
		want(marshal(msgs[0])),
		want(marshal(msgs[1])),
		want(marshal(sent)),
		want(fmt.Appendf(nil, "%#v", badArgs)),
	}
	if !slices.Equal(r.Messages, wantMessages) {
		t.Fatalf("message hashes = %v, want %v", r.Messages, wantMessages)
	}
	if wantTools := []string{want(marshal(tools[0]))}; !slices.Equal(r.Tools, wantTools) {
		t.Fatalf("tool hashes = %v, want %v", r.Tools, wantTools)
	}
}

func recordCall(ctx context.Context, rec *analyzer.Recorder) {
	model := analyzer.Analyzer{Recorder: rec}.Middleware()(Script(Reply("ok")).Stream)
	drain(model(ctx, ai.ChatRequest{Messages: []ai.Message{ai.UserText("a")}}))
}
