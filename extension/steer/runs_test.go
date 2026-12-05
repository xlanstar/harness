package steer_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/live"
	"github.com/xlanstar/harness/extension/steer"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
)

// runsFixture is a Runs over a memstore per key, recording what its hooks
// saw. The tests run in synctest bubbles, which fail on a goroutine left
// behind.
type runsFixture struct {
	runs *steer.Runs[string]

	mu        sync.Mutex
	stores    map[string]*failingStore
	opened    []*steer.Run
	sessions  []*session.Session
	ended     []agent.Event
	endedRuns []*steer.Run
	delivered []string
	openErr   error
	openHead  string // the head Open opens at
	onEnded   func() // called in Ended, before it records
}

func newRunsFixture(m ai.ChatModel, exts ...session.Extension) *runsFixture {
	f := &runsFixture{stores: map[string]*failingStore{}}
	f.runs = &steer.Runs[string]{
		Open: func(ctx context.Context, key string, run *steer.Run) (*session.Session, error) {
			f.mu.Lock()
			f.opened = append(f.opened, run)
			openErr, head := f.openErr, f.openHead
			f.mu.Unlock()
			if openErr != nil {
				return nil, openErr
			}
			bridge := &live.Bridge{
				Publish: run.Hub().Publish,
				Filter:  func(ev agent.Event) bool { return ev.Kind != agent.EventDone },
			}
			all := slices.Concat([]session.Extension{agentExt(m)}, exts, []session.Extension{run.Queue(), bridge})
			sess, err := session.Open(ctx, f.store(key), head, all...)
			if err == nil {
				f.mu.Lock()
				f.sessions = append(f.sessions, sess)
				f.mu.Unlock()
			}
			return sess, err
		},
		Ended: func(_ context.Context, _ string, run *steer.Run, final agent.Event) {
			if f.onEnded != nil {
				f.onEnded()
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			f.ended = append(f.ended, final)
			f.endedRuns = append(f.endedRuns, run)
		},
		Delivered: func(_ string, msgs []steer.Message) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.delivered = append(f.delivered, ids(msgs)...)
		},
	}
	return f
}

func (f *runsFixture) store(key string) *failingStore {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.stores[key]
	if st == nil {
		st = &failingStore{Store: memstore.New()}
		f.stores[key] = st
	}
	return st
}

// failingStore fails every Append once err is set.
type failingStore struct {
	*memstore.Store

	mu  sync.Mutex
	err error
}

func (s *failingStore) Append(ctx context.Context, step session.Step) error {
	s.mu.Lock()
	err := s.err
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.Store.Append(ctx, step)
}

func (s *failingStore) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func (f *runsFixture) push(t *testing.T, key string, m steer.Message) {
	t.Helper()
	if err := f.runs.Push(t.Context(), key, m); err != nil {
		t.Fatal(err)
	}
}

// run returns the i-th run opened.
func (f *runsFixture) run(i int) *steer.Run {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opened[i]
}

func (f *runsFixture) openCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.opened)
}

func (f *runsFixture) firstSession() *session.Session {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessions[0]
}

func (f *runsFixture) deliveredIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.delivered)
}

// reasons returns the reasons of the final events Ended got.
func (f *runsFixture) reasons() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var reasons []string
	for _, ev := range f.ended {
		reasons = append(reasons, ev.Reason)
	}
	return reasons
}

// transcript returns the conversation of "c" on the last step written.
func (f *runsFixture) transcript(t *testing.T) string {
	t.Helper()
	path, err := f.store("c").Path(t.Context(), session.Latest)
	if err != nil {
		t.Fatal(err)
	}
	return transcript(session.Project(path, session.Defaults{}))
}

// wait waits for the end of the i-th run opened and returns its final
// event.
func (f *runsFixture) wait(i int) agent.Event {
	run := f.run(i)
	<-run.Hub().Done()
	final, _ := run.Hub().Final()
	return final
}

func TestRunsPush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRunsFixture(Script(Reply("hi")))
		f.push(t, "c", msg("u", "hello", session.ModePrompt))
		if final := f.wait(0); final.Kind != agent.EventDone || final.Reason != agent.ReasonStop || final.Text != "hi" {
			t.Fatalf("final %+v, want the Done of the reply", final)
		}
		if got := f.reasons(); !slices.Equal(got, []string{agent.ReasonStop}) {
			t.Fatalf("Ended got %v, want one stop", got)
		}
		if f.endedRuns[0] != f.run(0) {
			t.Fatal("Ended got another run than the one Open opened")
		}
		if f.runs.Current("c") != nil || f.runs.Queue("c") != nil {
			t.Fatal("the conversation is still registered after its run ended")
		}
		if got, want := f.transcript(t), "user:hello\nassistant:hi"; got != want {
			t.Fatalf("transcript:\n%s\nwant:\n%s", got, want)
		}
	})
}

