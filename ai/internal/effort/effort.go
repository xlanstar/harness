// Package effort orders the thinking levels, for the adapters that map
// them onto the efforts a model takes.
package effort

import (
	"slices"

	"github.com/xlanstar/harness/ai"
)

// order is the thinking levels from the least effort to the most. Off and
// the model's default are not efforts.
var order = []ai.Thinking{
	ai.ThinkingMinimal, ai.ThinkingLow, ai.ThinkingMedium, ai.ThinkingHigh, ai.ThinkingXHigh, ai.ThinkingMax,
}

// Clamp returns t if supported has it, and otherwise the nearest level
// below t that supported has, or the lowest one above t when none is
// below: a model that lacks a level never spends more than asked, unless it
// cannot think that little. Off, the default and unknown levels are
// returned unchanged, as is t when supported is empty.
func Clamp(t ai.Thinking, supported ...ai.Thinking) ai.Thinking {
	i := slices.Index(order, t)
	isClampable := i >= 0 && len(supported) > 0
	if !isClampable || slices.Contains(supported, t) {
		return t
	}
	for _, level := range slices.Backward(order[:i]) {
		if slices.Contains(supported, level) {
			return level
		}
	}
	for _, level := range order[i+1:] {
		if slices.Contains(supported, level) {
			return level
		}
	}
	return t
}
