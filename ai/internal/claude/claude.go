// Package claude holds request rules for Claude models shared by the
// adapters that serve them (the Anthropic API and Amazon Bedrock).
package claude

import (
	"strconv"
	"strings"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/internal/effort"
)

// ThinkingMode is how a request configures thinking.
type ThinkingMode int

// Thinking modes.
const (
	ModeOmit         ThinkingMode = iota // send nothing: the model's default
	ModeDisabled                         // {"type":"disabled"}
	ModeBetweenTools                     // {"type":"between_tools"} (Sonnet 5.5's lowest setting)
	ModeAdaptive                         // {"type":"adaptive"}, with output_config.effort when Effort is set
	ModeBudget                           // {"type":"enabled","budget_tokens":N}
)

// ThinkingDisplay is the thinking display requested with adaptive and budget
// thinking. Models from Opus 4.7 on default to "omitted", which returns
// thinking blocks without their text.
const ThinkingDisplay = "summarized"

// InterleavedBeta is the beta that lets Claude 4 models with budget
// thinking think between tool calls. Adaptive thinking interleaves anyway.
const InterleavedBeta = "interleaved-thinking-2025-05-14"

// Thinking is the thinking configuration of a request.
type Thinking struct {
	Mode   ThinkingMode
	Effort string // ModeAdaptive: "low", "medium", "high", "xhigh", "max" or "" for the default
	Budget int    // ModeBudget: budget_tokens
	// Interleaved reports that the request should enable InterleavedBeta.
	Interleaved bool
}

// IsModel reports whether id names a Claude model.
func IsModel(id string) bool { return strings.Contains(id, "claude-") }

// HasThinking reports whether Claude model id can think: Claude 3.7 and
// later. Ids without a version (other models, aliases) are treated as
// current models.
func HasThinking(id string) bool {
	major, minor, _, hasVersion := parseVersion(id)
	return !hasVersion || major > 3 || major == 3 && minor >= 7
}

// HasImages reports whether Claude model id takes images: Claude 3 and
// later. Ids without a version are treated as current models.
func HasImages(id string) bool {
	major, _, _, hasVersion := parseVersion(id)
	return !hasVersion || major >= 3
}

// HasDocuments reports whether Claude model id reads PDF documents: Claude
// 3.5 and later. Ids without a version are treated as current models.
func HasDocuments(id string) bool {
	major, minor, _, hasVersion := parseVersion(id)
	return !hasVersion || major > 3 || major == 3 && minor >= 5
}

// parseVersion parses the model version and family of ids such as
// "claude-sonnet-4-5-20250929", "us.anthropic.claude-opus-4-6-v1",
// "claude-3-7-sonnet-latest" or OpenRouter's "anthropic/claude-sonnet-4.6".
// ok is false when no version is found.
func parseVersion(id string) (major, minor int, family string, ok bool) {
	_, rest, found := strings.Cut(id, "claude-")
	if !found {
		return 0, 0, "", false
	}
	var hasMajor bool
	for _, token := range strings.FieldsFunc(rest, func(r rune) bool { return r == '-' || r == '.' }) {
		n, err := strconv.Atoi(token)
		isNumber := err == nil
		isDate := isNumber && n >= 100
		switch {
		case hasMajor && (!isNumber || isDate):
			return major, 0, family, true
		case !isNumber:
			if family == "" {
				family = token
			}
		case isDate:
			return 0, 0, family, false
		case hasMajor:
			return major, n, family, true
		default:
			major, hasMajor = n, true
		}
	}
	if !hasMajor {
		return 0, 0, family, false
	}
	return major, 0, family, true
}

// budgetTokens returns budget_tokens for models without adaptive thinking.
// Efforts above high get the high budget, as in pi: a larger one would
// crowd out the answer under the output limits of these models.
func budgetTokens(t ai.Thinking) int {
	switch effort.Clamp(t, ai.ThinkingMinimal, ai.ThinkingLow, ai.ThinkingMedium, ai.ThinkingHigh) {
	case ai.ThinkingMinimal:
		return 1024 // the API's lowest budget
	case ai.ThinkingLow:
		return 2048
	case ai.ThinkingMedium:
		return 8192
	case ai.ThinkingHigh:
		return 24576
	}
	return 0
}

// adaptiveEfforts returns the efforts a model with adaptive thinking takes:
// max on all of them, xhigh from Claude 4.7 on.
func adaptiveEfforts(major, minor int, hasVersion bool) []ai.Thinking {
	efforts := []ai.Thinking{ai.ThinkingLow, ai.ThinkingMedium, ai.ThinkingHigh, ai.ThinkingMax}
	hasXHigh := !hasVersion || major > 4 || major == 4 && minor >= 7
	if hasXHigh {
		efforts = append(efforts, ai.ThinkingXHigh)
	}
	return efforts
}

