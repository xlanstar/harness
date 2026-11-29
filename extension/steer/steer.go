// Package steer lets the user talk to an agent while it works: a message
// sent during a turn steers it (enters after the tools running now) or
// follows up (enters when the agent is about to finish), as the session's
// Steer and FollowUp modes. Messages may come from anywhere: a terminal, an
// HTTP handler, a queue consumer, a websocket.
//
// Messages wait in the Queue, where they can still be listed, edited and
// withdrawn, and enter the conversation at the session's safe points: a
// Steer message after a batch of tools, a FollowUp message when the turn is
// about to end. Between Runs, Flush writes them and the next Run answers
// them. One goroutine per conversation drives the session with Drive,
// which flushes and runs until the messages are answered:
//
//	q := &steer.Queue{}
//	sess, err := session.Open(ctx, store, head, assistant, tools, q)
//
//	// Anywhere, any goroutine:
//	err := q.Push(steer.Message{ID: req.ID, Msg: ai.UserText(req.Text), Mode: session.Steer})
//
//	// The driver:
//	for {
//		for ev, err := range steer.Drive(ctx, q, sess, ack) { // recovers, answers, or returns at once
//			show(ev, err)
//		}
//		select {
//		case <-ctx.Done():
//			return
//		case <-q.Ready():
//		}
//	}
//
// The Queue is in memory. A message is delivered once it is in the
// conversation: Flush returns it, or Delivered reports it after a safe point
// wrote it; Drive hands both to its delivered function. To keep messages across restarts, the application stores them
// where they arrive, marks them done when delivered, and pushes the rest
// again after Open. The ID is the Send ID, so a message the conversation
// already has is not written twice.
//
// Messages written at a safe point are returned by a hook, so OnInput hooks
// do not see them; messages written by Flush go through OnInput as any Send
// from the application. While calls wait for Resume, messages are held
// (the session refuses an idle Send then, with session.ErrPending): they
// enter the conversation after the calls are answered.
//
// Use one Queue per conversation, installed on its top-level session only.
package steer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/session"
)

// Name is the extension name.
const Name = "steer"

// ErrNotPending is returned by Edit for a message that is not waiting in
// the Queue: unknown, withdrawn, or already handed to the session.
var ErrNotPending = errors.New("steer: message is not pending")

// Message is a user message for the agent.
type Message struct {
	// ID identifies the message; it is the Send ID, so delivering a message
	// twice writes it once. Required.
	ID  string
	Msg ai.Message
	// Mode is when the message enters a turn in progress: session.Steer
	// after a batch of tools, session.FollowUp when the turn is about to
	// end. session.Prompt is FollowUp.
	Mode session.Mode
}

func (m Message) send() session.Send {
	return session.Send{ID: m.ID, Msg: m.Msg, Mode: m.Mode}
}

// Queue is an Extension holding messages until the session takes them. The
// zero value is ready to use; it must not be copied after first use. Its
// methods may be called from any goroutine.
type Queue struct {
	mu       sync.Mutex
	pending  []Message // waiting, in arrival order
	inflight []Message // returned by a hook, not yet seen on the Path
	ready    chan struct{}
}

// Name implements the optional extension name.
func (*Queue) Name() string { return Name }

// Install implements session.Extension.
func (q *Queue) Install(b *session.Builder) error {
	b.AfterIteration(func(ctx context.Context, it session.Iteration) []session.Command {
		if len(it.Pending) > 0 || ctx.Err() != nil {
			return nil // held until the calls are answered; nothing after an abort
		}
		return q.take(func(m Message) bool { return m.Mode == session.Steer })
	})
	b.BeforeSettle(func(ctx context.Context, _ session.State) []session.Command {
		if ctx.Err() != nil {
			return nil
		}
		return q.take(func(Message) bool { return true })
	})
	return nil
}

// Push adds a message. A message whose ID is already waiting or being
// delivered is ignored.
func (q *Queue) Push(m Message) error {
	m, err := normalize(m)
	if err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if indexByID(q.pending, m.ID) >= 0 || indexByID(q.inflight, m.ID) >= 0 {
		return nil
	}
	q.pending = append(q.pending, m)
	select {
	case q.readyLocked() <- struct{}{}:
	default: // a signal is already waiting
	}
	return nil
}