// TestRunsPushJoinsRun pushes while the reply streams: the run in progress
// answers the message, and a client joining then gets the reply so far.
func TestRunsPushJoinsRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		f := newRunsFixture(Script(Gate(release, Reply("first")), Reply("second")))
		f.push(t, "c", msg("u", "go", session.ModePrompt))
		synctest.Wait()
		f.push(t, "c", msg("f", "more", session.ModeFollowUp))
		if got := ids(f.runs.Queue("c").Pending()); !slices.Equal(got, []string{"f"}) {
			t.Fatalf("Pending = %v, want f", got)
		}
		time.Sleep(live.DefaultWindow + time.Millisecond) // the Bridge publishes the first delta
		synctest.Wait()
		snapshot, events, unsubscribe := f.runs.Current("c").Hub().Subscribe()
		defer unsubscribe()
		if snapshot == "" {
			t.Fatal("no snapshot of the reply in progress")
		}
		close(release)
		var last agent.Event
		for ev := range events {
			last = ev
		}
		if last.Kind != agent.EventDone || last.Text != "second" {
			t.Fatalf("the stream ended with %+v, want the final Done", last)
		}
		if f.openCount() != 1 || !slices.Equal(f.reasons(), []string{agent.ReasonStop}) {
			t.Fatalf("%d runs, Ended got %v; want one run", f.openCount(), f.reasons())
		}
		if got := f.deliveredIDs(); !slices.Equal(got, []string{"f"}) {
			t.Fatalf("Delivered got %v, want f", got)
		}
		if got, want := f.transcript(t), "user:go\nassistant:first\nuser:more\nassistant:second"; got != want {
			t.Fatalf("transcript:\n%s\nwant:\n%s", got, want)
		}
	})
}

// TestRunsPushConcurrent pushes from many goroutines with no run: one run
// starts, and answers them all.
func TestRunsPushConcurrent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		f := newRunsFixture(Script(Gate(release, Reply("first")), Reply("rest")))
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				if err := f.runs.Push(t.Context(), "c", msg(strconv.Itoa(i), "m", session.ModeFollowUp)); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		close(release)
		f.wait(0)
		if f.openCount() != 1 {
			t.Fatalf("%d runs opened, want 1", f.openCount())
		}
		var sent int
		for _, m := range f.firstSession().State().Messages {
			if m.Role == ai.RoleUser {
				sent++
			}
		}
		if sent != 8 {
			t.Fatalf("%d messages in the conversation, want 8:\n%s", sent, f.transcript(t))
		}
	})
}

// TestRunsPushWaitsForEndingRun pushes while a run ends: Push waits for
// it, then starts the next run.
func TestRunsPushWaitsForEndingRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		releaseEnded := make(chan struct{})
		f := newRunsFixture(Script(Reply("first"), Reply("second")))
		isFirst := true
		f.onEnded = func() {
			if isFirst {
				isFirst = false
				<-releaseEnded
			}
		}
		f.push(t, "c", msg("u", "go", session.ModePrompt))
		synctest.Wait() // in Ended
		pushed := make(chan error, 1)
		go func() { pushed <- f.runs.Push(t.Context(), "c", msg("late", "again", session.ModeFollowUp)) }()
		synctest.Wait()
		select {
		case err := <-pushed:
			t.Fatalf("Push returned %v while the run was ending", err)
		default:
		}
		close(releaseEnded)
		if err := <-pushed; err != nil {
			t.Fatal(err)
		}
		f.wait(1)
		if got, want := f.transcript(t), "user:go\nassistant:first\nuser:again\nassistant:second"; got != want {
			t.Fatalf("transcript:\n%s\nwant:\n%s", got, want)
		}
	})
}

