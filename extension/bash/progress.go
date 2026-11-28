package bash

import (
	"sync"
	"time"
)

// progressInterval is the least time between two progress snapshots.
const progressInterval = 100 * time.Millisecond

// progress throttles the snapshots of a running command: a write sends one
// at once if the last is old enough, otherwise one when the interval ends,
// so the latest output is never held back for long.
type progress struct {
	send func()

	mu        sync.Mutex
	last      time.Time
	pending   *time.Timer // a snapshot due when the interval ends
	isStopped bool
}

// notify reports that the output changed.
func (p *progress) notify() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.isStopped || p.pending != nil {
		return
	}
	if wait := progressInterval - time.Since(p.last); wait > 0 {
		p.pending = time.AfterFunc(wait, p.fire)
		return
	}
	p.sendLocked()
}

func (p *progress) fire() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pending = nil
	if !p.isStopped {
		p.sendLocked()
	}
}

func (p *progress) sendLocked() {
	p.last = time.Now()
	p.send()
}

// stop cancels a pending snapshot. No snapshot is sent after it returns.
func (p *progress) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.isStopped = true
	if p.pending != nil {
		p.pending.Stop()
	}
}
