package catalog

import (
	"strings"
	"testing"

	"github.com/xlanstar/harness/ai"
)

// TestModels checks the table for slips in pi's data or the generator's
// rules (internal/update).
func TestModels(t *testing.T) {
	type key struct {
		provider, id string
		typ          ai.ModelType
	}
	seen := map[key]bool{}
	for _, m := range models {
		k := key{provider: m.Provider, id: m.ID, typ: m.Type}
		if seen[k] {
			t.Errorf("%v listed twice", k)
		}
		seen[k] = true
		if m.Provider == "" || m.ID == "" || m.ContextWindow <= 0 || m.MaxOutput > m.ContextWindow {
			t.Errorf("%v: limits %d, %d", k, m.ContextWindow, m.MaxOutput)
		}
		if m.Type == ai.ModelTypeChat && (m.MaxOutput <= 0 || !m.Tools) {
			t.Errorf("%v: chat model without an output limit or tools", k)
		}
		p := m.Pricing
		if p.Input <= 0 || (p.LongContext == nil) != (p.LongContextThreshold == 0) {
			t.Errorf("%v: pricing %+v", k, p)
		}
		if isClaude := strings.Contains(m.ID, "claude-"); isClaude && p.CacheWriteLong != 2*p.Input {
			t.Errorf("%v: one-hour cache writes cost %v, want twice the input price", k, p.CacheWriteLong)
		}
	}
}