// TestRunsSuspended keeps the messages a suspended run left for the next
// run, which a Resume starts; Start refuses while a run takes messages.
func TestRunsSuspended(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		m := Script(Gate(release, Calls("", Call("c1", "work", `{}`))), Reply("done"))
		f := newRunsFixture(m, suspendGate, ext(func(b *session.Builder) error {
			b.AddTool(work(func() {}))
			return nil
		}))
		f.push(t, "c", msg("u", "go", session.ModePrompt))
		synctest.Wait()
		resume := func(ctx context.Context, sess *session.Session) error {
			return sess.Do(ctx, session.Resume{CallID: "c1"})
		}
		if err := f.runs.Start(t.Context(), "c", resume); !errors.Is(err, session.ErrRunning) {
			t.Fatalf("Start during a run: %v, want ErrRunning", err)
		}
		f.push(t, "c", msg("s", "steer", session.ModeSteer))
		close(release)
		if final := f.wait(0); final.Reason != session.ReasonSuspended {
			t.Fatalf("final %+v, want suspended", final)
		}
		if got := ids(f.runs.Queue("c").Pending()); !slices.Equal(got, []string{"s"}) {
			t.Fatalf("Pending after the suspended run = %v, want s kept", got)
		}
		if err := f.runs.Push(t.Context(), "c", msg("p", "prompt", session.ModePrompt)); !errors.Is(err, session.ErrPending) {
			t.Fatalf("Push while a call waits: %v, want ErrPending", err)
		}
		if final := f.wait(1); final.Reason != steer.ReasonFailed || !errors.Is(final.Err, session.ErrPending) {
			t.Fatalf("final %+v of the refused Push, want ReasonFailed with ErrPending", final)
		}
		if got := ids(f.runs.Queue("c").Pending()); !slices.Equal(got, []string{"s"}) {
			t.Fatalf("Pending after the refused Push = %v, want s kept", got)
		}
		if err := f.runs.Start(t.Context(), "c", resume); err != nil {
			t.Fatal(err)
		}
		if final := f.wait(2); final.Reason != agent.ReasonStop {
			t.Fatalf("final %+v after Resume, want stop", final)
		}
		want := "user:go\nassistant:\ntool:worked\nuser:steer\nassistant:done"
		if got := f.transcript(t); got != want {
			t.Fatalf("transcript:\n%s\nwant:\n%s", got, want)
		}
		wantReasons := []string{session.ReasonSuspended, steer.ReasonFailed, agent.ReasonStop}
		if got := f.reasons(); !slices.Equal(got, wantReasons) {
			t.Fatalf("Ended got %v, want %v", got, wantReasons)
		}
	})
}

// TestRunsKeptForBranch drops the messages a suspended run left once the
// conversation is on another branch: when the next run opens elsewhere, and
// with Drop.
func TestRunsKeptForBranch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		m := Script(Gate(release, Calls("", Call("c1", "work", `{}`))), Reply("other branch"))
		m.ByCall = true
		f := newRunsFixture(m, suspendGate, ext(func(b *session.Builder) error {
			b.AddTool(work(func() {}))
			return nil
		}))
		f.push(t, "c", msg("u", "go", session.ModePrompt))
		synctest.Wait()
		f.push(t, "c", msg("s", "steer", session.ModeSteer))
		close(release)
		f.wait(0)
		path, err := f.store("c").Path(t.Context(), session.Latest)
		if err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		f.openHead = path[0].ID // the user message, before the call
		f.mu.Unlock()
		f.push(t, "c", msg("v2", "instead", session.ModePrompt))
		f.wait(1)
		if got, want := f.transcript(t), "user:go\nuser:instead\nassistant:other branch"; got != want {
			t.Fatalf("transcript:\n%s\nwant:\n%s", got, want)
		}
		if f.runs.Queue("c") != nil {
			t.Fatal("the messages of the branch left are still kept")
		}
	})
}

func TestRunsDrop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		m := Script(Gate(release, Calls("", Call("c1", "work", `{}`))))
		f := newRunsFixture(m, suspendGate, ext(func(b *session.Builder) error {
			b.AddTool(work(func() {}))
			return nil
		}))
		f.push(t, "c", msg("u", "go", session.ModePrompt))
		synctest.Wait()
		f.push(t, "c", msg("s", "steer", session.ModeSteer))
		f.runs.Drop("c") // the run takes messages: kept
		if q := f.runs.Queue("c"); q == nil || q.Len() != 1 {
			t.Fatal("Drop removed the messages of a run in progress")
		}
		close(release)
		f.wait(0)
		f.runs.Drop("c")
		if f.runs.Queue("c") != nil {
			t.Fatal("the messages left by the suspended run are still kept after Drop")
		}
	})
}