// ThinkingFor returns the thinking configuration for model id, following
// https://platform.claude.com/docs/en/build-with-claude/thinking:
//
//   - Before Claude 4.6 thinking takes a token budget, is off by default, and
//     cannot be combined with a forced tool call.
//   - From 4.6 thinking is adaptive with an effort level: low, medium,
//     high and max, and xhigh from 4.7 on; minimal gets low. Opus 4.6 to
//     4.8 and Sonnet 4.6 think only when asked; Claude 5 models think by
//     default, so the default request asks for adaptive thinking to set its
//     display.
//   - Turning thinking off differs by model: "disabled" on Sonnet 5, Opus 5
//     and Haiku 5.5, "between_tools" on Sonnet 5.5, and not at all on Opus
//     5.5, Fable and Mythos, which get the lowest effort instead.
//
// Unknown versions are treated as current models.
func ThinkingFor(id string, t ai.Thinking, isToolForced bool) Thinking {
	major, minor, family, hasVersion := parseVersion(id)
	hasBudgetThinking := hasVersion && (major < 4 || major == 4 && minor < 6)
	if hasBudgetThinking {
		budget := budgetTokens(t)
		if isToolForced || budget == 0 {
			return Thinking{Mode: ModeOmit}
		}
		return Thinking{Mode: ModeBudget, Budget: budget, Interleaved: major >= 4}
	}
	isAlwaysOn := family == "fable" || family == "mythos"
	isClaude4 := hasVersion && major == 4
	isClaude5 := hasVersion && major == 5
	switch t {
	case ai.ThinkingDefault:
	case ai.ThinkingOff:
		switch {
		case isAlwaysOn: // cannot turn thinking off: gets the lowest effort below
		case isClaude4:
			return Thinking{Mode: ModeOmit}
		case isClaude5 && minor == 0 && (family == "sonnet" || family == "opus"),
			isClaude5 && minor == 5 && family == "haiku":
			return Thinking{Mode: ModeDisabled}
		case isClaude5 && minor == 5 && family == "sonnet":
			return Thinking{Mode: ModeBetweenTools}
		}
		return Thinking{Mode: ModeAdaptive, Effort: string(ai.ThinkingLow)}
	default:
		level := effort.Clamp(t, adaptiveEfforts(major, minor, hasVersion)...)
		return Thinking{Mode: ModeAdaptive, Effort: string(level)}
	}
	if isClaude4 && !isAlwaysOn {
		return Thinking{Mode: ModeOmit}
	}
	return Thinking{Mode: ModeAdaptive}
}

// Sampling returns the temperature and top_p to send to model id with
// thinking t; nil sends none. Sampling is a preference, so what a request
// would be rejected for is dropped:
//
//   - Thinking takes neither (the API requires the default temperature).
//   - From Opus 4.7 on the API rejects them, as in pi; unknown versions are
//     treated as current models.
//   - Claude 4 models take one of the two: temperature wins.
//   - Temperature above 1, valid for other providers, is capped at 1.
func Sampling(id string, t Thinking, temperature, topP *float64) (*float64, *float64) {
	major, minor, _, hasVersion := parseVersion(id)
	isThinking := t.Mode != ModeOmit && t.Mode != ModeDisabled
	rejectsSampling := !hasVersion || major > 4 || major == 4 && minor >= 7
	if isThinking || rejectsSampling {
		return nil, nil
	}
	if temperature != nil && *temperature > 1 {
		temperature = new(1.0)
	}
	if major == 4 && temperature != nil {
		return temperature, nil
	}
	return temperature, topP
}

// answerTokens is the room for the answer that budget thinking leaves
// above its budget when the requested output limit does not exceed it.
const answerTokens = 4096

// FitMaxTokens returns the output limit for a request that asked for
// maxTokens: with budget thinking it must exceed the budget, which the
// thinking tokens count against.
func (t Thinking) FitMaxTokens(maxTokens int) int {
	if t.Mode == ModeBudget && maxTokens <= t.Budget {
		return t.Budget + answerTokens
	}
	return maxTokens
}

// Fields returns the thinking configuration as request fields
// ("thinking", "output_config"), for APIs that take raw JSON.
func (t Thinking) Fields() map[string]any {
	switch t.Mode {
	case ModeDisabled:
		return map[string]any{"thinking": map[string]any{"type": "disabled"}}
	case ModeBetweenTools:
		return map[string]any{"thinking": map[string]any{"type": "between_tools"}}
	case ModeAdaptive:
		f := map[string]any{"thinking": map[string]any{"type": "adaptive", "display": ThinkingDisplay}}
		if t.Effort != "" {
			f["output_config"] = map[string]any{"effort": t.Effort}
		}
		return f
	case ModeBudget:
		f := map[string]any{"thinking": map[string]any{
			"type": "enabled", "budget_tokens": t.Budget, "display": ThinkingDisplay,
		}}
		if t.Interleaved {
			f["anthropic_beta"] = []string{InterleavedBeta}
		}
		return f
	}
	return nil
}

// IsSignature reports whether s can be a Claude thinking signature. Other
// APIs keep their replay data (OpenAI reasoning items, OpenRouter
// reasoning_details) as JSON in the same field; a provider name may serve
// several APIs (OpenRouter), so the data must be told apart by its form.
func IsSignature(s string) bool {
	s = strings.TrimSpace(s)
	return s != "" && s[0] != '{' && s[0] != '['
}

// ToolID returns id in the form the Anthropic API and Bedrock Converse
// accept for tool use IDs (^[a-zA-Z0-9_-]{1,64}$). IDs from other providers,
// such as "functions.bash:0", would otherwise be rejected; calls and their
// results map the same way, so pairs stay matched.
func ToolID(id string) string {
	if id == "" {
		return "_"
	}
	id = id[:min(len(id), 64)]
	var valid int
	for valid < len(id) && isToolIDByte(id[valid]) {
		valid++
	}
	// IDs already in the form, as Claude's and most providers' are, are
	// kept: copying them would allocate for every call on every request.
	if valid == len(id) {
		return id
	}
	b := []byte(id)
	for i := valid; i < len(b); i++ {
		if !isToolIDByte(b[i]) {
			b[i] = '_'
		}
	}
	return string(b)
}

func isToolIDByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}
