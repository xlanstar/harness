package live_test

import (
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/live"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
)

// numbered returns an event that tells its position by Iteration.
func numbered(i int) agent.Event {
	return agent.Event{Kind: agent.EventIterationStart, Iteration: i}
}

// received drains a closed or closing channel.
func received(ch <-chan agent.Event) []agent.Event {
	var got []agent.Event
	for ev := range ch {
		got = append(got, ev)
	}
	return got
}

var final = agent.Event{Kind: agent.EventDone, Reason: agent.ReasonStop}

func TestHubPublishFansOutInOrder(t *testing.T) {
	hub := live.NewHub(0)
	_, a, _ := hub.Subscribe()
	_, b, _ := hub.Subscribe()
	for i := range 10 {
		if !hub.Publish(numbered(i)) {
			t.Fatalf("Publish(%d) = false with room in every buffer", i)
		}
	}
	hub.Close(final)
	for name, ch := range map[string]<-chan agent.Event{"a": a, "b": b} {
		got := received(ch)
		if len(got) != 11 {
			t.Fatalf("%s received %d events, want 10 and final", name, len(got))
		}
		for i, ev := range got[:10] {
			if ev.Iteration != i {
				t.Fatalf("%s: event %d is %d", name, i, ev.Iteration)
			}
		}
		if got[10].Kind != agent.EventDone {
			t.Fatalf("%s: last event %s, want final", name, got[10].Kind)
		}
	}
}

func TestHubPublishWithoutSubscribers(t *testing.T) {
	hub := live.NewHub(0)
	if !hub.Publish(text(1, "a")) {
		t.Fatal("Publish = false with nobody subscribed")
	}
	if hub.Dropped() != 0 {
		t.Fatalf("Dropped = %d", hub.Dropped())
	}
}

func TestHubSubscribeSnapshot(t *testing.T) {
	hub := live.NewHub(0)
	hub.Publish(text(1, "old"))
	hub.Publish(agent.Event{Kind: agent.EventStepAppended})
	hub.Publish(thinking(2, "hmm"))
	hub.Publish(text(2, "Hel"))
	hub.Publish(update("c1", "50%"))
	hub.Publish(text(2, "lo"))

	snapshot, events, _ := hub.Subscribe()
	if snapshot != "Hello" {
		t.Fatalf("snapshot %q, want the text since EventStepAppended without thinking", snapshot)
	}
	hub.Publish(text(2, "!"))
	hub.Publish(agent.Event{Kind: agent.EventStepAppended})
	hub.Close(final)
	if got, want := show(received(events)), `2"!" step_appended: done:`; got != want {
		t.Fatalf("received %s, want %s", got, want)
	}

	snapshot, _, _ = hub.Subscribe()
	if snapshot != "" {
		t.Fatalf("snapshot after EventStepAppended %q, want empty", snapshot)
	}
}

func TestHubSubscribeSnapshotReasoningAndTools(t *testing.T) {
	hub := live.NewHub(0)
	redacted := thinking(1, "opaque")
	redacted.Redacted = true
	second := thinking(1, "more")
	second.Part = 2
	reply := text(1, "Hi")
	reply.Part = 1
	for _, ev := range []agent.Event{
		redacted, thinking(1, "x"), thinking(1, "y"), reply, second, text(1, "!"),
		update("c1", "10%"), update("c2", "1/3"), update("c1", "50%"),
		update("c3", "started"),
		{Kind: agent.EventToolDone, CallID: "c3"},
	} {
		hub.Publish(ev)
	}
	snapshot, _, _ := hub.SubscribeSnapshot()
	// "!" has Part 0, like the first thinking delta, but is not thinking.
	if got, want := show(snapshot.Deltas), `1~"opaque" 1~"xy" 1"Hi" 1~"more" 1"!"`; got != want {
		t.Fatalf("Deltas = %s, want %s", got, want)
	}
	if !snapshot.Deltas[0].Redacted || snapshot.Deltas[1].Redacted || snapshot.Deltas[3].Part != 2 {
		t.Fatalf("Deltas lost their part or Redacted flag: %+v", snapshot.Deltas)
	}
	if got, want := show(snapshot.Tools), `c1=50% c2=1/3`; got != want {
		t.Fatalf("Tools = %s, want %s", got, want)
	}
	if got := snapshot.Text(); got != "Hi!" {
		t.Fatalf("Text() = %q, want the text without thinking", got)
	}
	hub.Publish(agent.Event{Kind: agent.EventStepAppended})
	snapshot, _, _ = hub.SubscribeSnapshot()
	if len(snapshot.Deltas) != 0 || len(snapshot.Tools) != 2 {
		t.Fatalf("after EventStepAppended = %+v, want no deltas and the running tools", snapshot)
	}
	hub.Publish(agent.Event{Kind: agent.EventDone})
	if snapshot, _, _ = hub.SubscribeSnapshot(); len(snapshot.Tools) != 0 {
		t.Fatalf("Tools after Done = %s, want none", show(snapshot.Tools))
	}
}

