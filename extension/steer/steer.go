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
//	err := q.Push(steer.Message{ID: req.ID, Msg: ai.UserText(req.Text), Mode: session.ModeSteer})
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
// A message is delivered once it is in the conversation: Flush returns it,
// or Delivered reports it after a safe point wrote it; Drive hands both to
// its delivered function.
//
// The Queue is in memory. To keep its messages across restarts, set
// Queue.Journal: it records each change, and Restore puts the messages it
// kept back after Open. The ID is the Send ID, so a message the
// conversation already has is not written twice. A Journal makes the
// messages durable; it does not share one Queue between processes: a
// message pushed on one instance enters a run only through that instance's
// Queue. Runs, below, creates its Queues without a Journal, and its
// messages do not survive a restart.
//
// A server with many conversations uses Runs: one run at a time per
// conversation, each on a goroutine of its own driving its session with
// Drive and publishing its events to a live.Hub; Push queues a message
// for the run in progress or starts one:
//
//	runs := &steer.Runs[string]{
//		Open: func(ctx context.Context, id string, run *steer.Run) (*session.Session, error) {
//			bridge := &live.Bridge{Publish: run.Hub().Publish, Filter: isNotDone}
//			return session.Open(ctx, stores.Of(id), session.Latest, assistant, run.Queue(), bridge)
//		},
//	}
//
//	// The handler of a message:
//	err := runs.Push(ctx, id, steer.Message{ID: req.ID, Msg: ai.UserText(req.Text), Mode: session.ModeSteer})
//
//	// The handler of a client following the conversation:
//	if run := runs.Current(id); run != nil {
//		snapshot, events, unsubscribe := run.Hub().SubscribeSnapshot()
//		...
//	}
//
// An application that drives its sessions itself and ends a driver once
// the messages are answered races with Push: a message pushed just after
// the last Run looked would wait for a Run nobody starts. SealIfEmpty ends
// the Queue only when nothing waits, in one step; Push then returns
// ErrSealed, and PushReopen adds the message and reopens the Queue in one
// step, telling exactly one pusher to start the next driver. Seal the
// Queue right after creating it, so that the first message starts a
// driver:
//
//	q := &steer.Queue{}
//	q.Seal()
//
//	// Anywhere, any goroutine:
//	if startDriver, err := q.PushReopen(m); err == nil && startDriver {
//		go driveUntilAnswered(q, sess)
//	}
//
//	// driveUntilAnswered:
//	for {
//		isStopped := false // suspended, aborted or failed: another Run would not answer
//		for ev, err := range steer.Drive(ctx, q, sess, ack) {
//			show(ev, err)
//			switch {
//			case err != nil, ev.Reason == session.ReasonSuspended,
//				ev.Reason == session.ReasonAborted, ev.Reason == session.ReasonError:
//				isStopped = true
//			}
//		}
//		if isStopped {
//			q.Seal() // the next PushReopen starts a driver; the messages left wait for it
//			return
//		}
//		if q.SealIfEmpty() {
//			return
//		}
//	}
//
// A driver started for another reason (a Resume, messages Restore put
// back) calls Reopen first and runs only if it reports the Queue was
// sealed: otherwise a driver is running already. Runs does all of this.
//
// To stop a run from another process, WatchAbort polls the application
// (for example a flag in a database) and cancels the ctx of Run or Drive
// with session.AbortError; Runs.WatchAbort does it for each run.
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

var (
	// ErrNotPending is returned by Edit for a message that is not waiting
	// in the Queue: unknown, withdrawn, or already handed to the session.
	ErrNotPending = errors.New("steer: message is not pending")
	// ErrSealed is returned by Push while the Queue is sealed (Seal,
	// SealIfEmpty): no Run will take the message. PushReopen adds it and
	// reports whether to start a driver.
	ErrSealed = errors.New("steer: queue is sealed")
)

// Message is a user message for the agent.
type Message struct {
	// ID identifies the message; it is the Send ID, so delivering a message
	// twice writes it once. Required.
	ID  string
	Msg ai.Message
	// Mode is when the message enters a turn in progress: session.ModeSteer
	// after a batch of tools, session.ModeFollowUp when the turn is about to
	// end. session.ModePrompt is ModeFollowUp.
	Mode session.Mode
}

func (m Message) send() session.Send {
	return session.Send{ID: m.ID, Msg: m.Msg, Mode: m.Mode}
}

// Queue is an Extension holding messages until the session takes them. The
// zero value is ready to use; it must not be copied after first use. Its
// methods may be called from any goroutine.
type Queue struct {
	// Journal, if set, records the waiting messages durably. Set it before
	// first use.
	Journal Journal

	mu       sync.Mutex
	pending  []Message // waiting, in arrival order
	inflight []Message // returned by a hook, not yet seen on the Path
	ready    chan struct{}
	isSealed bool
}

// Journal keeps the messages of a Queue durable, for example as rows of a
// database, so that Restore can put them back after a restart. The Queue
// calls it while locked, in the order of the changes, so it must be quick:
// hooks wait for the lock at safe points. Make Add a local append (a
// write-ahead log, an outbox table in the same database), not a network
// round trip.
//
// The Journal keeps the order of Add (for example with a sequence column):
// Restore takes the messages in that order, the order they are delivered
// in.
//
// A message is in the Journal from Add until Remove: while it waits, and
// after a hook handed it to the session until it is seen in the
// conversation. Restored then, it is not written twice, as its ID is the
// Send ID.
type Journal interface {
	// Add records m, pushed. An error refuses the Push, which returns it.
	Add(m Message) error
	// Replace records m, edited, in place of the message with its ID. An
	// error refuses the Edit, which returns it.
	Replace(m Message) error
	// Remove records that the messages with these IDs are gone: delivered,
	// withdrawn or cleared. It cannot fail what removed them; a message it
	// fails to remove comes back with Restore, and one already delivered is
	// not written again on the same Path.
	Remove(ids []string)
}

