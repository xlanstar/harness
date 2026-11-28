package bash

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestProgress(t *testing.T) {
	var sent atomic.Int32
	p := &progress{send: func() { sent.Add(1) }}

	p.notify() // the first change is sent at once
	for range 100 {
		p.notify() // throttled into one trailing snapshot
	}
	if n := sent.Load(); n != 1 {
		t.Fatalf("sent %d snapshots at once, want 1", n)
	}
	time.Sleep(3 * progressInterval)
	if n := sent.Load(); n != 2 {
		t.Fatalf("sent %d snapshots, want the trailing one too", n)
	}

	p.notify()
	p.notify() // pending
	p.stop()
	time.Sleep(2 * progressInterval)
	p.notify()
	if n := sent.Load(); n != 3 {
		t.Fatalf("sent %d snapshots, want none after stop", n)
	}
}
