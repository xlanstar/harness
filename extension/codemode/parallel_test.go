package codemode_test

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/extension/codemode"
	"github.com/xlanstar/harness/session"
	. "github.com/xlanstar/harness/session/sessiontest"
)

// concurrency tracks how many callers are inside at once.
type concurrency struct{ cur, max atomic.Int64 }

func (c *concurrency) enter() int64 {
	n := c.cur.Add(1)
	storeMax(&c.max, n)
	return n
}

func (c *concurrency) exit() { c.cur.Add(-1) }

// storeMax raises v to n unless it is already at least n.
func storeMax(v *atomic.Int64, n int64) {
	for {
		m := v.Load()
		if n <= m || v.CompareAndSwap(m, n) {
			return
		}
	}
}

// TestNestedParallelism checks nested calls follow the batch rule: gates
// one at a time, a call that is not ReadOnly alone, ReadOnly ones together.
func TestNestedParallelism(t *testing.T) {
	var all, readers, gates concurrency
	var hasOverlapped atomic.Bool // a writer ran with another call
	tool := func(name string, isReadOnly bool) Tool {
		return Tool{
			ToolSpec: agent.ToolSpec{Name: name, Annotations: agent.Annotations{ReadOnly: isReadOnly}},
			Fn: func(context.Context, json.RawMessage) agent.Result {
				if n := all.enter(); !isReadOnly && n > 1 {
					hasOverlapped.Store(true)
				}
				defer all.exit()
				if isReadOnly {
					readers.enter()
					defer readers.exit()
				}
				time.Sleep(20 * time.Millisecond)
				if !isReadOnly && all.cur.Load() > 1 {
					hasOverlapped.Store(true)
				}
				return agent.TextResult("ok")
			},
		}
	}
	gate := ext(func(b *session.Builder) error {
		b.AddTool(tool("write", false))
		b.AddTool(tool("look", true))
		b.ToolGate(func(_ context.Context, call agent.Call) agent.Verdict {
			if call.Name != codemode.ToolName {
				gates.enter()
				defer gates.exit()
				time.Sleep(5 * time.Millisecond)
			}
			return agent.Allow()
		})
		return nil
	})
	sess, _ := runScripts(t, []session.Extension{gate}, `await Promise.all([
  tools.look({}), tools.look({}), tools.write({}), tools.look({}),
  tools.write({}), tools.look({}), tools.look({}), tools.write({}),
]); return "done";`)
	if got := result(t, sess, 0).Text(); !strings.HasSuffix(got, "\ndone") {
		t.Fatalf("result = %q", got)
	}
	if hasOverlapped.Load() {
		t.Error("a call that is not ReadOnly ran together with another")
	}
	if n := gates.max.Load(); n != 1 {
		t.Errorf("gates ran %d at once, want 1", n)
	}
	if n := readers.max.Load(); n < 2 {
		t.Errorf("ReadOnly calls ran %d at once, want them together", n)
	}
}

// TestCallGoroutines checks a script issuing many calls without awaiting
// them does not start a goroutine per call.
func TestCallGoroutines(t *testing.T) {
	const calls = 2000
	base := runtime.NumGoroutine()
	var peak atomic.Int64
	tick := Tool{
		ToolSpec: agent.ToolSpec{Name: "tick", Annotations: agent.Annotations{ReadOnly: true}},
		Fn: func(context.Context, json.RawMessage) agent.Result {
			storeMax(&peak, int64(runtime.NumGoroutine()))
			time.Sleep(50 * time.Microsecond)
			return agent.TextResult("ok")
		},
	}
	extra := ext(func(b *session.Builder) error { b.AddTool(tick); return nil })
	sess, _ := runScripts(t, []session.Extension{extra}, fmt.Sprintf(`const all = [];
for (let i = 0; i < %d; i++) all.push(tools.tick({}));
await Promise.all(all); return "done";`, calls))
	if got := result(t, sess, 0).Text(); !strings.HasSuffix(got, "\ndone") {
		t.Fatalf("result = %q", got)
	}
	if above := peak.Load() - int64(base); above > 100 {
		t.Fatalf("%d goroutines above the baseline for %d calls", above, calls)
	}
}