// Name implements the optional extension name.
func (*Queue) Name() string { return Name }

// Install implements session.Extension.
func (q *Queue) Install(b *session.Builder) error {
	b.AfterIteration(func(ctx context.Context, it session.Iteration) []session.Command {
		if len(it.Pending) > 0 || ctx.Err() != nil {
			return nil // held until the calls are answered; nothing after an abort
		}
		return q.take(func(m Message) bool { return m.Mode == session.ModeSteer })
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
// delivered is ignored. It returns ErrSealed while the Queue is sealed.
func (q *Queue) Push(m Message) error {
	m, err := normalize(m)
	if err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.isSealed {
		return ErrSealed
	}
	return q.addLocked(m)
}

// PushReopen adds a message as Push does, and reopens a sealed Queue in
// the same step. It reports whether the Queue was sealed: of concurrent
// callers, exactly one gets true, and starts the driver that answers the
// message; the others' messages wait for that driver. On error the Queue
// stays as it was.
func (q *Queue) PushReopen(m Message) (wasSealed bool, err error) {
	m, err = normalize(m)
	if err != nil {
		return false, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := q.addLocked(m); err != nil {
		return false, err
	}
	wasSealed = q.isSealed
	q.isSealed = false
	return wasSealed, nil
}

func (q *Queue) addLocked(m Message) error {
	if q.has(m.ID) {
		return nil
	}
	if q.Journal != nil {
		if err := q.Journal.Add(m); err != nil {
			return err
		}
	}
	q.pending = append(q.pending, m)
	q.signalLocked()
	return nil
}

// Restore puts back messages a Journal kept, after Open, as waiting
// messages in the given order: the order the Journal recorded them in. It
// does not record them again, and skips those whose ID is already waiting
// or being delivered. A message that is not valid fails Restore, which
// then adds none of them. A sealed Queue takes them too.
func (q *Queue) Restore(msgs []Message) error {
	normalized := make([]Message, len(msgs))
	for i, m := range msgs {
		var err error
		if normalized[i], err = normalize(m); err != nil {
			return err
		}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, m := range normalized {
		if !q.has(m.ID) {
			q.pending = append(q.pending, m)
		}
	}
	if len(normalized) > 0 {
		q.signalLocked()
	}
	return nil
}

// SealIfEmpty seals the Queue if no message waits, and reports whether it
// did: one step, so no Push falls between the check and the seal. A driver
// calls it to decide between ending and running again: true, end (Push
// returns ErrSealed from then on); false, messages wait for another Run.
// Messages a hook already handed to the session do not count: the
// conversation has them.
func (q *Queue) SealIfEmpty() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.pending) > 0 {
		return false
	}
	q.isSealed = true
	return true
}

// Seal makes Push return ErrSealed, whether messages wait or not, for
// example while the application stops a Run; the waiting messages stay
// (Clear removes them).
func (q *Queue) Seal() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.isSealed = true
}

// Reopen lets Push add messages again after a seal, and reports whether
// the Queue was sealed: of concurrent callers (PushReopen included),
// exactly one gets true, so only one of them starts a driver. A driver the
// application starts for another reason (a Resume, messages Restore put
// back) calls it first, and leaves the messages to the driver already
// running when it gets false.
func (q *Queue) Reopen() (wasSealed bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	wasSealed = q.isSealed
	q.isSealed = false
	return wasSealed
}

func (q *Queue) isSealedNow() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.isSealed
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
	if q.Journal != nil {
		if err := q.Journal.Replace(m); err != nil {
			return err
		}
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
	q.removeLocked([]Message{{ID: id}})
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
	q.removeLocked(cleared)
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
		if st.IsSent(m.ID) {
			delivered = append(delivered, m)
			return true
		}
		return false
	})
	q.removeLocked(delivered)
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
			q.removeLocked(batch[:i])
			q.mu.Unlock()
			return slices.Concat(delivered, batch[:i]), err
		}
	}
	q.mu.Lock()
	q.removeLocked(batch)
	q.mu.Unlock()
	return slices.Concat(delivered, batch), nil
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

// has reports whether a message with this ID is waiting or being delivered.
func (q *Queue) has(id string) bool {
	return indexByID(q.pending, id) >= 0 || indexByID(q.inflight, id) >= 0
}

func (q *Queue) signalLocked() {
	select {
	case q.readyLocked() <- struct{}{}:
	default: // a signal is already waiting
	}
}

func (q *Queue) removeLocked(msgs []Message) {
	if q.Journal == nil || len(msgs) == 0 {
		return
	}
	ids := make([]string, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID
	}
	q.Journal.Remove(ids)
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

// normalize validates m and makes ModePrompt a ModeFollowUp.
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
	case session.ModePrompt:
		m.Mode = session.ModeFollowUp
	case session.ModeSteer, session.ModeFollowUp:
	default:
		return m, fmt.Errorf("steer: unknown mode %d", m.Mode)
	}
	m.Msg.Role = ai.RoleUser
	return m, nil
}
