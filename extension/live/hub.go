package live

import (
	"slices"
	"strings"
	"sync"

	"github.com/xlanstar/harness/agent"
)

// DefaultBuffer is the per-subscriber buffer of NewHub when it is given
// zero or less.
const DefaultBuffer = 256

// Hub fans the events of a run out to the clients following it, for
// example one server-sent events stream per browser tab. Its Publish is a
// Bridge.Publish. A client that joins mid-reply gets the reply in progress
// and the progress of the running tools as a snapshot, then the events after
// it. Close ends the stream with a final event, which Final and Done also
// give to code that does not subscribe.
//
// Its methods may be called from any goroutine; none of them blocks on a
// subscriber. Create it with NewHub.
type Hub struct {
	buffer int

	done chan struct{} // closed by Close

	mu       sync.Mutex
	subs     map[*subscriber]struct{}
	reply    []*partText   // the reply in progress, for Subscribe
	tools    []agent.Event // the latest EventToolUpdate of each running call, for Subscribe
	isClosed bool
	final    agent.Event
	dropped  int64
}

// partText is the text of one part of the reply in progress. A Builder:
// replies stream in many deltas, and joining strings copies the whole text
// for every one of them.
type partText struct {
	delta agent.Event // the first delta of the part, without its text
	text  strings.Builder
}

func (p *partText) isOf(ev agent.Event) bool {
	return p.delta.Iteration == ev.Iteration && p.delta.Part == ev.Part &&
		p.delta.Thinking == ev.Thinking && p.delta.Redacted == ev.Redacted
}

// Snapshot is what a client joining mid-run has not seen and the Store does
// not have yet.
type Snapshot struct {
	// Deltas is the reply in progress: the EventTextDelta events published since
	// the last EventStepAppended, one per part (Iteration, Part, Thinking,
	// Redacted) in the order the parts started, with the part's text so
	// far. Thinking and redacted thinking are included, flagged as their
	// deltas are.
	Deltas []agent.Event
	// Tools is the latest EventToolUpdate of each call without an EventToolDone since,
	// in the order the calls first reported progress. A Done clears it. A
	// Bridge.Filter that keeps EventToolUpdate must keep EventToolDone too, or
	// finished calls stay here until the Run's Done.
	Tools []agent.Event
}

// Text returns the reply's text without thinking: what Subscribe returns.
func (s Snapshot) Text() string {
	var b strings.Builder
	for _, delta := range s.Deltas {
		if !delta.Thinking {
			b.WriteString(delta.Text)
		}
	}
	return b.String()
}

type subscriber struct {
	ch chan agent.Event
}

// NewHub returns a Hub whose subscribers each queue up to buffer events;
// zero or less is DefaultBuffer.
func NewHub(buffer int) *Hub {
	if buffer <= 0 {
		buffer = DefaultBuffer
	}
	return &Hub{buffer: buffer, subs: map[*subscriber]struct{}{}, done: make(chan struct{})}
}

// Publish sends ev to every subscriber without waiting: a subscriber whose
// buffer is full misses ev, counted in Dropped. It reports whether every
// subscriber got ev, so a Bridge counts an event some client missed; it is
// true when nobody is subscribed. After Close it does nothing and reports
// false.
//
// An EventTextDelta adds to the snapshot Subscribe returns and an EventStepAppended
// clears its reply, since the reply is then in the Store. An EventToolUpdate
// replaces the call's progress in the snapshot, an EventToolDone removes it, and
// a Done removes every call's: no tool runs after the Run ended.
func (h *Hub) Publish(ev agent.Event) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.isClosed {
		return false
	}
	switch ev.Kind {
	case agent.EventTextDelta:
		h.addDelta(ev)
	case agent.EventStepAppended:
		h.reply = nil
	case agent.EventToolUpdate:
		h.setToolUpdate(ev)
	case agent.EventToolDone:
		h.dropToolUpdate(ev.CallID)
	case agent.EventDone:
		h.tools = nil
	}
	isSentToAll := true
	for s := range h.subs {
		// Only senders holding mu fill the channel, so this check makes the
		// send below never block. The last slot is kept for Close's final.
		if len(s.ch) >= h.buffer {
			h.dropped++
			isSentToAll = false
			continue
		}
		s.ch <- ev
	}
	return isSentToAll
}

