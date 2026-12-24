package steer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/extension/live"
	"github.com/xlanstar/harness/session"
)

// ReasonFailed is the Reason of the final Done of a run that failed
// without ending its turn: Err is the error Drive yielded (for example a
// *session.StoreError), or the error of Open or of the input that started
// the run.
const ReasonFailed = "failed"

// DefaultWatchInterval is how often Runs polls WatchAbort when
// WatchInterval is zero or less.
const DefaultWatchInterval = 2 * time.Second

// ErrClosed is returned by Runs.Push and Runs.Start after Runs.Close.
var ErrClosed = errors.New("steer: runs closed")

// Runs drives the conversations of an application that serves many, for
// example an HTTP server: one run at a time per key (a conversation ID),
// each on a goroutine of its own that drives the key's session with Drive
// until the messages sent to it are answered, and publishes its events to
// a live.Hub that clients follow.
//
// A run opens its session (Open), takes its input, and goes on while
// messages are pushed to it. It ends when its turn settles with no message
// waiting, suspends, is aborted, or fails; Ended is then called, and its
// Hub closed with the last Done as the final event. Messages left by a
// suspended run wait for the next run of the key, on the same branch;
// those left by an aborted or failed run are dropped.
//
// Set the fields before first use; the methods may be called from any
// goroutine. Close stops every run. The hooks (Open on the goroutine of
// Push or Start, the others on the run's) must not wait for their own run,
// as Stop and Close do, nor start another run of the same key, as Push and
// Start do: that run waits for this one to end. A panic in Open or the
// input ends the run with ReasonFailed, and Push or Start return it as an
// error.
//
// Runs creates and owns each key's Queue: it has no Journal, so the
// messages do not survive a restart, and Open must not Restore messages
// into it, as the run may drop them as left on another branch.
type Runs[K comparable] struct {
	// Open opens the session of key for run. It must install run.Queue(),
	// and to publish the run's events a live.Bridge whose Publish is
	// run.Hub().Publish; leave agent.EventDone out with the Bridge's Filter, as
	// the Hub's final event ends the stream. Required.
	//
	// It is where the application claims the conversation, for example a
	// lease in a database so that one instance runs it at a time. An error
	// (the conversation is busy elsewhere, the session failed to open)
	// ends the run before it started, and Ended is not called: Open
	// releases what it claimed before it returns the error. ctx is the
	// caller's of Push or Start, also cancelled when the run is stopped
	// (Stop, Close, MaxDuration), as is the input's: Open must not outlast
	// it, or it holds up Stop and Close.
	Open func(ctx context.Context, key K, run *Run) (*session.Session, error)
	// Ended, if set, is called once a run whose Open succeeded is over,
	// with its final event, before the next run of key may start: release
	// what Open claimed, and forget what the application kept for run
	// (keyed by run, as Current may return the next run of key before its
	// Open is done). It is called from the run's goroutine, or from Push
	// or Start when the run ends before it is driven, with a context the
	// end of the run does not cancel.
	Ended func(ctx context.Context, key K, run *Run, final agent.Event)
	// Delivered, if set, receives the messages that entered the
	// conversation, as Drive's delivered function, from the run's
	// goroutine. The message a Push starts a run with is its input,
	// written before Drive, and not reported.
	Delivered func(key K, msgs []Message)
	// WatchAbort, if set, is polled every WatchInterval while a run goes
	// on, so that another process can stop it (see the WatchAbort
	// function): it reports whether key's run is to be aborted, and why.
	WatchAbort func(ctx context.Context, key K) (reason string, isAborted bool)
	// WatchInterval is how often WatchAbort is polled; zero or less is
	// DefaultWatchInterval.
	WatchInterval time.Duration
	// MaxDuration, if positive, aborts a run that lasts longer, counted
	// from Push or Start.
	MaxDuration time.Duration
	// Buffer is the per-subscriber buffer of each run's Hub, as given to
	// live.NewHub.
	Buffer int

	mu            sync.Mutex
	conversations map[K]*conversation // keys with a run or messages waiting
	isClosed      bool
}

// conversation is the state of a key across its runs.
type conversation struct {
	// queue is the current run's, or holds the messages a suspended run
	// left for the next. It is sealed whenever no run takes messages:
	// while a run opens, ends, or between runs.
	queue *Queue
	head  string // the head the messages were left at: they are for that branch
	run   *Run   // nil between runs
}