func TestHubFinal(t *testing.T) {
	hub := live.NewHub(0)
	if _, ok := hub.Final(); ok {
		t.Fatal("Final before Close reports true")
	}
	select {
	case <-hub.Done():
		t.Fatal("Done closed before Close")
	default:
	}
	appErr := errors.New("app: quota exceeded")
	hub.Close(agent.Event{Kind: agent.EventDone, Reason: session.ReasonError, Err: appErr})
	<-hub.Done()
	got, ok := hub.Final()
	if !ok || got.Reason != session.ReasonError || !errors.Is(got.Err, appErr) {
		t.Fatalf("Final = %+v, %v; want the event Close got", got, ok)
	}
}

// TestHubSubscribeAtomic subscribes while text streams: the snapshot and
// the deltas on the channel together are the whole text, each delta once.
func TestHubSubscribeAtomic(t *testing.T) {
	const n = 2000
	var whole strings.Builder
	for i := range n {
		whole.WriteString(strconv.Itoa(i) + ",")
	}
	hub := live.NewHub(n + 1)
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range n {
			hub.Publish(text(1, strconv.Itoa(i)+","))
		}
		hub.Close(final)
	})
	var mu sync.Mutex
	var joined []string
	for range 8 {
		wg.Go(func() {
			snapshot, events, _ := hub.Subscribe()
			var b strings.Builder
			b.WriteString(snapshot)
			for ev := range events {
				b.WriteString(ev.Text)
			}
			mu.Lock()
			joined = append(joined, b.String())
			mu.Unlock()
		})
	}
	wg.Wait()
	for _, got := range joined {
		if got != whole.String() {
			t.Fatalf("snapshot and events join to %d bytes, want the %d of the whole text", len(got), whole.Len())
		}
	}
	if hub.Dropped() != 0 {
		t.Fatalf("Dropped = %d", hub.Dropped())
	}
}

func TestHubSlowSubscriber(t *testing.T) {
	hub := live.NewHub(2)
	_, slow, _ := hub.Subscribe()
	_, fast, _ := hub.Subscribe()
	var fastGot []agent.Event
	for i := range 5 {
		taken := hub.Publish(numbered(i)) // returns although slow never reads
		if want := i < 2; taken != want {
			t.Fatalf("Publish(%d) = %v, want %v", i, taken, want)
		}
		fastGot = append(fastGot, <-fast)
	}
	if len(fastGot) != 5 {
		t.Fatalf("fast subscriber got %d events, want 5", len(fastGot))
	}
	if hub.Dropped() != 3 {
		t.Fatalf("Dropped = %d, want 3", hub.Dropped())
	}
	hub.Close(final)
	got := received(slow)
	if len(got) != 3 || got[0].Iteration != 0 || got[1].Iteration != 1 || got[2].Kind != agent.EventDone {
		t.Fatalf("slow subscriber received %s, want the first 2 and final", show(got))
	}
}

