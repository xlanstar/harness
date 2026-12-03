package steer

import (
	"context"
	"time"

	"github.com/xlanstar/harness/session"
)

// WatchAbort returns a copy of ctx for Run or Drive that is cancelled with
// session.AbortError{Reason: reason} once check reports an abort, so that
// another process can stop a run: for example check reads a flag that a
// request on another instance of a server set in the database. The run
// then ends as with session.Abort; between the Runs of a Drive, the
// messages Flush writes are written all the same, and the next Run records
// the abort.
//
// check is called every interval (which must be positive) from a goroutine
// of its own, until it reports an abort or the returned context is done; it
// should return by then itself, as it gets that context. Its failures are its
// own to report: reporting none keeps the run going.
//
// Call stop when the run is over, as with context.WithCancel; it ends the
// polling.
func WatchAbort(
	ctx context.Context,
	interval time.Duration,
	check func(context.Context) (reason string, isAborted bool),
) (watched context.Context, stop context.CancelFunc) {
	watched, cancel := context.WithCancelCause(ctx)
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-watched.Done():
				return
			case <-ticker.C:
				if reason, isAborted := check(watched); isAborted {
					cancel(session.AbortError{Reason: reason})
					return
				}
			}
		}
	}()
	return watched, func() { cancel(nil) }
}
