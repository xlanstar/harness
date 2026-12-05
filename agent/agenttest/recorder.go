// Package agenttest provides a recording agent.CommitFunc for testing turn
// executors and the Loop contract (docs/design.md §10.1) without package
// session: it keeps every fact in order with the state of ctx at its call,
// returns deterministic IDs, and can fail a chosen commit or act on a
// chosen fact.
package agenttest

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"

	"github.com/xlanstar/harness/agent"
)

// ErrCommitFailed is returned by Recorder.Commit from its FailAt-th call on.
var ErrCommitFailed = errors.New("agenttest: commit failed")

// Commit is one call of Recorder.Commit.
type Commit struct {
	Fact agent.Fact
	// CtxErr is ctx.Err() as Commit was called: non-nil for a fact the Loop
	// records after the run was cancelled (Loop contract item 2).
	CtxErr error
	ID     string // returned; empty when Err is set
	Err    error  // returned
}

// Recorder records facts in memory; its Commit method is an
// agent.CommitFunc. The n-th call, counting from 1, returns the ID "s<n>",
// so IDs are deterministic and distinct. The zero value records every fact.
//
// A Recorder is safe for concurrent use. It therefore does not detect
// overlapping calls: the Loop never makes them (Loop contract item 2).
type Recorder struct {
	// FailAt, if positive, makes the FailAt-th call and every later one
	// return ErrCommitFailed without recording the fact, as a backend that
	// went down would; 0 never fails.
	FailAt int
	// OnCommit, if set, is called with the fact of every call, after CtxErr
	// is taken and before the call is recorded or returns: for example to
	// cancel the run at a chosen fact. It runs on the goroutine calling
	// Commit.
	OnCommit func(agent.Fact)

	mu      sync.Mutex
	commits []Commit
}

// Commit implements agent.CommitFunc.
func (r *Recorder) Commit(ctx context.Context, f agent.Fact) (string, error) {
	ctxErr := ctx.Err()
	if r.OnCommit != nil {
		r.OnCommit(f)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(r.commits) + 1
	c := Commit{Fact: f, CtxErr: ctxErr}
	if r.FailAt > 0 && n >= r.FailAt {
		c.Err = ErrCommitFailed
	} else {
		c.ID = "s" + strconv.Itoa(n)
	}
	r.commits = append(r.commits, c)
	return c.ID, c.Err
}

// Commits returns every call so far, failed ones included, in call order.
func (r *Recorder) Commits() []Commit {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Commit(nil), r.commits...)
}

// Facts returns the facts recorded so far (those of the calls that did not
// fail), in call order.
func (r *Recorder) Facts() []agent.Fact {
	r.mu.Lock()
	defer r.mu.Unlock()
	var facts []agent.Fact
	for _, c := range r.commits {
		if c.Err == nil {
			facts = append(facts, c.Fact)
		}
	}
	return facts
}

// Outline writes facts in a compact form to compare against: A for an
// assistant message, then S for ToolStarted, R for a tool result and P for
// Suspend, each followed by the call's Index; separated by spaces. A fact
// of no known kind is "?".
func Outline(facts []agent.Fact) string {
	words := make([]string, 0, len(facts))
	for _, f := range facts {
		words = append(words, outlineWord(f))
	}
	return strings.Join(words, " ")
}

func outlineWord(f agent.Fact) string {
	var letter string
	switch f.Kind {
	case agent.FactAssistant:
		return "A"
	case agent.FactToolStarted:
		letter = "S"
	case agent.FactToolResult:
		letter = "R"
	case agent.FactSuspend:
		letter = "P"
	default:
		return "?"
	}
	return letter + strconv.Itoa(f.Index)
}