// TestRunsStop stops a run: the messages waiting are dropped, and a Push
// meanwhile starts the next run once it ended.
func TestRunsStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := Script(Hang(), Reply("again"))
		m.ByCall = true
		f := newRunsFixture(m)
		f.push(t, "c", msg("u", "go", session.ModePrompt))
		synctest.Wait()
		f.push(t, "c", msg("f", "dropped", session.ModeFollowUp))
		if err := f.runs.Stop(t.Context(), "c", "stopped by the user"); err != nil {
			t.Fatal(err)
		}
		if final := f.wait(0); final.Reason != session.ReasonAborted {
			t.Fatalf("final %+v, want aborted", final)
		}
		outcome, _ := f.firstSession().State().Outcome()
		if outcome.Error != "aborted: stopped by the user" || f.runs.Queue("c") != nil {
			t.Fatalf("outcome %+v, queue %v; want aborted with the reason and the follow-up dropped", outcome, f.runs.Queue("c"))
		}
		if err := f.runs.Stop(t.Context(), "c", "again"); err != nil {
			t.Fatalf("Stop without a run: %v", err)
		}
		f.push(t, "c", msg("n", "next", session.ModePrompt))
		f.wait(1)
		if got, want := f.transcript(t), "user:go\nuser:next\nassistant:again"; got != want {
			t.Fatalf("transcript:\n%s\nwant:\n%s", got, want)
		}
	})
}

// TestRunsStopWhileOpening stops a run whose Open has not returned: it
// ends without its input.
func TestRunsStopWhileOpening(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRunsFixture(Script(Reply("never")))
		opening := make(chan struct{})
		open := f.runs.Open
		f.runs.Open = func(ctx context.Context, key string, run *steer.Run) (*session.Session, error) {
			<-opening
			return open(ctx, key, run)
		}
		pushed := make(chan error, 1)
		go func() { pushed <- f.runs.Push(t.Context(), "c", msg("u", "go", session.ModePrompt)) }()
		synctest.Wait()
		stopped := make(chan error, 1)
		go func() { stopped <- f.runs.Stop(t.Context(), "c", "stopped") }()
		synctest.Wait()
		close(opening)
		if err := <-pushed; !errors.As(err, new(session.AbortError)) {
			t.Fatalf("Push = %v, want the abort", err)
		}
		if err := <-stopped; err != nil {
			t.Fatal(err)
		}
		if got := f.transcript(t); got != "" {
			t.Fatalf("transcript %q, want nothing written", got)
		}
		if got := f.reasons(); !slices.Equal(got, []string{session.ReasonAborted}) {
			t.Fatalf("Ended got %v, want aborted", got)
		}
	})
}

func TestRunsOpenFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRunsFixture(Script(Reply("hi")))
		busy := errors.New("busy")
		f.openErr = busy
		if err := f.runs.Push(t.Context(), "c", msg("u", "go", session.ModePrompt)); !errors.Is(err, busy) {
			t.Fatalf("Push = %v, want Open's error", err)
		}
		if final := f.wait(0); final.Reason != steer.ReasonFailed || !errors.Is(final.Err, busy) || len(f.reasons()) != 0 {
			t.Fatalf("final %+v, Ended got %v; want ReasonFailed with Open's error and no Ended", final, f.reasons())
		}
		f.mu.Lock()
		f.openErr = nil
		f.mu.Unlock()
		f.push(t, "c", msg("u", "go", session.ModePrompt))
		f.wait(1)
		if got, want := f.transcript(t), "user:go\nassistant:hi"; got != want {
			t.Fatalf("transcript:\n%s\nwant:\n%s", got, want)
		}
	})
}

// TestRunsFailed fails a store write: the run ends with ReasonFailed and
// the error, dropping the messages waiting.
func TestRunsFailed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		f := newRunsFixture(Script(Gate(release, Reply("lost"))))
		f.push(t, "c", msg("u", "go", session.ModePrompt))
		synctest.Wait()
		f.push(t, "c", msg("f", "dropped", session.ModeFollowUp))
		f.store("c").fail(errors.New("disk full"))
		close(release)
		final := f.wait(0)
		if final.Reason != steer.ReasonFailed || !errors.As(final.Err, new(*session.StoreError)) {
			t.Fatalf("final %+v, want ReasonFailed with the store error", final)
		}
		if f.runs.Queue("c") != nil {
			t.Fatal("the messages of a failed run are kept")
		}
	})
}

