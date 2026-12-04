package claude

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/xlanstar/harness/ai"
)

func TestHasThinkingImagesAndDocuments(t *testing.T) {
	for _, tc := range []struct {
		id                                  string
		hasThinking, hasImage, hasDocuments bool
	}{
		{"claude-2.1", false, false, false},
		{"claude-instant-1.2", false, false, false},
		{"claude-3-haiku-20240307", false, true, false},
		{"anthropic/claude-3.5-sonnet", false, true, true},
		{"claude-3-7-sonnet-latest", true, true, true},
		{"us.anthropic.claude-opus-4-6-v1", true, true, true},
		{"claude-sonnet-5-5", true, true, true},
		{"~anthropic/claude-sonnet-latest", true, true, true},
		{"kimi-k3", true, true, true},
	} {
		if got := HasThinking(tc.id); got != tc.hasThinking {
			t.Errorf("HasThinking(%q) = %v, want %v", tc.id, got, tc.hasThinking)
		}
		if got := HasImages(tc.id); got != tc.hasImage {
			t.Errorf("HasImages(%q) = %v, want %v", tc.id, got, tc.hasImage)
		}
		if got := HasDocuments(tc.id); got != tc.hasDocuments {
			t.Errorf("HasDocuments(%q) = %v, want %v", tc.id, got, tc.hasDocuments)
		}
	}
}

func TestParseVersion(t *testing.T) {
	for id, want := range map[string][3]any{
		"claude-sonnet-4-5-20250929":                      {4, 5, "sonnet"},
		"us.anthropic.claude-opus-4-6-v1":                 {4, 6, "opus"},
		"claude-3-7-sonnet-latest":                        {3, 7, ""},
		"claude-sonnet-4-20250514":                        {4, 0, "sonnet"},
		"global.anthropic.claude-haiku-4-5-20251001-v1:0": {4, 5, "haiku"},
		"claude-sonnet-5":                                 {5, 0, "sonnet"},
		"anthropic.claude-fable-5-1":                      {5, 1, "fable"},
		"anthropic/claude-sonnet-4.6":                     {4, 6, "sonnet"},
		"anthropic/claude-3.7-sonnet:thinking":            {3, 7, ""},
	} {
		major, minor, family, ok := parseVersion(id)
		if !ok || major != want[0] || minor != want[1] || family != want[2] {
			t.Errorf("%s: %d.%d %q %v, want %v", id, major, minor, family, ok, want)
		}
	}
	if _, _, _, ok := parseVersion("claude-latest"); ok {
		t.Error("claude-latest has a version")
	}
}

func TestThinkingFor(t *testing.T) {
	for _, tc := range []struct {
		id     string
		t      ai.Thinking
		forced bool
		want   Thinking
	}{
		// Budgets before 4.6; no thinking with a forced tool call.
		{"claude-sonnet-4-5", ai.ThinkingHigh, false, Thinking{Mode: ModeBudget, Budget: 24576, Interleaved: true}},
		{"claude-3-7-sonnet", ai.ThinkingLow, false, Thinking{Mode: ModeBudget, Budget: 2048}},
		{"claude-sonnet-4-5", ai.ThinkingOff, false, Thinking{Mode: ModeOmit}},
		{"claude-sonnet-4-5", ai.ThinkingHigh, true, Thinking{Mode: ModeOmit}},
		// 4.6 to 4.8: adaptive, off by default.
		{"claude-sonnet-4-6", ai.ThinkingLow, false, Thinking{Mode: ModeAdaptive, Effort: "low"}},
		{"claude-opus-4-8", ai.ThinkingOff, false, Thinking{Mode: ModeOmit}},
		{"claude-opus-4-7", ai.ThinkingDefault, false, Thinking{Mode: ModeOmit}},
		// Adaptive thinking accepts forced tool calls.
		{"claude-opus-4-7", ai.ThinkingHigh, true, Thinking{Mode: ModeAdaptive, Effort: "high"}},
		// Claude 5 thinks by default: the default request sets the display.
		{"claude-sonnet-5", ai.ThinkingDefault, false, Thinking{Mode: ModeAdaptive}},
		// Turning thinking off differs by model.
		{"claude-sonnet-5", ai.ThinkingOff, false, Thinking{Mode: ModeDisabled}},
		{"claude-opus-5-20260723", ai.ThinkingOff, false, Thinking{Mode: ModeDisabled}},
		{"claude-haiku-5-5", ai.ThinkingOff, false, Thinking{Mode: ModeDisabled}},
		{"claude-sonnet-5-5", ai.ThinkingOff, true, Thinking{Mode: ModeBetweenTools}},
		{"claude-opus-5-5", ai.ThinkingOff, false, Thinking{Mode: ModeAdaptive, Effort: "low"}},
		{"claude-fable-5", ai.ThinkingOff, false, Thinking{Mode: ModeAdaptive, Effort: "low"}},
		{"claude-mythos-preview", ai.ThinkingOff, false, Thinking{Mode: ModeAdaptive, Effort: "low"}},
		{"claude-latest", ai.ThinkingHigh, false, Thinking{Mode: ModeAdaptive, Effort: "high"}},
		// Budgets: minimal has the lowest, efforts above high get high's.
		{"claude-sonnet-4-5", ai.ThinkingMinimal, false, Thinking{Mode: ModeBudget, Budget: 1024, Interleaved: true}},
		{"claude-sonnet-4-5", ai.ThinkingXHigh, false, Thinking{Mode: ModeBudget, Budget: 24576, Interleaved: true}},
		{"claude-3-7-sonnet", ai.ThinkingMax, false, Thinking{Mode: ModeBudget, Budget: 24576}},
		// Adaptive efforts: minimal gets low, max on all, xhigh from 4.7 on.
		{"claude-opus-4-6", ai.ThinkingMinimal, false, Thinking{Mode: ModeAdaptive, Effort: "low"}},
		{"claude-opus-4-6", ai.ThinkingMax, false, Thinking{Mode: ModeAdaptive, Effort: "max"}},
		{"claude-sonnet-4-6", ai.ThinkingXHigh, false, Thinking{Mode: ModeAdaptive, Effort: "high"}},
		{"claude-opus-4-7", ai.ThinkingXHigh, false, Thinking{Mode: ModeAdaptive, Effort: "xhigh"}},
		{"anthropic/claude-sonnet-5.5", ai.ThinkingXHigh, false, Thinking{Mode: ModeAdaptive, Effort: "xhigh"}},
		{"claude-fable-5", ai.ThinkingMax, false, Thinking{Mode: ModeAdaptive, Effort: "max"}},
		{"claude-latest", ai.ThinkingXHigh, false, Thinking{Mode: ModeAdaptive, Effort: "xhigh"}},
	} {
		if got := ThinkingFor(tc.id, tc.t, tc.forced); got != tc.want {
			t.Errorf("%s %q forced=%v: %+v, want %+v", tc.id, tc.t, tc.forced, got, tc.want)
		}
	}
}