// Edit replaces the waiting message with the same ID, keeping its place.
func (q *Queue) Edit(m Message) error {
	m, err := normalize(m)
	if err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	i := indexByID(q.pending, m.ID)
	if i < 0 {
		return fmt.Errorf("%w: %q", ErrNotPending, m.ID)
	}
	q.pending[i] = m
	return nil
}

// Withdraw removes a waiting message. It reports false when the message is
// not waiting, for example because the session already took it.
func (q *Queue) Withdraw(id string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	i := indexByID(q.pending, id)
	if i < 0 {
		return false
	}
	q.pending = slices.Delete(q.pending, i, i+1)
	return true
}

// Len returns the number of waiting messages.
func (q *Queue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.pending)
}

// Clear removes the waiting messages and returns them in order. Messages a
// hook already handed to the session are not waiting: they still enter
// the conversation.
func (q *Queue) Clear() []Message {
	q.mu.Lock()
	defer q.mu.Unlock()
	cleared := q.pending
	q.pending = nil
	return cleared
}

// Pending returns the waiting messages in the order they will be delivered
// (a Steer message may pass FollowUp messages before it).
func (q *Queue) Pending() []Message {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.pending)
}

// Ready receives a signal after Push adds a message. A driver waits on it
// between Runs; one signal may stand for several messages.
func (q *Queue) Ready() <-chan struct{} {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.readyLocked()
}

// Delivered returns the messages taken at a safe point that st shows in the
// conversation, each once.
func (q *Queue) Delivered(st session.State) []Message {
	q.mu.Lock()
	defer q.mu.Unlock()
	var delivered []Message
	q.inflight = slices.DeleteFunc(q.inflight, func(m Message) bool {
		if st.Sent(m.ID) {
			delivered = append(delivered, m)
			return true
		}
		return false
	})
	return delivered
}

// Flush delivers between Runs: it reports the messages taken at a safe
// point that are now in the conversation, puts back those whose write
// failed, and writes the waiting messages with sess.Do, unless calls wait
// for Resume. It returns the messages delivered, in order; when there are
// any, the next Run answers them. On error the messages not written stay
// waiting.
//
// Call it when no Run is in progress. During a Run it is safe but gives up
// the Queue's hold: the session queues the messages itself.
func (q *Queue) Flush(ctx context.Context, sess *session.Session) ([]Message, error) {
	st := sess.State()
	delivered := q.Delivered(st)
	q.mu.Lock()
	q.pending = slices.Concat(q.inflight, q.pending)
	q.inflight = nil
	if len(st.Pending) > 0 {
		q.mu.Unlock()
		return delivered, nil
	}
	batch := q.pending
	q.pending = nil
	q.mu.Unlock()
	for i, m := range batch {
		if err := sess.Do(ctx, m.send()); err != nil {
			q.mu.Lock()
			q.pending = slices.Concat(batch[i:], q.pending)
			q.mu.Unlock()
			return delivered, err
		}
		delivered = append(delivered, m)
	}
	return delivered, nil
}

// take moves the waiting messages matching keep to inflight and returns
// their Sends.
func (q *Queue) take(keep func(Message) bool) []session.Command {
	q.mu.Lock()
	defer q.mu.Unlock()
	var cmds []session.Command
	q.pending = slices.DeleteFunc(q.pending, func(m Message) bool {
		if !keep(m) {
			return false
		}
		q.inflight = append(q.inflight, m)
		cmds = append(cmds, m.send())
		return true
	})
	return cmds
}

func (q *Queue) readyLocked() chan struct{} {
	if q.ready == nil {
		q.ready = make(chan struct{}, 1)
	}
	return q.ready
}

func indexByID(msgs []Message, id string) int {
	return slices.IndexFunc(msgs, func(m Message) bool { return m.ID == id })
}

// normalize validates m and makes Prompt a FollowUp.
func normalize(m Message) (Message, error) {
	switch {
	case m.ID == "":
		return m, errors.New("steer: empty message id")
	case m.Msg.Role != "" && m.Msg.Role != ai.RoleUser:
		return m, fmt.Errorf("steer: message role must be user, got %q", m.Msg.Role)
	case len(m.Msg.Content) == 0:
		return m, errors.New("steer: empty message")
	}
	switch m.Mode {
	case session.Prompt:
		m.Mode = session.FollowUp
	case session.Steer, session.FollowUp:
	default:
		return m, fmt.Errorf("steer: unknown mode %d", m.Mode)
	}
	m.Msg.Role = ai.RoleUser
	return m, nil
}