func TestRunsMaxDuration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRunsFixture(Script(Hang()))
		f.runs.MaxDuration = time.Minute
		f.push(t, "c", msg("u", "go", session.ModePrompt))
		time.Sleep(time.Minute - time.Nanosecond)
		synctest.Wait()
		if f.runs.Current("c") == nil {
			t.Fatal("the run ended before MaxDuration")
		}
		if final := f.wait(0); final.Reason != session.ReasonAborted {
			t.Fatalf("final %+v, want aborted", final)
		}
		outcome, _ := f.firstSession().State().Outcome()
		if outcome.Error != "aborted: the run took longer than 1m0s" {
			t.Fatalf("outcome %+v, want aborted for the duration", outcome)
		}
	})
}

func TestRunsWatchAbort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRunsFixture(Script(Hang()))
		var mu sync.Mutex
		isRequested := map[string]bool{}
		f.runs.WatchAbort = func(_ context.Context, key string) (string, bool) {
			mu.Lock()
			defer mu.Unlock()
			return "stopped elsewhere", isRequested[key]
		}
		f.push(t, "c", msg("u", "go", session.ModePrompt))
		time.Sleep(time.Minute)
		synctest.Wait()
		if f.runs.Current("c") == nil {
			t.Fatal("the run ended without a stop requested")
		}
		mu.Lock()
		isRequested["c"] = true
		mu.Unlock()
		f.wait(0)
		outcome, _ := f.firstSession().State().Outcome()
		if outcome.Error != "aborted: stopped elsewhere" {
			t.Fatalf("outcome %+v, want aborted with the reason", outcome)
		}
	})
}

func TestRunsClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRunsFixture(Script(Hang()))
		f.push(t, "a", msg("u", "go", session.ModePrompt))
		f.push(t, "b", msg("u", "go", session.ModePrompt))
		if err := f.runs.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := f.reasons(); !slices.Equal(got, []string{session.ReasonAborted, session.ReasonAborted}) {
			t.Fatalf("Ended got %v, want both runs aborted before Close returned", got)
		}
		if err := f.runs.Push(t.Context(), "a", msg("u2", "more", session.ModePrompt)); !errors.Is(err, steer.ErrClosed) {
			t.Fatalf("Push after Close: %v, want ErrClosed", err)
		}
		if err := f.runs.Start(t.Context(), "a", sendInput("u2", "more")); !errors.Is(err, steer.ErrClosed) {
			t.Fatalf("Start after Close: %v, want ErrClosed", err)
		}
	})
}

// sendInput is a Start input sending a user message.
func sendInput(id, text string) func(context.Context, *session.Session) error {
	return func(ctx context.Context, sess *session.Session) error {
		return sess.Do(ctx, session.Send{ID: id, Msg: ai.UserText(text)})
	}
}

func TestRunsStartWithoutInput(t *testing.T) {
	f := newRunsFixture(Script())
	if err := f.runs.Start(t.Context(), "c", nil); err == nil {
		t.Fatal("Start without an input succeeded")
	}
	if f.openCount() != 0 {
		t.Fatal("Start without an input opened a run")
	}
}

// TestRunsStartWaitsForEndingRun starts while a run ends: Start waits for
// it, then starts the next run rather than return ErrRunning.
func TestRunsStartWaitsForEndingRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		releaseEnded := make(chan struct{})
		f := newRunsFixture(Script(Reply("first"), Reply("second")))
		isFirst := true
		f.onEnded = func() {
			if isFirst {
				isFirst = false
				<-releaseEnded
			}
		}
		f.push(t, "c", msg("u", "go", session.ModePrompt))
		synctest.Wait() // in Ended
		started := make(chan error, 1)
		go func() { started <- f.runs.Start(t.Context(), "c", sendInput("late", "again")) }()
		synctest.Wait()
		select {
		case err := <-started:
			t.Fatalf("Start returned %v while the run was ending", err)
		default:
		}
		close(releaseEnded)
		if err := <-started; err != nil {
			t.Fatal(err)
		}
		f.wait(1)
		if got, want := f.transcript(t), "user:go\nassistant:first\nuser:again\nassistant:second"; got != want {
			t.Fatalf("transcript:\n%s\nwant:\n%s", got, want)
		}
	})
}