func (h *Hub) addDelta(ev agent.Event) {
	i := slices.IndexFunc(h.reply, func(p *partText) bool { return p.isOf(ev) })
	if i < 0 {
		part := &partText{delta: ev}
		part.delta.Text = ""
		h.reply = append(h.reply, part)
		i = len(h.reply) - 1
	}
	h.reply[i].text.WriteString(ev.Text)
}

// setToolUpdate keeps ev in place of the call's previous update.
func (h *Hub) setToolUpdate(ev agent.Event) {
	i := slices.IndexFunc(h.tools, func(update agent.Event) bool { return update.CallID == ev.CallID })
	if i < 0 {
		h.tools = append(h.tools, ev)
		return
	}
	h.tools[i] = ev
}

func (h *Hub) dropToolUpdate(callID string) {
	h.tools = slices.DeleteFunc(h.tools, func(update agent.Event) bool { return update.CallID == callID })
}

// Subscribe is SubscribeSnapshot with the snapshot's Text only: the
// non-thinking text published since the last EventStepAppended.
func (h *Hub) Subscribe() (snapshot string, events <-chan agent.Event, unsubscribe func()) {
	full, events, unsubscribe := h.SubscribeSnapshot()
	return full.Text(), events, unsubscribe
}

// SubscribeSnapshot returns the snapshot of the run in progress and a
// channel of the events published after it: no event is both in snapshot
// and on the channel, and none falls between them. The rest of the
// conversation is in the Store.
//
// The channel ends with Close's final event and is then closed. unsubscribe
// closes it without final; it may be called more than once, from any
// goroutine. After Close, the channel holds only final.
func (h *Hub) SubscribeSnapshot() (snapshot Snapshot, events <-chan agent.Event, unsubscribe func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	snapshot = h.snapshotLocked()
	if h.isClosed {
		ch := make(chan agent.Event, 1)
		ch <- h.final
		close(ch)
		return snapshot, ch, func() { /* ch is not in subs and already closed */ }
	}
	s := &subscriber{ch: make(chan agent.Event, h.buffer+1)}
	h.subs[s] = struct{}{}
	return snapshot, s.ch, func() { h.unsubscribe(s) }
}

func (h *Hub) snapshotLocked() Snapshot {
	snapshot := Snapshot{Tools: slices.Clone(h.tools)}
	for _, part := range h.reply {
		delta := part.delta
		delta.Text = part.text.String()
		snapshot.Deltas = append(snapshot.Deltas, delta)
	}
	return snapshot
}

func (h *Hub) unsubscribe(s *subscriber) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.subs[s]; ok {
		delete(h.subs, s)
		close(s.ch)
	}
}

// Close ends the stream: every subscriber receives final after the events
// already queued for it, then its channel is closed. final always gets
// through, as each channel keeps a slot for it. Later calls do nothing.
//
// final is what tells a client the run is over, for example the Done that
// ended it, or an event made from the error Run yielded instead. The Bridge
// publishes every Done too; leave Done out with Bridge.Filter if clients
// should see it once. final may carry the application's own outcome: an
// error of its own type in Err (read back with errors.As), a Reason of its
// own.
func (h *Hub) Close(final agent.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.isClosed {
		return
	}
	h.isClosed = true
	h.final = final
	close(h.done)
	for s := range h.subs {
		s.ch <- final
		close(s.ch)
	}
	clear(h.subs)
}

// Done returns a channel that Close closes, for code that waits for the end
// of the run without following its events (for example to start the next
// one); Final then returns how it ended.
func (h *Hub) Done() <-chan struct{} { return h.done }

// Final returns the event Close ended the stream with, and false before
// Close.
func (h *Hub) Final() (agent.Event, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.final, h.isClosed
}

// Dropped returns the number of events subscribers missed because their
// buffer was full; an event missed by two subscribers counts twice.
func (h *Hub) Dropped() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.dropped
}
