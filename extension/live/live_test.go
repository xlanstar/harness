package live_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/live"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

// clock is a fake timer source: timers run only when fire is called.
type clock struct{ timers []*timer }

type timer struct {
	f         func()
	isStopped bool
}

func (c *clock) after(_ time.Duration, f func()) func() bool {
	t := &timer{f: f}
	c.timers = append(c.timers, t)
	return func() bool {
		wasRunning := !t.isStopped
		t.isStopped = true
		return wasRunning
	}
}

// fire runs the running timers, as when their window ends.
func (c *clock) fire() {
	for _, t := range c.timers {
		if !t.isStopped {
			t.isStopped = true
			t.f()
		}
	}
}

func (c *clock) running() int {
	var n int
	for _, t := range c.timers {
		if !t.isStopped {
			n++
		}
	}
	return n
}

// recorder collects what is published; it drops everything when shouldReject
// is set.
type recorder struct {
	mu           sync.Mutex
	got          []agent.Event
	shouldReject bool
}

func (r *recorder) publish(ev agent.Event) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.shouldReject {
		return false
	}
	r.got = append(r.got, ev)
	return true
}

func (r *recorder) events() []agent.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.got)
}

// observe returns the observer of b with a fake clock.
func observe(b *live.Bridge) (func(agent.Event), *clock) {
	c := &clock{}
	obs := live.Observer(b, c.after)
	return func(ev agent.Event) { obs(context.Background(), ev) }, c
}

func text(iteration int, s string) agent.Event {
	return agent.Event{Kind: agent.EventTextDelta, Iteration: iteration, Text: s}
}

func thinking(iteration int, s string) agent.Event {
	return agent.Event{Kind: agent.EventTextDelta, Iteration: iteration, Text: s, Thinking: true}
}

func update(callID, s string) agent.Event {
	r := agent.TextResult(s)
	return agent.Event{Kind: agent.EventToolUpdate, CallID: callID, Result: &r}
}

// show renders events compactly: kind, call or text.
func show(evs []agent.Event) string {
	var out []string
	for _, ev := range evs {
		switch ev.Kind {
		case agent.EventTextDelta:
			var mark string
			if ev.Thinking {
				mark = "~"
			}
			out = append(out, fmt.Sprintf("%d%s%q", ev.Iteration, mark, ev.Text))
		case agent.EventToolUpdate:
			out = append(out, ev.CallID+"="+ev.Result.Text())
		default:
			out = append(out, string(ev.Kind)+":"+ev.CallID)
		}
	}
	return strings.Join(out, " ")
}

func wantShown(t *testing.T, r *recorder, want string) {
	t.Helper()
	if got := show(r.events()); got != want {
		t.Fatalf("published %s\nwant      %s", got, want)
	}
}

func TestTextJoinedUntilWindowEnds(t *testing.T) {
	r := &recorder{}
	emit, c := observe(&live.Bridge{Publish: r.publish})
	for _, s := range []string{"a", "b", "c"} {
		emit(text(1, s))
	}
	wantShown(t, r, "")
	if c.running() != 1 {
		t.Fatalf("%d timers running, want 1", c.running())
	}
	c.fire()
	wantShown(t, r, `1"abc"`)
	emit(text(1, "d")) // a new window
	c.fire()
	wantShown(t, r, `1"abc" 1"d"`)
}

func TestTextMaxBytes(t *testing.T) {
	r := &recorder{}
	emit, c := observe(&live.Bridge{Publish: r.publish, MaxBytes: 4})
	emit(text(1, "ab"))
	emit(text(1, "cd"))
	emit(text(1, "e"))
	wantShown(t, r, `1"abcd"`)
	c.fire()
	wantShown(t, r, `1"abcd" 1"e"`)
}

func TestTextStreamsKeptApart(t *testing.T) {
	r := &recorder{}
	emit, c := observe(&live.Bridge{Publish: r.publish})
	for _, ev := range []agent.Event{
		thinking(1, "x"), thinking(1, "y"), text(1, "a"), text(1, "b"), thinking(1, "z"), text(2, "c"),
	} {
		emit(ev)
	}
	c.fire()
	wantShown(t, r, `1~"xy" 1"ab" 1~"z" 2"c"`)
}

func TestTextPartsKeptApart(t *testing.T) {
	r := &recorder{}
	emit, c := observe(&live.Bridge{Publish: r.publish})
	first, second := thinking(1, "x"), thinking(1, "y")
	second.Part = 1
	redacted := thinking(1, "opaque")
	redacted.Part, redacted.Redacted = 1, true
	for _, ev := range []agent.Event{first, first, second, redacted} {
		emit(ev)
	}
	c.fire()
	wantShown(t, r, `1~"xx" 1~"y" 1~"opaque"`)
}

