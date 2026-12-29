package steer

import (
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/xlanstar/harness/ai"
)

func testMessage(id string) Message { return Message{ID: id, Msg: ai.UserText(id)} }

func TestQueue_sealIfEmpty(t *testing.T) {
	push := func(t *testing.T, q *Queue, id string) {
		t.Helper()
		if err := q.Push(testMessage(id)); err != nil {
			t.Fatal(err)
		}
	}
	q := &Queue{}
	push(t, q, "a")
	if q.sealIfEmpty() {
		t.Fatal("sealIfEmpty = true with a message waiting")
	}
	push(t, q, "b") // not sealed
	q.Clear()
	if !q.sealIfEmpty() {
		t.Fatal("sealIfEmpty = false with nothing waiting")
	}
	if err := q.Push(testMessage("c")); !errors.Is(err, ErrSealed) {
		t.Fatalf("Push after sealIfEmpty: %v, want ErrSealed", err)
	}
	q.reopen()
	push(t, q, "c")
	q.seal()
	if err := q.Push(testMessage("d")); !errors.Is(err, ErrSealed) {
		t.Fatalf("Push after seal: %v, want ErrSealed", err)
	}
	if got := q.Pending(); len(got) != 1 || got[0].ID != "c" {
		t.Fatalf("Pending after seal = %v, want the message waiting before", got)
	}
}

// TestQueue_sealIfEmptyConcurrent seals while messages are pushed: every
// message Push took is either seen by the sealer or refused, none is left
// behind.
func TestQueue_sealIfEmptyConcurrent(t *testing.T) {
	const pushers, perPusher = 4, 200
	q := &Queue{}
	var accepted atomic.Int64
	var wg sync.WaitGroup
	for g := range pushers {
		wg.Go(func() {
			for i := range perPusher {
				err := q.Push(testMessage(strconv.Itoa(g) + "-" + strconv.Itoa(i)))
				if errors.Is(err, ErrSealed) {
					return
				}
				if err != nil {
					t.Error(err)
					return
				}
				accepted.Add(1)
			}
		})
	}
	var taken int
	for round := 0; ; round++ {
		if round > 10 && q.sealIfEmpty() {
			break
		}
		taken += len(q.Clear())
		if round > pushers*perPusher+10 {
			t.Fatalf("not sealed after %d rounds: pushers keep the queue full", round)
		}
	}
	wg.Wait()
	if int64(taken) != accepted.Load() || q.Len() != 0 {
		t.Fatalf("taken %d of %d accepted, %d left waiting", taken, accepted.Load(), q.Len())
	}
}
