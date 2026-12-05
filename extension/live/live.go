// Package live forwards the events of a session to a live channel: a UI, a
// server-sent events stream, a websocket, a pub/sub topic.
//
// A model streams text in many small deltas and a long tool reports its
// progress often; sent one by one, they cost a message, a frame or a write
// each. Bridge coalesces them for a short window before it publishes:
//
//	events := make(chan agent.Event, 256)
//	bridge := &live.Bridge{Publish: live.Chan(events)}
//	sess, err := session.Open(ctx, store, head, assistant, tools, bridge)
//
//	// The handler of the client's connection:
//	for ev := range events {
//		write(w, ev)
//	}
//
// A Hub serves several clients, for example browser tabs that join while
// the agent replies; each starts from a snapshot of the reply in progress
// (its text and thinking) and of the running tools' progress:
//
//	hub := live.NewHub(0)
//	bridge := &live.Bridge{
//		Publish: hub.Publish,
//		Filter:  func(ev agent.Event) bool { return ev.Kind != agent.EventDone }, // Close sends it
//	}
//	sess, err := session.Open(ctx, store, head, assistant, tools, bridge)
//
//	// The Run:
//	var final agent.Event
//	for ev, err := range sess.Run(ctx) {
//		final = ev // Done comes last
//		if err != nil {
//			final = agent.Event{Kind: agent.EventDone, Err: err}
//		}
//	}
//	hub.Close(final)
//
//	// The handler of each client's connection (server-sent events):
//	snapshot, events, unsubscribe := hub.SubscribeSnapshot()
//	defer unsubscribe()
//	writeSnapshot(w, snapshot)
//	for ev := range events {
//		if err := write(w, ev); err != nil {
//			return // the client is gone
//		}
//	}
//
//	// Code that only waits for the end, for example to start the next run:
//	<-hub.Done()
//	final, _ := hub.Final()
//
// Live events may be lost (docs/design.md §6.4): Publish drops what the
// channel cannot take, and a crash loses what was not sent. A client that
// reconnects reads the conversation from the Store, then follows the live
// events; events that must not be lost are derived from Steps by the
// Store.
package live

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/session"
)

// Name is the extension name.
const Name = "live"

// Defaults of Bridge.Window and Bridge.MaxBytes.
const (
	DefaultWindow   = 40 * time.Millisecond
	DefaultMaxBytes = 2 << 10
)

// Bridge is the extension that publishes the events of a session as they
// happen, with deltas coalesced.
//
// Coalescing: consecutive EventTextDelta events of the same part (Iteration,
// Part, Thinking and Redacted) are joined into one, with the text
// concatenated. An EventToolUpdate is a snapshot that replaces the previous one
// of the same call (docs/design.md §4.3), so only the latest of each call
// is kept. Deltas wait at most Window after the first of them, and text is
// published once MaxBytes of it waits. Any other event first publishes the
// deltas waiting before it, so the published events are the emitted ones
// in order, with superseded updates left out and text deltas joined. Done
// ends a Run (suspended ones too): everything waiting is published with
// it, and no timer is left running.
//
// Each Open installs its own coalescing state, so a Bridge may serve
// several sessions (for example a sub-agent's too); Publish may then be
// called concurrently, from each of them.
//
// Use a *Bridge; it must not be copied after first use.
type Bridge struct {
	// Publish delivers an event and reports whether it was taken; false
	// drops it and counts it in Dropped. It is called while the kernel
	// holds its event lock, or from a timer goroutine, so it must return
	// at once: send to a buffered channel with select and default, append
	// to a bounded buffer. A slow Publish slows the model stream and the
	// tools of every session it serves. Calls for one session never
	// overlap. Required.
	Publish func(agent.Event) bool
	// Window is the longest time a delta waits to be coalesced; zero or
	// less is DefaultWindow.
	Window time.Duration
	// MaxBytes is the text that may wait before it is published; zero or
	// less is DefaultMaxBytes.
	MaxBytes int
	// Filter, if set, selects the events to publish, as the kernel emits
	// them (before coalescing); for example only the kinds a client shows.
	// Like Publish, it must return at once.
	Filter func(agent.Event) bool

	dropped atomic.Int64
}

var _ session.Extension = (*Bridge)(nil)

// Name implements the optional extension name.
func (*Bridge) Name() string { return Name }

// Install implements session.Extension.
func (b *Bridge) Install(bd *session.Builder) error {
	if b.Publish == nil {
		return errors.New("live: Bridge.Publish is nil")
	}
	bd.Observe(b.observer(afterFunc))
	return nil
}