// TestRunsStartInputFails starts a run whose input fails: Start returns
// the error, and a client following the run sees it in the final event.
func TestRunsStartInputFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRunsFixture(Script(Reply("never")))
		refused := errors.New("refused")
		var events <-chan agent.Event
		input := func(context.Context, *session.Session) error {
			_, events, _ = f.runs.Current("c").Hub().Subscribe()
			return refused
		}
		if err := f.runs.Start(t.Context(), "c", input); !errors.Is(err, refused) {
			t.Fatalf("Start = %v, want the input's error", err)
		}
		var finalSeen agent.Event
		for ev := range events {
			finalSeen = ev
		}
		if finalSeen.Reason != steer.ReasonFailed || !errors.Is(finalSeen.Err, refused) {
			t.Fatalf("the subscriber's final event %+v, want ReasonFailed with the input's error", finalSeen)
		}
		if got := f.reasons(); !slices.Equal(got, []string{steer.ReasonFailed}) {
			t.Fatalf("Ended got %v, want failed", got)
		}
		if f.runs.Current("c") != nil {
			t.Fatal("the failed run is still registered")
		}
	})
}

// TestRunsOpenPanics panics in Open: Push returns it as an error, the run
// ends with ReasonFailed, and the next Push starts a run.
func TestRunsOpenPanics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRunsFixture(Script(Reply("hi")))
		open := f.runs.Open
		var panicked *steer.Run
		f.runs.Open = func(ctx context.Context, key string, run *steer.Run) (*session.Session, error) {
			if panicked == nil {
				panicked = run
				panic("broken")
			}
			return open(ctx, key, run)
		}
		if err := f.runs.Push(t.Context(), "c", msg("u", "go", session.ModePrompt)); err == nil {
			t.Fatal("Push succeeded with a panicking Open")
		}
		if final, _ := panicked.Hub().Final(); final.Reason != steer.ReasonFailed || final.Err == nil {
			t.Fatalf("final %+v, want ReasonFailed with the panic", final)
		}
		if f.runs.Current("c") != nil {
			t.Fatal("the run that panicked is still registered")
		}
		f.push(t, "c", msg("u", "go", session.ModePrompt))
		if final := f.wait(0); final.Reason != agent.ReasonStop {
			t.Fatalf("final %+v, want the reply of the next run", final)
		}
		if got := f.reasons(); !slices.Equal(got, []string{agent.ReasonStop}) {
			t.Fatalf("Ended got %v, want only the next run's stop", got)
		}
	})
}

// TestRunsCloseWhileOpening closes while Open waits: its ctx is cancelled,
// and Close returns once the run ended.
func TestRunsCloseWhileOpening(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRunsFixture(Script(Reply("never")))
		f.runs.Open = func(ctx context.Context, _ string, _ *steer.Run) (*session.Session, error) {
			<-ctx.Done() // a lease that never frees
			return nil, context.Cause(ctx)
		}
		pushed := make(chan error, 1)
		go func() { pushed <- f.runs.Push(t.Context(), "c", msg("u", "go", session.ModePrompt)) }()
		synctest.Wait()
		run := f.runs.Current("c")
		if err := f.runs.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := <-pushed; !errors.As(err, new(session.AbortError)) {
			t.Fatalf("Push = %v, want the abort of Close", err)
		}
		if final, _ := run.Hub().Final(); final.Reason != session.ReasonAborted {
			t.Fatalf("final %+v, want aborted", final)
		}
		if len(f.reasons()) != 0 {
			t.Fatalf("Ended got %v for a run whose Open failed", f.reasons())
		}
	})
}

// TestRunsStopAndCloseGiveUp waits for a run that does not end: Stop and
// Close return when their ctx is done.
func TestRunsStopAndCloseGiveUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		releaseEnded := make(chan struct{})
		f := newRunsFixture(Script(Hang()))
		f.onEnded = func() { <-releaseEnded }
		f.push(t, "c", msg("u", "go", session.ModePrompt))
		synctest.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := f.runs.Stop(ctx, "c", "stopped"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Stop = %v, want the deadline", err)
		}
		ctx, cancel = context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := f.runs.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Close = %v, want the deadline", err)
		}
		close(releaseEnded)
		if final := f.wait(0); final.Reason != session.ReasonAborted {
			t.Fatalf("final %+v, want aborted", final)
		}
	})
}
