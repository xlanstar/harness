package steer_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/xlanstar/harness/agent"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/steer"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
)

func TestWatchAbort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := &steer.Queue{}
		sess := open(t, memstore.New(), agentExt(Script(Hang())), q)
		push(t, q, msg("u", "go", session.ModePrompt))
		var isRequested atomic.Bool // set by "another instance"
		var checks atomic.Int64
		ctx, stop := steer.WatchAbort(t.Context(), time.Second, func(context.Context) (string, bool) {
			checks.Add(1)
			return "stopped elsewhere", isRequested.Load()
		})
		defer stop()
		var last agent.Event
		for ev, err := range steer.Drive(ctx, q, sess, nil) {
			if err != nil {
				t.Fatal(err)
			}
			if ev.Kind == agent.EventIterationStart {
				isRequested.Store(true)
			}
			last = ev
		}
		outcome, ok := sess.State().Outcome()
		if last.Reason != session.ReasonAborted || !ok || outcome.Error != "aborted: stopped elsewhere" {
			t.Fatalf("last %+v, outcome %+v; want aborted with the reason", last, outcome)
		}
		polled := checks.Load()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if checks.Load() != polled {
			t.Fatal("check called after it reported an abort")
		}
	})
}

func TestWatchAbortStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var checks atomic.Int64
		ctx, stop := steer.WatchAbort(t.Context(), time.Second, func(context.Context) (string, bool) {
			checks.Add(1)
			return "", false
		})
		time.Sleep(2*time.Second + time.Millisecond)
		synctest.Wait()
		if got := checks.Load(); got != 2 {
			t.Fatalf("checked %d times in 2 intervals, want 2", got)
		}
		stop()
		<-ctx.Done()
		if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
			t.Fatalf("cause after stop = %v, want context.Canceled", cause)
		}
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if got := checks.Load(); got != 2 {
			t.Fatalf("checked %d times, want no check after stop", got)
		}
	})
}
