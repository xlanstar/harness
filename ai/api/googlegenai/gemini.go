package googlegenai

import (
	"regexp"
	"strconv"
	"strings"

	"google.golang.org/genai"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/internal/effort"
)

// The model rules below follow pi's catalog (the models' thinking levels)
// and pi's google-shared adapter (budgets, tool call IDs, multimodal
// function responses). IDs without a version (aliases such as
// gemini-flash-latest, other models) are treated as current models.

var (
	geminiVersion = regexp.MustCompile(`gemini-(?:live-)?(\d+)(?:\.(\d+))?`)
	gemmaVersion  = regexp.MustCompile(`gemma-?(\d+)`)
)

// version returns the major and minor version of Gemini model id, and
// whether it has one.
func version(id string) (major, minor int, ok bool) {
	match := geminiVersion.FindStringSubmatch(strings.ToLower(id))
	if match == nil {
		return 0, 0, false
	}
	major, _ = strconv.Atoi(match[1])
	minor, _ = strconv.Atoi(match[2]) // "" for no minor version: 0
	return major, minor, true
}

// gemmaMajor returns the major version of Gemma model id, and whether id
// names a Gemma model.
func gemmaMajor(id string) (int, bool) {
	match := gemmaVersion.FindStringSubmatch(strings.ToLower(id))
	if match == nil {
		return 0, false
	}
	major, _ := strconv.Atoi(match[1])
	return major, true
}

// isGemini3 reports whether model id is Gemini 3 or later, which takes
// tool call IDs and images in function responses.
func isGemini3(id string) bool {
	major, _, ok := version(id)
	return !ok || major >= 3
}

// thinkingRule is how a model that thinks is configured: by level (Gemini 3,
// Gemma 4) or by token budget (Gemini 2.5).
type thinkingRule struct {
	levels  []ai.Thinking         // the levels the model takes, lowest first
	budgets map[ai.Thinking]int32 // thinkingBudget per level, minimal to high
	// canTurnOff reports that a budget of 0 turns thinking off.
	canTurnOff bool
}

var (
	allLevels = []ai.Thinking{ai.ThinkingMinimal, ai.ThinkingLow, ai.ThinkingMedium, ai.ThinkingHigh}
	// Gemini 3 Pro takes low and high only, and Gemma 4 minimal and high.
	proLevels   = []ai.Thinking{ai.ThinkingLow, ai.ThinkingHigh}
	gemmaLevels = []ai.Thinking{ai.ThinkingMinimal, ai.ThinkingHigh}
)

// thinkingRuleFor returns the thinking rule of model id, or false for
// models that do not think (Gemini 2.0 and earlier, Gemma 3 and earlier).
func thinkingRuleFor(id string) (thinkingRule, bool) {
	if major, ok := gemmaMajor(id); ok {
		return thinkingRule{levels: gemmaLevels}, major >= 4
	}
	major, minor, ok := version(id)
	isPro, isFlashLite := strings.Contains(id, "-pro"), strings.Contains(id, "flash-lite")
	isBefore25 := major < 2 || major == 2 && minor < 5
	switch {
	case !ok || major >= 3:
		if ok && isPro {
			return thinkingRule{levels: proLevels}, true
		}
		return thinkingRule{levels: allLevels}, true
	case isBefore25:
		return thinkingRule{}, false
	case isPro:
		// Gemini 2.5 Pro cannot turn thinking off: off is its least budget.
		return thinkingRule{budgets: budgets(128, 32768)}, true
	case isFlashLite:
		return thinkingRule{budgets: budgets(512, 24576), canTurnOff: true}, true
	}
	return thinkingRule{budgets: budgets(128, 24576), canTurnOff: true}, true
}

// budgets returns the budgets from minimal to high: low and medium are the
// same for every Gemini 2.5 model (pi's budgets).
func budgets(minimal, high int32) map[ai.Thinking]int32 {
	return map[ai.Thinking]int32{
		ai.ThinkingMinimal: minimal, ai.ThinkingLow: 2048, ai.ThinkingMedium: 8192, ai.ThinkingHigh: high,
	}
}

// thinkingConfig returns the thinkingConfig of a request with thinking t to
// model id, or nil for models that do not think. A model without level t
// gets the nearest level below it (effort.Clamp); off sends the least the
// model takes when it cannot turn thinking off. Thought summaries are asked
// for unless thinking is off.
func thinkingConfig(id string, t ai.Thinking) *genai.ThinkingConfig {
	rule, ok := thinkingRuleFor(id)
	if !ok {
		return nil
	}
	if t == ai.ThinkingDefault {
		return &genai.ThinkingConfig{IncludeThoughts: true}
	}
	config := &genai.ThinkingConfig{IncludeThoughts: t != ai.ThinkingOff}
	level := t
	if t == ai.ThinkingOff {
		if rule.canTurnOff {
			config.ThinkingBudget = new(int32(0))
			return config
		}
		level = ai.ThinkingMinimal
	}
	if rule.levels == nil {
		config.ThinkingBudget = new(rule.budgets[effort.Clamp(level, allLevels...)])
		return config
	}
	config.ThinkingLevel = genai.ThinkingLevel(strings.ToUpper(string(effort.Clamp(level, rule.levels...))))
	return config
}