func TestLatestToolUpdateKept(t *testing.T) {
	r := &recorder{}
	emit, c := observe(&live.Bridge{Publish: r.publish})
	for _, ev := range []agent.Event{update("a", "1"), update("b", "1"), update("a", "2"), update("a", "3")} {
		emit(ev)
	}
	c.fire()
	wantShown(t, r, "b=1 a=3")
}

func TestToolUpdateEndsJoinedText(t *testing.T) {
	r := &recorder{}
	emit, c := observe(&live.Bridge{Publish: r.publish})
	for _, ev := range []agent.Event{text(1, "a"), text(1, "b"), update("a", "1"), text(1, "c"), text(1, "d")} {
		emit(ev)
	}
	c.fire()
	wantShown(t, r, `1"ab" a=1 1"cd"`)
}

func TestOtherEventsPublishDeltasFirst(t *testing.T) {
	r := &recorder{}
	emit, c := observe(&live.Bridge{Publish: r.publish})
	emit(update("a", "1"))
	emit(text(1, "x"))
	emit(agent.Event{Kind: agent.EventToolDone, CallID: "a"})
	emit(agent.Event{Kind: agent.EventStepAppended})
	wantShown(t, r, `a=1 1"x" tool_done:a step_appended:`)
	if c.running() != 0 {
		t.Fatalf("%d timers running after the flush", c.running())
	}
}

func TestStaleTimerDoesNothing(t *testing.T) {
	r := &recorder{}
	emit, c := observe(&live.Bridge{Publish: r.publish})
	emit(text(1, "a"))
	emit(agent.Event{Kind: agent.EventStepAppended})
	emit(text(1, "b"))
	// The first timer fired just as the flush stopped it, and gets the
	// lock only now: it must not publish the deltas of the next window.
	c.timers[0].f()
	wantShown(t, r, `1"a" step_appended:`)
	c.fire()
	wantShown(t, r, `1"a" step_appended: 1"b"`)
}

func TestRunEndFlushes(t *testing.T) {
	for _, reason := range []string{agent.ReasonStop, session.ReasonSuspended} {
		t.Run(reason, func(t *testing.T) {
			r := &recorder{}
			emit, c := observe(&live.Bridge{Publish: r.publish})
			emit(text(1, "a"))
			emit(update("a", "1"))
			emit(agent.Event{Kind: agent.EventDone, Reason: reason})
			want := `1"a" a=1 done:`
			wantShown(t, r, want)
			if c.running() != 0 {
				t.Fatalf("%d timers running after done", c.running())
			}
			for _, tm := range c.timers {
				tm.f() // a timer that fired as the run ended
			}
			wantShown(t, r, want)
		})
	}
}

func TestFilter(t *testing.T) {
	r := &recorder{}
	deltas := func(ev agent.Event) bool { return ev.Kind == agent.EventTextDelta }
	emit, c := observe(&live.Bridge{Publish: r.publish, Filter: deltas})
	emit(text(1, "a"))
	emit(agent.Event{Kind: agent.EventStepAppended})
	emit(text(1, "b"))
	wantShown(t, r, "")
	emit(agent.Event{Kind: agent.EventDone}) // filtered out, but still ends the run
	wantShown(t, r, `1"ab"`)
	if c.running() != 0 {
		t.Fatalf("%d timers running after Done", c.running())
	}
}

func TestBridgeDropped(t *testing.T) {
	r := &recorder{shouldReject: true}
	b := &live.Bridge{Publish: r.publish}
	emit, c := observe(b)
	emit(text(1, "a"))
	emit(text(1, "b"))
	c.fire()
	emit(agent.Event{Kind: agent.EventDone})
	if b.Dropped() != 2 {
		t.Fatalf("Dropped = %d, want 2 (one coalesced delta, Done)", b.Dropped())
	}
}

func TestChan(t *testing.T) {
	ch := make(chan agent.Event, 1)
	b := &live.Bridge{Publish: live.Chan(ch)}
	emit, _ := observe(b)
	emit(agent.Event{Kind: agent.EventRunStart})
	emit(agent.Event{Kind: agent.EventDone})
	if ev := <-ch; ev.Kind != agent.EventRunStart || b.Dropped() != 1 {
		t.Fatalf("got %v, Dropped = %d", ev.Kind, b.Dropped())
	}
}