func TestThinkingFields(t *testing.T) {
	for _, tc := range []struct {
		t    Thinking
		want string
	}{
		{Thinking{Mode: ModeAdaptive}, `{"thinking":{"display":"summarized","type":"adaptive"}}`},
		{Thinking{Mode: ModeAdaptive, Effort: "low"}, `{"output_config":{"effort":"low"},"thinking":{"display":"summarized","type":"adaptive"}}`},
		{Thinking{Mode: ModeBudget, Budget: 2048}, `{"thinking":{"budget_tokens":2048,"display":"summarized","type":"enabled"}}`},
		{Thinking{Mode: ModeBetweenTools}, `{"thinking":{"type":"between_tools"}}`},
		{Thinking{Mode: ModeOmit}, `null`},
	} {
		b, _ := json.Marshal(tc.t.Fields())
		if string(b) != tc.want {
			t.Errorf("%+v: %s, want %s", tc.t, b, tc.want)
		}
	}
}

func TestSampling(t *testing.T) {
	temperature, topP := new(0.5), new(0.9)
	for _, tc := range []struct {
		name            string
		id              string
		thinking        Thinking
		wantTemperature *float64
		wantTopP        *float64
	}{
		{"claude 3 takes both", "claude-3-5-haiku-latest", Thinking{}, temperature, topP},
		{"claude 4 takes one", "claude-sonnet-4-5", Thinking{Mode: ModeDisabled}, temperature, nil},
		{"budget thinking", "claude-sonnet-4-5", Thinking{Mode: ModeBudget, Budget: 2048}, nil, nil},
		{"adaptive thinking", "claude-opus-4-6", Thinking{Mode: ModeAdaptive}, nil, nil},
		{"between tools", "claude-sonnet-5-5", Thinking{Mode: ModeBetweenTools}, nil, nil},
		{"opus 4.7 rejects sampling", "claude-opus-4-7", Thinking{}, nil, nil},
		{"claude 5 rejects sampling", "claude-sonnet-5", Thinking{Mode: ModeDisabled}, nil, nil},
		{"unknown version is current", "claude-sonnet-latest", Thinking{}, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotTemperature, gotTopP := Sampling(tc.id, tc.thinking, temperature, topP)
			if gotTemperature != tc.wantTemperature || gotTopP != tc.wantTopP {
				t.Errorf("Sampling(%q) = %v, %v; want %v, %v", tc.id, gotTemperature, gotTopP, tc.wantTemperature, tc.wantTopP)
			}
		})
	}
	if _, gotTopP := Sampling("claude-sonnet-4-5", Thinking{}, nil, topP); gotTopP != topP {
		t.Errorf("Claude 4 without temperature dropped top_p")
	}
	if got, _ := Sampling("claude-3-5-haiku-latest", Thinking{}, new(1.5), nil); got == nil || *got != 1 {
		t.Errorf("Sampling(temperature 1.5) = %v, want 1", got)
	}
}

func TestFitMaxTokens(t *testing.T) {
	for _, tc := range []struct {
		thinking Thinking
		in, want int
	}{
		{Thinking{Mode: ModeBudget, Budget: 2048}, 1000, 2048 + 4096},
		{Thinking{Mode: ModeBudget, Budget: 2048}, 2048, 2048 + 4096},
		{Thinking{Mode: ModeBudget, Budget: 2048}, 2049, 2049},
		{Thinking{Mode: ModeAdaptive}, 1000, 1000},
		{Thinking{Mode: ModeOmit}, 0, 0},
	} {
		if got := tc.thinking.FitMaxTokens(tc.in); got != tc.want {
			t.Errorf("%+v.FitMaxTokens(%d) = %d, want %d", tc.thinking, tc.in, got, tc.want)
		}
	}
}

func TestToolID(t *testing.T) {
	for in, want := range map[string]string{
		"toolu_01A-b":           "toolu_01A-b",
		"functions.bash:0":      "functions_bash_0",
		"":                      "_",
		strings.Repeat("a", 70): strings.Repeat("a", 64),
		strings.Repeat("b", 64): strings.Repeat("b", 64),
	} {
		if got := ToolID(in); got != want {
			t.Errorf("ToolID(%q) = %q, want %q", in, got, want)
		}
	}
	valid := "toolu_01A09q90qw90lq917835lq9-0123456789"
	if allocs := testing.AllocsPerRun(10, func() { ToolID(valid) }); allocs != 0 {
		t.Errorf("ToolID of a valid id allocates %v times, want 0", allocs)
	}
}
