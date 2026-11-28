// Package sessiontest provides harnesses for testing sessions and
// extensions: function tools, a store that crashes after N appends, and the
// recovery-equivalence check.
package sessiontest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/futurenestit/harness/agent"
	"github.com/futurenestit/harness/session"
	"github.com/futurenestit/harness/session/memstore"
)

// ErrCrash is returned by CrashStore once its limit is reached.
var ErrCrash = errors.New("sessiontest: simulated crash")

// CrashStore lets Limit appends through and then fails every later one,
// simulating a process that dies right after the Limit-th Append.
type CrashStore struct {
	session.Store
	Limit int

	mu       sync.Mutex
	appended int
}

// Append implements session.Store.
func (c *CrashStore) Append(ctx context.Context, s session.Step) error {
	c.mu.Lock()
	if c.appended >= c.Limit {
		c.mu.Unlock()
		return ErrCrash
	}
	c.appended++
	c.mu.Unlock()
	return c.Store.Append(ctx, s)
}

// Scenario is a reproducible conversation for CheckRecovery.
type Scenario struct {
	// Extensions returns fresh extensions for each Open. Models must be
	// deterministic and tools ReplaySafe for the comparison to be exact.
	Extensions func() []session.Extension
	// Seed steps are written to the store first (for example a Path that
	// ends suspended); crashes are only simulated after them.
	Seed []session.Step
	// Before, if set, runs on the first Open only, before Inputs: for
	// example a Checkout that forks the seeded conversation. It must not
	// write. Recovery reopens at the last step written, as an application
	// restarting does, so it checks that the branch written last is found.
	Before func(context.Context, *session.Session) error
	// Inputs are applied with Do before the first Run. Sends must carry an
	// ID so they are idempotent when re-applied after a crash; inputs that
	// fail when re-applied during recovery are assumed already applied.
	Inputs []session.Command
}

// Drain runs sess.Run to completion and returns the events and the first error.
func Drain(ctx context.Context, sess *session.Session) ([]agent.Event, error) {
	var events []agent.Event
	for ev, err := range sess.Run(ctx) {
		if err != nil {
			return events, err
		}
		events = append(events, ev)
	}
	return events, nil
}

// Snapshot is the comparable part of a State, as a string for diffing.
func Snapshot(st session.State) string {
	b, err := json.Marshal(struct {
		Head        string
		Messages    any
		Model       string
		Thinking    string
		Sections    any
		Tools       any
		Pending     any
		Usage       any
		Turn        any
		Settled     bool
		ToolResults any
	}{
		Head:        st.Head,
		Messages:    st.Messages,
		Model:       st.Model,
		Thinking:    string(st.Thinking),
		Sections:    st.Sections,
		Tools:       st.Tools,
		Pending:     st.Pending,
		Usage:       st.Usage,
		Turn:        st.Turn,
		Settled:     st.Settled,
		ToolResults: st.ToolResults(),
	})
	if err != nil {
		return "unencodable state: " + err.Error()
	}
	return string(b)
}

func runScenario(ctx context.Context, store session.Store, sc Scenario, isRecovering bool) error {
	sess, err := session.Open(ctx, store, "", sc.Extensions()...)
	if err != nil {
		return err
	}
	if sc.Before != nil && !isRecovering {
		if err := sc.Before(ctx, sess); err != nil {
			return err
		}
	}
	for _, input := range sc.Inputs {
		if err := sess.Do(ctx, input); err != nil && (!isRecovering || errors.Is(err, ErrCrash)) {
			return err
		}
	}
	events, err := Drain(ctx, sess)
	if err != nil && hasTurnFailed(events) {
		return nil // a model error ending the turn is an outcome, not a failure to record
	}
	return err
}

// hasTurnFailed reports whether the run ended with Done after a model error.
func hasTurnFailed(events []agent.Event) bool {
	if len(events) == 0 {
		return false
	}
	last := events[len(events)-1]
	return last.Kind == agent.Done && last.Reason == session.ReasonError
}

// CheckRecovery verifies recovery equivalence: interrupting after any
// Append and recovering (Open + re-apply inputs + Run) yields the same final
// Project(Path) as an uninterrupted run. A run whose turn ends with a model
// error (Done with session.ReasonError) counts as completed.
func CheckRecovery(t testing.TB, sc Scenario) {
	t.Helper()
	ctx := context.Background()
	newSeededStore := func() *memstore.Store {
		st := memstore.New()
		for _, s := range sc.Seed {
			if err := st.Append(ctx, s); err != nil {
				t.Fatalf("seed: %v", err)
			}
		}
		return st
	}
	baseline := newSeededStore()
	if err := runScenario(ctx, baseline, sc, false); err != nil {
		t.Fatalf("baseline run: %v", err)
	}
	want, err := reopenSnapshot(ctx, baseline, sc)
	if err != nil {
		t.Fatal(err)
	}
	total := baseline.Len() - len(sc.Seed)
	// With Limit = total every append goes through: there is no crash to recover from.
	for crashAfter := 1; crashAfter < total; crashAfter++ {
		store := newSeededStore()
		err := runScenario(ctx, &CrashStore{Store: store, Limit: crashAfter}, sc, false)
		if !errors.Is(err, ErrCrash) {
			t.Fatalf("crash after %d appends: expected a crash, got %v", crashAfter, err)
		}
		if err := runScenario(ctx, store, sc, true); err != nil {
			t.Fatalf("recovery after %d appends: %v", crashAfter, err)
		}
		got, err := reopenSnapshot(ctx, store, sc)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("crash after %d of %d appends: recovered state differs\n got: %s\nwant: %s",
				crashAfter, total, got, want)
		}
	}
}

func reopenSnapshot(ctx context.Context, store session.Store, sc Scenario) (string, error) {
	sess, err := session.Open(ctx, store, "", sc.Extensions()...)
	if err != nil {
		return "", fmt.Errorf("reopen: %w", err)
	}
	return Snapshot(sess.State()), nil
}