// Run is one run of Runs: the session of a key, driven until the messages
// sent to it are answered.
type Run struct {
	queue  *Queue
	hub    *live.Hub
	cancel context.CancelCauseFunc
	opened chan struct{} // closed once Open and the input are done, whether they failed or not
}

// Queue returns the Queue of the run's session, for Open to install. Push
// messages with Runs.Push, which waits for an ending run; list, edit and
// withdraw them here. Runs owns its seal and its messages' delivery: do
// not call Seal, SealIfEmpty, Reopen, PushReopen, Flush or Restore on it.
func (r *Run) Queue() *Queue { return r.queue }

// Hub returns the Hub that clients following the run subscribe to. It is
// closed when the run ends, with the run's final event: the last Done, or
// one with Reason ReasonFailed and the error, also when Open or the input
// failed.
func (r *Run) Hub() *live.Hub { return r.hub }

// Push sends m to key's conversation. While a run takes messages, m is
// queued for it, entering at its next safe point. A run that is opening
// or ending is waited for, until ctx is done. With no run, m starts one as
// its input, written by an idle Send: while calls wait for Resume that
// returns session.ErrPending, and the run ends at once with ReasonFailed,
// keeping the messages waiting. Push returns the error of Open or of the
// Send (the cause, when the run was stopped meanwhile), and ErrClosed after
// Close.
func (rs *Runs[K]) Push(ctx context.Context, key K, m Message) error {
	m, err := normalize(m)
	if err != nil {
		return err
	}
	input := func(ctx context.Context, sess *session.Session) error {
		return sess.Do(ctx, m.send())
	}
	return rs.begin(ctx, key, input, func(q *Queue) error { return q.Push(m) })
}

// Start starts a run of key whose input is applied by input, for example
// a Resume or a Send after a Checkout. It returns session.ErrRunning while
// a run takes messages; a run that is opening or ending is waited for,
// until ctx is done. It returns the error of Open or input, as Push does,
// and ErrClosed after Close. input is required. An input that moves the
// session to another branch should follow Drop, as the messages left
// waiting were sent for the branch the session leaves.
func (rs *Runs[K]) Start(
	ctx context.Context,
	key K,
	input func(ctx context.Context, sess *session.Session) error,
) error {
	if input == nil {
		return errors.New("steer: Start without an input")
	}
	refuseRunning := func(q *Queue) error {
		if q.isSealedNow() {
			return ErrSealed
		}
		return session.ErrRunning
	}
	return rs.begin(ctx, key, input, refuseRunning)
}