// Dropped returns the number of events Publish did not take, in all the
// sessions the Bridge serves. A coalesced event counts once.
func (b *Bridge) Dropped() int64 { return b.dropped.Load() }

// Chan returns a Publish that sends to ch without blocking: when ch is
// full, the event is dropped. ch must stay open while a session may
// publish to it.
func Chan(ch chan<- agent.Event) func(agent.Event) bool {
	return func(ev agent.Event) bool {
		select {
		case ch <- ev:
			return true
		default:
			return false
		}
	}
}

func afterFunc(d time.Duration, f func()) (stop func() bool) {
	return time.AfterFunc(d, f).Stop
}

// observer takes after as a parameter so tests can fake the timers.
func (b *Bridge) observer(after func(time.Duration, func()) func() bool) agent.Observer {
	s := &stream{bridge: b, after: after, window: b.Window, maxBytes: b.MaxBytes}
	if s.window <= 0 {
		s.window = DefaultWindow
	}
	if s.maxBytes <= 0 {
		s.maxBytes = DefaultMaxBytes
	}
	return s.observe
}

// stream is the coalescing state of one session. The kernel calls observe
// for one event at a time, and the timer flushes from its own goroutine;
// mu orders the two, so a flush never interleaves with a later event.
type stream struct {
	bridge   *Bridge
	after    func(time.Duration, func()) func() bool
	window   time.Duration
	maxBytes int

	mu      sync.Mutex
	pending []agent.Event // deltas waiting, in order
	// joined is the text of the last pending event while deltas join it,
	// set on the event by endJoin: concatenating the strings copied the
	// whole text for every delta.
	joined       strings.Builder
	pendingBytes int         // of text only
	stopTimer    func() bool // nil when no timer is running
	timerGen     uint64      // which timer is current; a stale one does nothing
}

func (s *stream) observe(_ context.Context, ev agent.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if filter := s.bridge.Filter; filter == nil || filter(ev) {
		switch ev.Kind {
		case agent.EventTextDelta:
			s.addText(ev)
		case agent.EventToolUpdate:
			s.addUpdate(ev)
		default:
			s.flush()
			s.publish(ev)
		}
	}
	if ev.Kind == agent.EventDone {
		s.flush() // the Run is over; nothing may be published after it by a timer
	}
}

func (s *stream) addText(ev agent.Event) {
	n := len(s.pending)
	if n > 0 && isSameTextStream(s.pending[n-1], ev) {
		if s.joined.Len() == 0 {
			s.joined.WriteString(s.pending[n-1].Text)
		}
		s.joined.WriteString(ev.Text)
	} else {
		s.endJoin()
		s.pending = append(s.pending, ev)
	}
	s.pendingBytes += len(ev.Text)
	if s.pendingBytes >= s.maxBytes {
		s.flush()
		return
	}
	s.armTimer()
}

// endJoin gives the last pending event the text joined to it.
func (s *stream) endJoin() {
	if s.joined.Len() > 0 {
		s.pending[len(s.pending)-1].Text = s.joined.String()
		s.joined.Reset()
	}
}

func isSameTextStream(a, b agent.Event) bool {
	return a.Kind == agent.EventTextDelta && a.Iteration == b.Iteration && a.Part == b.Part &&
		a.Thinking == b.Thinking && a.Redacted == b.Redacted
}

// addUpdate keeps ev instead of the waiting update of the same call. It
// moves to the end, so the waiting events stay in emitted order.
func (s *stream) addUpdate(ev agent.Event) {
	s.endJoin()
	s.pending = slices.DeleteFunc(s.pending, func(p agent.Event) bool {
		return p.Kind == agent.EventToolUpdate && p.CallID == ev.CallID
	})
	s.pending = append(s.pending, ev)
	s.armTimer()
}

func (s *stream) armTimer() {
	if s.stopTimer != nil {
		return
	}
	gen := s.timerGen
	s.stopTimer = s.after(s.window, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if gen == s.timerGen { // not flushed since it started
			s.flush()
		}
	})
}

func (s *stream) flush() {
	if s.stopTimer != nil {
		s.stopTimer()
		s.stopTimer = nil
		s.timerGen++
	}
	s.endJoin()
	for _, ev := range s.pending {
		s.publish(ev)
	}
	clear(s.pending) // drop references to the published events
	s.pending = s.pending[:0]
	s.pendingBytes = 0
}

func (s *stream) publish(ev agent.Event) {
	if !s.bridge.Publish(ev) {
		s.bridge.dropped.Add(1)
	}
}
