package agenttest_test

import (
	"context"
	"errors"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/agent/agenttest"
)

func TestRecorder_Commit(t *testing.T) {
	facts := []agent.Fact{
		{Kind: agent.FactAssistant},
		{Kind: agent.FactToolStarted, Index: 1},
		{Kind: agent.FactToolResult, Index: 1},
		{Kind: agent.FactSuspend, Index: 2},
	}
	tests := []struct {
		name          string
		failAt        int
		cancelAtIndex int // cancel ctx in OnCommit of the fact at this position; -1 never
		// expected
		ids       []string
		errs      []error
		cancelled []bool // CtxErr set
		outline   string // of Facts
	}{
		{
			name:          "records every fact",
			cancelAtIndex: -1,
			ids:           []string{"s1", "s2", "s3", "s4"},
			errs:          []error{nil, nil, nil, nil},
			cancelled:     []bool{false, false, false, false},
			outline:       "A S1 R1 P2",
		},
		{
			name:          "fails from FailAt on",
			failAt:        3,
			cancelAtIndex: -1,
			ids:           []string{"s1", "s2", "", ""},
			errs:          []error{nil, nil, agenttest.ErrCommitFailed, agenttest.ErrCommitFailed},
			cancelled:     []bool{false, false, false, false},
			outline:       "A S1",
		},
		{
			name:          "OnCommit cancels after ctx state is taken",
			cancelAtIndex: 1,
			ids:           []string{"s1", "s2", "s3", "s4"},
			errs:          []error{nil, nil, nil, nil},
			cancelled:     []bool{false, false, true, true},
			outline:       "A S1 R1 P2",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			position := 0
			rec := &agenttest.Recorder{
				FailAt: tt.failAt,
				OnCommit: func(agent.Fact) {
					if position == tt.cancelAtIndex {
						cancel()
					}
					position++
				},
			}
			var commit agent.CommitFunc = rec.Commit

			for i, f := range facts {
				id, err := commit(ctx, f)
				if id != tt.ids[i] || !errors.Is(err, tt.errs[i]) {
					t.Errorf("commit %d = %q, %v; want %q, %v", i, id, err, tt.ids[i], tt.errs[i])
				}
			}

			commits := rec.Commits()
			if len(commits) != len(facts) {
				t.Fatalf("Commits() has %d calls, want %d", len(commits), len(facts))
			}
			for i, c := range commits {
				isCancelled := c.CtxErr != nil
				if c.ID != tt.ids[i] || !errors.Is(c.Err, tt.errs[i]) || isCancelled != tt.cancelled[i] {
					t.Errorf("Commits()[%d] = %+v; want ID %q, Err %v, cancelled %v",
						i, c, tt.ids[i], tt.errs[i], tt.cancelled[i])
				}
			}
			if got := agenttest.Outline(rec.Facts()); got != tt.outline {
				t.Errorf("Outline(Facts()) = %q, want %q", got, tt.outline)
			}
		})
	}
}

func TestRecorder_Commits_copy(t *testing.T) {
	var rec agenttest.Recorder
	if _, err := rec.Commit(t.Context(), agent.Fact{Kind: agent.FactAssistant}); err != nil {
		t.Fatal(err)
	}
	commits := rec.Commits()
	commits[0].ID = "changed"
	if got := rec.Commits()[0].ID; got != "s1" {
		t.Errorf("Commits()[0].ID after changing the returned slice = %q, want %q", got, "s1")
	}
}

func TestOutline(t *testing.T) {
	tests := []struct {
		name     string
		facts    []agent.Fact
		expected string
	}{
		{name: "none", expected: ""},
		{
			name: "every kind",
			facts: []agent.Fact{
				{Kind: agent.FactAssistant, Index: 3},
				{Kind: agent.FactToolStarted},
				{Kind: agent.FactSuspend, Index: 1},
				{Kind: agent.FactToolResult, Index: 10},
			},
			expected: "A S0 P1 R10",
		},
		{name: "unknown kind", facts: []agent.Fact{{}}, expected: "?"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := agenttest.Outline(tt.facts); got != tt.expected {
				t.Errorf("Outline = %q, want %q", got, tt.expected)
			}
		})
	}
}
