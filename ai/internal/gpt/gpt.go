// Package gpt holds request rules for OpenAI models (the GPT and o-series
// families) shared by the APIs and providers that serve them. They follow
// the model, not the provider: OpenAI, Azure and OpenRouter serve the same
// models.
package gpt

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/futurenestit/harness/ai"
	"github.com/futurenestit/harness/ai/internal/effort"
)

// reasoningModel matches the ids of OpenAI reasoning models, which take a
// reasoning effort, with or without a router prefix ("openai/").
var reasoningModel = regexp.MustCompile(`^(?:openai/)?(?:o\d|gpt-5|gpt-6|gpt-oss|codex)`)

// IsReasoning reports whether id names an OpenAI reasoning model.
func IsReasoning(id string) bool { return reasoningModel.MatchString(id) }

// The models whose lowest reasoning effort is not "none" (see OffEffort).
var (
	lowOffEffort     = regexp.MustCompile(`^(?:o\d|gpt-oss|gpt-6-astra|gpt-6\.1-sol)`)
	minimalOffEffort = regexp.MustCompile(`^gpt-5(?:-|$)`)
)

// Reasoning efforts.
const (
	EffortNone    = "none"
	EffortMinimal = "minimal"
	EffortLow     = "low"
)

// OffEffort returns the lowest reasoning effort of an OpenAI model, sent
// for ai.ThinkingOff: "none" from GPT-5.1 on, "minimal" on GPT-5, and the
// lowest level ("low") where neither exists (o-series, gpt-oss, GPT-6 Astra
// and GPT-6.1 Sol).
func OffEffort(id string) string {
	id = strings.TrimPrefix(id, "openai/")
	switch {
	case lowOffEffort.MatchString(id):
		return EffortLow
	case minimalOffEffort.MatchString(id):
		return EffortMinimal
	}
	return EffortNone
}

// modelName matches the name of an OpenAI reasoning model at the start of
// an id or after a router or Bedrock prefix ("openai/", "openai."), with
// the major and minor version of a GPT model.
var modelName = regexp.MustCompile(`(?:^|[/.])(?:o\d|gpt-oss|codex|gpt-(\d+)(?:\.(\d+))?)`)

// levels returns the thinking levels that OpenAI model id takes as
// efforts, following pi's catalog: low to high on the o-series, gpt-oss and
// Codex; minimal too on GPT-5; xhigh from GPT-5.2 on and max from GPT-5.6
// on. ok is false for other ids.
func levels(id string) (supported []ai.Thinking, ok bool) {
	match := modelName.FindStringSubmatch(id)
	if match == nil {
		return nil, false
	}
	levels := []ai.Thinking{ai.ThinkingLow, ai.ThinkingMedium, ai.ThinkingHigh}
	if match[1] == "" {
		return levels, true
	}
	major, _ := strconv.Atoi(match[1])
	minor, _ := strconv.Atoi(match[2])
	switch {
	case major < 5:
		return nil, false
	case major == 5 && minor == 0:
		return append(levels, ai.ThinkingMinimal), true
	case major == 5 && minor == 1:
		return levels, true
	case major == 5 && minor < 6:
		return append(levels, ai.ThinkingXHigh), true
	}
	return append(levels, ai.ThinkingXHigh, ai.ThinkingMax), true
}

// Effort returns the reasoning effort for t on model id and whether to
// send one. off is the effort for ai.ThinkingOff; efforts overrides the
// defaults per level, and an empty value sends none. An OpenAI model gets
// the nearest effort it takes (effort.Clamp); other ids, such as models of
// compatible servers and Azure deployment names, get the level's name.
func Effort(id string, efforts map[ai.Thinking]string, off string, t ai.Thinking) (string, bool) {
	if v, ok := efforts[t]; ok {
		return v, v != ""
	}
	switch t {
	case ai.ThinkingDefault:
		return "", false
	case ai.ThinkingOff:
		return off, off != ""
	}
	if supported, ok := levels(id); ok {
		t = effort.Clamp(t, supported...)
	}
	return string(t), true
}