func TestBridgePublishRequired(t *testing.T) {
	if _, err := session.Open(t.Context(), memstore.New(), "", &live.Bridge{}); err == nil {
		t.Fatal("Open succeeded without Publish")
	}
}

// progress is a read-only tool reporting n snapshots of its progress.
func progress(n int) Tool {
	return Tool{
		ToolSpec: agent.ToolSpec{
			Name:        "work",
			Schema:      json.RawMessage(`{"type":"object"}`),
			Annotations: agent.Annotations{ReadOnly: true},
		},
		Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
			for i := range n {
				agent.Progress(ctx, agent.TextResult(strconv.Itoa(i)))
			}
			return agent.TextResult("done")
		},
	}
}

// TestSession runs a session with parallel tools reporting progress and
// checks the published events against those the kernel emitted.
func TestSession(t *testing.T) {
	for _, window := range []time.Duration{time.Nanosecond, time.Millisecond, 0} {
		t.Run(fmt.Sprint(window), func(t *testing.T) {
			r := &recorder{}
			b := &live.Bridge{Publish: r.publish, Window: window}
			answer := ai.Message{Role: ai.RoleAssistant, Content: []ai.Part{
				{Type: ai.PartThinking, Text: "let me think about it"},
				ai.TextPart("all done, " + strings.Repeat("x", 100)),
			}}
			m := Script(
				Calls("working", Call("c1", "work", `{}`), Call("c2", "work", `{}`), Call("c3", "work", `{}`)),
				func(ai.ChatRequest) (ai.Message, error) { return answer, nil },
			)
			setup := func(bd *session.Builder) error {
				bd.AddModel("m", m)
				bd.AddTool(progress(200))
				return nil
			}
			sess, err := session.Open(t.Context(), memstore.New(), "", b, extFunc(setup))
			if err != nil {
				t.Fatal(err)
			}
			if err := sess.Do(t.Context(), session.Send{ID: "go", Msg: ai.UserText("go")}); err != nil {
				t.Fatal(err)
			}
			emitted, err := Drain(t.Context(), sess)
			if err != nil {
				t.Fatal(err)
			}
			published := r.events()
			wantCoalesced(t, emitted, published)
			if window == 0 && len(published) >= len(emitted) {
				t.Errorf("nothing coalesced: %d events", len(published))
			}
			if window == time.Nanosecond {
				time.Sleep(5 * time.Millisecond) // a late timer would publish now
			}
			if got := r.events(); got[len(got)-1].Kind != agent.EventDone {
				t.Fatalf("published after Done: %s", show(got))
			}
		})
	}
}

type extFunc func(b *session.Builder) error

func (f extFunc) Install(b *session.Builder) error { return f(b) }

// wantCoalesced checks that published is emitted coalesced: the same
// events other than deltas, in order, and between two of them the same
// text and the same latest update of each call.
func wantCoalesced(t *testing.T, emitted, published []agent.Event) {
	t.Helper()
	emittedOthers, emittedDeltas := split(emitted)
	publishedOthers, publishedDeltas := split(published)
	if !reflect.DeepEqual(emittedOthers, publishedOthers) {
		t.Fatalf("published %s\nemitted   %s", show(publishedOthers), show(emittedOthers))
	}
	for i := range emittedDeltas {
		want, got := summary(emittedDeltas[i]), summary(publishedDeltas[i])
		if want != got {
			t.Errorf("deltas before %s: published %s, emitted %s", show(emittedOthers[i:i+1]), got, want)
		}
	}
}

// split returns the events that are not deltas, and the deltas before each
// of them.
func split(evs []agent.Event) (others []agent.Event, deltas [][]agent.Event) {
	var run []agent.Event
	for _, ev := range evs {
		if ev.Kind == agent.EventTextDelta || ev.Kind == agent.EventToolUpdate {
			run = append(run, ev)
			continue
		}
		others = append(others, ev)
		deltas = append(deltas, run)
		run = nil
	}
	return others, deltas
}

// summary is what deltas show: the text of each stream and the latest
// update of each call.
func summary(deltas []agent.Event) string {
	texts := map[string]string{}
	latest := map[string]string{}
	for _, ev := range deltas {
		if ev.Kind == agent.EventTextDelta {
			texts[fmt.Sprint(ev.Iteration, ev.Thinking)] += ev.Text
		} else {
			latest[ev.CallID] = ev.Result.Text()
		}
	}
	return fmt.Sprint(texts, latest)
}