// begin starts a run of key with input, or calls join with the queue of
// the run that takes messages. join returns ErrSealed for a run that is
// ending, which is waited for, as is a run that is opening.
func (rs *Runs[K]) begin(
	ctx context.Context,
	key K,
	input func(context.Context, *session.Session) error,
	join func(*Queue) error,
) error {
	for {
		rs.mu.Lock()
		if rs.isClosed {
			rs.mu.Unlock()
			return ErrClosed
		}
		c := rs.conversationLocked(key)
		run := c.run
		if run == nil {
			run, runCtx := rs.newRunLocked(ctx, c)
			rs.mu.Unlock()
			return rs.start(ctx, runCtx, key, c, run, input)
		}
		var changed <-chan struct{} = run.opened
		if isClosed(run.opened) {
			if err := join(c.queue); !errors.Is(err, ErrSealed) {
				rs.mu.Unlock()
				return err
			}
			changed = run.hub.Done()
		}
		rs.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

func (rs *Runs[K]) conversationLocked(key K) *conversation {
	if rs.conversations == nil {
		rs.conversations = map[K]*conversation{}
	}
	c := rs.conversations[key]
	if c == nil {
		c = &conversation{queue: &Queue{isSealed: true}}
		rs.conversations[key] = c
	}
	return c
}

// newRunLocked registers a run on c, and returns the context it runs in:
// with the values of ctx but not its cancellation, as the run outlives the
// call that starts it.
func (rs *Runs[K]) newRunLocked(ctx context.Context, c *conversation) (*Run, context.Context) {
	runCtx := context.WithoutCancel(ctx)
	stopTimeout := context.CancelFunc(func() { /* no MaxDuration, no timer to release */ })
	if rs.MaxDuration > 0 {
		cause := session.AbortError{Reason: fmt.Sprintf("the run took longer than %s", rs.MaxDuration)}
		runCtx, stopTimeout = context.WithTimeoutCause(runCtx, rs.MaxDuration, cause)
	}
	runCtx, cancel := context.WithCancelCause(runCtx)
	run := &Run{
		queue: c.queue,
		hub:   live.NewHub(rs.Buffer),
		cancel: func(cause error) {
			cancel(cause)
			stopTimeout()
		},
		opened: make(chan struct{}),
	}
	c.run = run
	return run, runCtx
}

// start opens run's session and applies input, then drives the session on
// a goroutine of its own. The run's queue stays sealed until then, so that
// messages pushed meanwhile wait for the input.
func (rs *Runs[K]) start(
	ctx, runCtx context.Context,
	key K,
	c *conversation,
	run *Run,
	input func(context.Context, *session.Session) error,
) (err error) {
	defer close(run.opened)
	var isOpened bool
	defer func() {
		if r := recover(); r != nil { // the key would stay taken by a run that never ends
			err = fmt.Errorf("steer: panic while starting a run: %v", r)
			rs.end(runCtx, key, c, run, agent.Event{Kind: agent.EventDone, Reason: ReasonFailed, Err: err}, isOpened)
		}
	}()
	ctx, stopStarting := context.WithCancelCause(ctx)
	defer stopStarting(nil)
	stopFollowing := context.AfterFunc(runCtx, func() { stopStarting(context.Cause(runCtx)) })
	defer stopFollowing()

	sess, err := rs.Open(ctx, key, run)
	if err != nil {
		final, err := startFailed(runCtx, err)
		rs.end(runCtx, key, c, run, final, false)
		return err
	}
	isOpened = true
	if runCtx.Err() != nil { // stopped or closed while opening
		rs.end(runCtx, key, c, run, agent.Event{Kind: agent.EventDone, Reason: session.ReasonAborted}, true)
		return context.Cause(runCtx)
	}
	rs.mu.Lock()
	if c.queue.Len() > 0 && sess.State().Head != c.head {
		c.queue.Clear() // left on a branch the session is no longer on
	}
	rs.mu.Unlock()
	if err := input(ctx, sess); err != nil {
		final, err := startFailed(runCtx, err)
		rs.end(runCtx, key, c, run, final, true)
		return err
	}
	rs.mu.Lock()
	if runCtx.Err() == nil { // Stop seals the queue for good
		c.queue.Reopen()
	}
	rs.mu.Unlock()
	go rs.drive(runCtx, key, c, run, sess)
	return nil
}

// startFailed returns the final event of a run whose Open or input failed
// with err, and the error to return for it: the cause of the run's end
// when it was stopped meanwhile, as that is what interrupted them.
func startFailed(runCtx context.Context, err error) (agent.Event, error) {
	if runCtx.Err() != nil {
		return agent.Event{Kind: agent.EventDone, Reason: session.ReasonAborted}, context.Cause(runCtx)
	}
	return agent.Event{Kind: agent.EventDone, Reason: ReasonFailed, Err: err}, err
}

// drive runs Drive until a run ends with no message waiting, or stops.
func (rs *Runs[K]) drive(runCtx context.Context, key K, c *conversation, run *Run, sess *session.Session) {
	ctx, stopWatching := runCtx, context.CancelFunc(func() { /* no WatchAbort, no watcher to stop */ })
	if rs.WatchAbort != nil {
		interval := rs.WatchInterval
		if interval <= 0 {
			interval = DefaultWatchInterval
		}
		check := func(ctx context.Context) (string, bool) { return rs.WatchAbort(ctx, key) }
		ctx, stopWatching = WatchAbort(ctx, interval, check)
	}
	var delivered func([]Message)
	if rs.Delivered != nil {
		delivered = func(msgs []Message) { rs.Delivered(key, msgs) }
	}
	for {
		final := driveOnce(ctx, run.queue, sess, delivered)
		if rs.isOver(c, final, sess.State().Head) {
			stopWatching()
			rs.end(runCtx, key, c, run, final, true)
			return
		}
	}
}

// driveOnce ranges over Drive and returns its last Done, or a Done with
// ReasonFailed and the error it yielded.
func driveOnce(ctx context.Context, q *Queue, sess *session.Session, delivered func([]Message)) agent.Event {
	final := agent.Event{Kind: agent.EventDone, Reason: session.ReasonIdle}
	for ev, err := range Drive(ctx, q, sess, delivered) {
		if err != nil {
			return agent.Event{Kind: agent.EventDone, Reason: ReasonFailed, Err: err}
		}
		if ev.Kind == agent.EventDone {
			final = ev
		}
	}
	return final
}

// isOver reports whether the run ends after Drive ended with final, the
// session on head, and seals the queue if so. In the same step as the
// seal, so that a message pushed after Drive looked runs Drive again
// rather than wait for a run nobody starts.
func (rs *Runs[K]) isOver(c *conversation, final agent.Event, head string) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	switch final.Reason {
	case session.ReasonSuspended: // the messages wait for the next run, on this branch
		c.queue.Seal()
		c.head = head
		return true
	case session.ReasonAborted, session.ReasonError, ReasonFailed:
		c.queue.Seal()
		c.queue.Clear()
		return true
	}
	return c.queue.SealIfEmpty()
}

// end unregisters run, after Ended if isOpened, then closes its Hub with
// final: waiters on the Hub find the next run free to start.
func (rs *Runs[K]) end(runCtx context.Context, key K, c *conversation, run *Run, final agent.Event, isOpened bool) {
	if isOpened && rs.Ended != nil {
		rs.Ended(context.WithoutCancel(runCtx), key, run, final)
	}
	rs.mu.Lock()
	c.run = nil
	rs.forgetIfIdleLocked(key, c)
	rs.mu.Unlock()
	run.cancel(nil)
	run.hub.Close(final)
}

// forgetIfIdleLocked forgets c once it has neither a run nor messages.
func (rs *Runs[K]) forgetIfIdleLocked(key K, c *conversation) {
	isIdle := c.run == nil && c.queue.Len() == 0
	if isIdle && rs.conversations[key] == c {
		delete(rs.conversations, key)
	}
}

// Current returns key's run: opening, taking messages or ending; nil
// without one.
func (rs *Runs[K]) Current(key K) *Run {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if c := rs.conversations[key]; c != nil {
		return c.run
	}
	return nil
}

// Queue returns the Queue of key's messages: its run's, or the one holding
// the messages a suspended run left; nil without either. List, edit and
// withdraw messages with it; push them with Push. As with Run.Queue, do not
// seal, reopen, flush or restore it.
func (rs *Runs[K]) Queue(key K) *Queue {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if c := rs.conversations[key]; c != nil {
		return c.queue
	}
	return nil
}

// Drop drops the messages waiting for key unless a run takes them: left by
// a suspended run, or by a run that is ending. Call it when the
// conversation moves to another branch, as they were sent for the branch
// it leaves.
func (rs *Runs[K]) Drop(key K) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	c := rs.conversations[key]
	if c == nil || !c.queue.isSealedNow() {
		return
	}
	c.queue.Clear()
	rs.forgetIfIdleLocked(key, c)
}

