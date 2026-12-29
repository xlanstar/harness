package steer_test

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/xlanstar/harness/agent"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/steer"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
)

// journal records the calls of a Queue, keeping its messages in the order
// they were added.
type journal struct {
	mu      sync.Mutex
	calls   []string
	kept    []steer.Message
	refused error
}

func (j *journal) Add(m steer.Message) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.refused != nil {
		return j.refused
	}
	j.calls = append(j.calls, "add "+m.ID)
	j.kept = append(j.kept, m)
	return nil
}

func (j *journal) Replace(m steer.Message) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.calls = append(j.calls, "replace "+m.ID)
	if i := slices.IndexFunc(j.kept, func(k steer.Message) bool { return k.ID == m.ID }); i >= 0 {
		j.kept[i] = m
	}
	return nil
}

func (j *journal) Remove(ids []string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.calls = append(j.calls, "remove "+strings.Join(ids, ","))
	j.kept = slices.DeleteFunc(j.kept, func(m steer.Message) bool { return slices.Contains(ids, m.ID) })
}

func (j *journal) take() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	calls := j.calls
	j.calls = nil
	return calls
}

func (j *journal) messages() []steer.Message {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.kept)
}

func TestQueueJournal(t *testing.T) {
	j := &journal{}
	q := &steer.Queue{Journal: j}
	push(t, q, msg("a", "a", session.ModeFollowUp), msg("b", "b", session.ModeFollowUp), msg("c", "c", session.ModeFollowUp))
	if err := q.Edit(msg("b", "b edited", session.ModeSteer)); err != nil {
		t.Fatal(err)
	}
	q.Withdraw("c")
	push(t, q, msg("a", "again", session.ModeFollowUp)) // waiting: ignored, not recorded
	j.refused = errors.New("disk full")
	if err := q.Push(msg("d", "d", session.ModeFollowUp)); !errors.Is(err, j.refused) || q.Len() != 2 {
		t.Fatalf("Push refused by the journal: %v, Len %d; want the error and no message added", err, q.Len())
	}
	j.refused = nil
	if got, want := j.take(), []string{"add a", "add b", "add c", "replace b", "remove c"}; !slices.Equal(got, want) {
		t.Fatalf("journal calls %q, want %q", got, want)
	}

	// Steered at the safe point of the first Run: removed once in the conversation.
	tool := work(func() { push(t, q, msg("s", "steer", session.ModeSteer)) })
	m := Script(Calls("", Call("c1", "work", `{}`)), Reply("done"))
	sess := open(t, memstore.New(), agentExt(m, tool), q)
	if got := flush(t, q, sess); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("Flush = %v", got)
	}
	var delivered []string
	for ev, err := range sess.Run(t.Context()) {
		if err != nil {
			t.Fatal(err)
		}
		if ev.Kind == agent.EventStepAppended {
			delivered = append(delivered, ids(q.Delivered(sess.State()))...)
		}
	}
	if !slices.Equal(delivered, []string{"s"}) {
		t.Fatalf("Delivered = %v, want s", delivered)
	}
	if got, want := j.take(), []string{"remove a,b", "add s", "remove s"}; !slices.Equal(got, want) {
		t.Fatalf("journal calls %q, want %q", got, want)
	}
	push(t, q, msg("x", "x", session.ModeFollowUp))
	q.Clear()
	if got, want := j.take(), []string{"add x", "remove x"}; !slices.Equal(got, want) {
		t.Fatalf("journal calls %q, want %q", got, want)
	}
}

// TestQueueRestore restarts with the messages a journal kept, one of them
// already in the conversation: it is not written twice.
func TestQueueRestore(t *testing.T) {
	store := memstore.New()
	j := &journal{}
	q := &steer.Queue{Journal: j}
	sess := open(t, store, agentExt(Script(Reply("first"), Reply("second"))), q)
	push(t, q, msg("a", "first", session.ModeFollowUp))
	flush(t, q, sess)
	run(t, sess)
	push(t, q, msg("b", "second", session.ModeFollowUp))
	// A crash before the journal removed a: it comes back.
	kept := append(j.messages(), msg("a", "first", session.ModeFollowUp))

	restarted := &steer.Queue{Journal: j}
	if err := restarted.Restore(kept); err != nil {
		t.Fatal(err)
	}
	if err := restarted.Restore(kept); err != nil { // waiting already: skipped
		t.Fatal(err)
	}
	if got, want := j.take(), []string{"add a", "remove a", "add b"}; !slices.Equal(got, want) {
		t.Fatalf("journal calls %q, want only those before the restart: %q", got, want)
	}
	sess = open(t, store, agentExt(Script(Reply("first"), Reply("second"))), restarted)
	if got := flush(t, restarted, sess); !slices.Equal(got, []string{"b", "a"}) {
		t.Fatalf("Flush = %v, want both delivered", got)
	}
	if ev := run(t, sess); ev.Reason != agent.ReasonStop {
		t.Fatalf("last event %+v", ev)
	}
	if got, want := transcript(sess.State()), "user:first\nassistant:first\nuser:second\nassistant:second"; got != want {
		t.Fatalf("transcript:\n%s\nwant:\n%s", got, want)
	}
	if err := restarted.Restore([]steer.Message{{ID: "bad"}}); err == nil {
		t.Fatal("Restore of an empty message: no error")
	}
}