func TestHubClose(t *testing.T) {
	hub := live.NewHub(1)
	_, full, _ := hub.Subscribe()
	hub.Publish(numbered(0))
	hub.Close(final)
	hub.Close(agent.Event{Kind: agent.EventDone, Reason: session.ReasonAborted}) // does nothing
	if hub.Publish(numbered(1)) {
		t.Fatal("Publish after Close = true")
	}
	got := received(full)
	if len(got) != 2 || got[0].Iteration != 0 || got[1].Reason != final.Reason {
		t.Fatalf("received %s, want the queued event and the first final", show(got))
	}
}

func TestHubSubscribeAfterClose(t *testing.T) {
	hub := live.NewHub(0)
	hub.Publish(text(1, "partial"))
	hub.Close(final)
	snapshot, events, unsubscribe := hub.Subscribe()
	unsubscribe()
	unsubscribe()
	if snapshot != "partial" {
		t.Fatalf("snapshot %q, want the text when the hub closed", snapshot)
	}
	if got := received(events); len(got) != 1 || got[0].Reason != final.Reason {
		t.Fatalf("received %s, want final only", show(got))
	}
}

func TestHubUnsubscribe(t *testing.T) {
	hub := live.NewHub(0)
	_, events, unsubscribe := hub.Subscribe()
	hub.Publish(numbered(0))
	unsubscribe()
	unsubscribe()
	hub.Publish(numbered(1))
	hub.Close(final)
	unsubscribe()
	if got := received(events); len(got) != 1 || got[0].Iteration != 0 {
		t.Fatalf("received %s, want only the event before unsubscribe", show(got))
	}
}

// TestHubConcurrent subscribes and unsubscribes while events are published
// and the hub closes; run with -race. Each subscriber sees events in order.
func TestHubConcurrent(t *testing.T) {
	hub := live.NewHub(4)
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 1000 {
			hub.Publish(numbered(i))
		}
		hub.Close(final)
	})
	for g := range 16 {
		wg.Go(func() {
			for round := 0; ; round++ {
				_, events, unsubscribe := hub.Subscribe()
				last := -1
				for j := 0; j < g%5; j++ {
					ev, ok := <-events
					if !ok {
						break
					}
					if ev.Kind == agent.EventDone {
						unsubscribe()
						return
					}
					if ev.Iteration <= last {
						t.Errorf("event %d after %d", ev.Iteration, last)
					}
					last = ev.Iteration
				}
				wg.Go(unsubscribe) // concurrently with Publish and Close, twice
				unsubscribe()
				if round > 1000 {
					return
				}
			}
		})
	}
	wg.Wait()
}

// TestHubBridge publishes a session's events through a Bridge.
func TestHubBridge(t *testing.T) {
	hub := live.NewHub(0)
	notDone := func(ev agent.Event) bool { return ev.Kind != agent.EventDone }
	bridge := &live.Bridge{Publish: hub.Publish, Filter: notDone}
	model := func(bd *session.Builder) error {
		bd.AddModel("m", Script(Reply("hello there")))
		return nil
	}
	sess, err := session.Open(t.Context(), memstore.New(), "", bridge, extFunc(model))
	if err != nil {
		t.Fatal(err)
	}
	_, events, unsubscribe := hub.Subscribe()
	defer unsubscribe()
	if err := sess.Do(t.Context(), session.Send{ID: "1", Msg: ai.UserText("hi")}); err != nil {
		t.Fatal(err)
	}
	var last agent.Event
	for ev, err := range sess.Run(t.Context()) {
		if err != nil {
			t.Fatal(err)
		}
		last = ev
	}
	hub.Close(last)

	var reply strings.Builder
	var dones int
	for ev := range events {
		if ev.Kind == agent.EventTextDelta {
			reply.WriteString(ev.Text)
		}
		if ev.Kind == agent.EventDone {
			dones++
		}
	}
	if reply.String() != "hello there" || dones != 1 {
		t.Fatalf("reply %q with %d Done, want the reply and one Done", reply.String(), dones)
	}
}
