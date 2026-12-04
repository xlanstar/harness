package ai

import (
	"encoding/json"
	"testing"
)

func TestUsage_Add(t *testing.T) {
	u := Usage{Input: 1, Output: 10, CacheRead: 2, CacheWrite: 3, Reasoning: 4, CacheWriteLong: 1, CostUSD: 0.5}
	v := Usage{Input: 2, Output: 20, CacheRead: 3, CacheWrite: 5, Reasoning: 6, CacheWriteLong: 5, CostUSD: 0.25}
	expected := Usage{Input: 3, Output: 30, CacheRead: 5, CacheWrite: 8, Reasoning: 10, CacheWriteLong: 6, CostUSD: 0.75}
	if got := u.Add(v); got != expected {
		t.Errorf("Add = %+v, want %+v", got, expected)
	}
}

func TestUsage_ContextTokens(t *testing.T) {
	// Reasoning and long writes are already in Output and CacheWrite.
	u := Usage{Input: 1, Output: 10, CacheRead: 2, CacheWrite: 3, Reasoning: 8, CacheWriteLong: 3}
	if got := u.ContextTokens(); got != 16 {
		t.Errorf("ContextTokens = %d, want 16", got)
	}
}

func TestUsage_JSON(t *testing.T) {
	var old Usage
	oldJSON := `{"input":1,"output":2,"cacheRead":3,"cacheWrite":4,"costUSD":0.5}`
	if err := json.Unmarshal([]byte(oldJSON), &old); err != nil {
		t.Fatal(err)
	}
	if old != (Usage{Input: 1, Output: 2, CacheRead: 3, CacheWrite: 4, CostUSD: 0.5}) {
		t.Errorf("usage from before the breakdowns = %+v", old)
	}
	b, err := json.Marshal(Usage{Output: 2})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"output":2}` {
		t.Errorf("usage without breakdowns = %s, want the form from before them", b)
	}
	b, err = json.Marshal(Usage{Output: 2, Reasoning: 1, CacheWrite: 3, CacheWriteLong: 3})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"output":2,"cacheWrite":3,"reasoning":1,"cacheWriteLong":3}` {
		t.Errorf("usage = %s", b)
	}
}
