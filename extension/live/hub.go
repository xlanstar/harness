package live

import (
	"strings"
	"sync"

	"github.com/xlanstar/harness/agent"
)

// DefaultBuffer is the per-subscriber buffer of NewHub when it is given
// zero or less.
const DefaultBuffer = 256

// Hub fans the events of a run out to the clients following it, for
// example one server-sent events stream per browser tab. Its Publish is a
// Bridge.Publish. A client that joins mid-reply gets the text in progress as
// a snapshot, then the events after it.
//
// Its methods may be called from any goroutine; none of them blocks on a
// subscriber. Create it with NewHub.
type Hub struct {
	buffer int

	mu      sync.Mutex
	subs    map[*subscriber]struct{}
	reply   strings.Builder // text of the reply in progress, for Subscribe
	closed  bool
	final   agent.Event
	dropped int64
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
	return &Hub{buffer: buffer, subs: map[*subscriber]struct{}{}}
}

// Publish sends ev to every subscriber without waiting: a subscriber whose
// buffer is full misses ev, counted in Dropped. It reports whether every
// subscriber got ev, so a Bridge counts an event some client missed; it is
// true when nobody is subscribed. After Close it does nothing and reports
// false.
//
// A non-thinking TextDelta adds to the snapshot Subscribe returns; a
// StepAppended clears it, since the reply is then in the Store.
func (h *Hub) Publish(ev agent.Event) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	switch {
	case ev.Kind == agent.TextDelta && !ev.Thinking:
		h.reply.WriteString(ev.Text)
	case ev.Kind == agent.StepAppended:
		h.reply.Reset()
	}
	all := true
	for s := range h.subs {
		// Only senders holding mu fill the channel, so this check makes the
		// send below never block. The last slot is kept for Close's final.
		if len(s.ch) >= h.buffer {
			h.dropped++
			all = false
			continue
		}
		s.ch <- ev
	}
	return all
}

// Subscribe returns the text of the reply in progress (the non-thinking
// text published since the last StepAppended) and a channel of the events
// published after it: no event is both in snapshot and on the channel, and
// none falls between them. The rest of the conversation is in the Store.
//
// The channel ends with Close's final event and is then closed. unsubscribe
// closes it without final; it may be called more than once, from any
// goroutine. After Close, the channel holds only final.
func (h *Hub) Subscribe() (snapshot string, events <-chan agent.Event, unsubscribe func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		ch := make(chan agent.Event, 1)
		ch <- h.final
		close(ch)
		return h.reply.String(), ch, func() {}
	}
	s := &subscriber{ch: make(chan agent.Event, h.buffer+1)}
	h.subs[s] = struct{}{}
	return h.reply.String(), s.ch, func() { h.unsubscribe(s) }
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
// should see it once.
func (h *Hub) Close(final agent.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	h.final = final
	for s := range h.subs {
		s.ch <- final
		close(s.ch)
	}
	clear(h.subs)
}

// Dropped returns the number of events subscribers missed because their
// buffer was full; an event missed by two subscribers counts twice.
func (h *Hub) Dropped() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.dropped
}