// Stop aborts key's run, if any, with session.AbortError{Reason: reason},
// and waits until it has ended or ctx is done. The messages waiting for
// key are dropped; Push and Start wait for the run to end, then start the
// next.
func (rs *Runs[K]) Stop(ctx context.Context, key K, reason string) error {
	rs.mu.Lock()
	c := rs.conversations[key]
	if c == nil {
		rs.mu.Unlock()
		return nil
	}
	c.queue.Seal()
	c.queue.Clear()
	run := c.run
	if run == nil {
		rs.forgetIfIdleLocked(key, c)
		rs.mu.Unlock()
		return nil
	}
	run.cancel(session.AbortError{Reason: reason})
	rs.mu.Unlock()
	select {
	case <-run.hub.Done():
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// Close refuses new runs (Push and Start return ErrClosed), aborts the
// runs in progress, and waits until they have ended, Ended included, or
// ctx is done.
func (rs *Runs[K]) Close(ctx context.Context) error {
	rs.mu.Lock()
	rs.isClosed = true
	var runs []*Run
	for _, c := range rs.conversations {
		if c.run != nil {
			c.run.cancel(session.AbortError{Reason: "closed"})
			runs = append(runs, c.run)
		}
	}
	rs.mu.Unlock()
	for _, run := range runs {
		select {
		case <-run.hub.Done():
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	return nil
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
