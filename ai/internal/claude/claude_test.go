package claude

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/xlanstar/harness/ai"
)

func TestHasThinkingImagesAndDocuments(t *testing.T) {
	for _, tc := range []struct {
		id                                  string
		hasThinking, hasImage, hasDocuments bool
	}{
		{id: "claude-2.1"},
		{id: "claude-instant-1.2"},
		{id: "claude-3-haiku-20240307", hasImage: true},
		{id: "anthropic/claude-3.5-sonnet", hasImage: true, hasDocuments: true},
		{id: "claude-3-7-sonnet-latest", hasThinking: true, hasImage: true, hasDocuments: true},
		{id: "us.anthropic.claude-opus-4-6-v1", hasThinking: true, hasImage: true, hasDocuments: true},
		{id: "claude-sonnet-5-5", hasThinking: true, hasImage: true, hasDocuments: true},
		{id: "~anthropic/claude-sonnet-latest", hasThinking: true, hasImage: true, hasDocuments: true},
		{id: "kimi-k3", hasThinking: true, hasImage: true, hasDocuments: true},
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
		id           string
		t            ai.Thinking
		isToolForced bool
		want         Thinking
	}{
		// Budgets before 4.6; no thinking with a forced tool call.
		{id: "claude-sonnet-4-5", t: ai.ThinkingHigh, want: Thinking{Mode: ModeBudget, Budget: 24576, Interleaved: true}},
		{id: "claude-3-7-sonnet", t: ai.ThinkingLow, want: Thinking{Mode: ModeBudget, Budget: 2048}},
		{id: "claude-sonnet-4-5", t: ai.ThinkingOff, want: Thinking{Mode: ModeOmit}},
		{id: "claude-sonnet-4-5", t: ai.ThinkingHigh, isToolForced: true, want: Thinking{Mode: ModeOmit}},
		// 4.6 to 4.8: adaptive, off by default.
		{id: "claude-sonnet-4-6", t: ai.ThinkingLow, want: Thinking{Mode: ModeAdaptive, Effort: "low"}},
		{id: "claude-opus-4-8", t: ai.ThinkingOff, want: Thinking{Mode: ModeOmit}},
		{id: "claude-opus-4-7", t: ai.ThinkingDefault, want: Thinking{Mode: ModeOmit}},
		// Adaptive thinking accepts forced tool calls.
		{id: "claude-opus-4-7", t: ai.ThinkingHigh, isToolForced: true, want: Thinking{Mode: ModeAdaptive, Effort: "high"}},
		// Claude 5 thinks by default: the default request sets the display.
		{id: "claude-sonnet-5", t: ai.ThinkingDefault, want: Thinking{Mode: ModeAdaptive}},
		// Turning thinking off differs by model.
		{id: "claude-sonnet-5", t: ai.ThinkingOff, want: Thinking{Mode: ModeDisabled}},
		{id: "claude-opus-5-20260723", t: ai.ThinkingOff, want: Thinking{Mode: ModeDisabled}},
		{id: "claude-haiku-5-5", t: ai.ThinkingOff, want: Thinking{Mode: ModeDisabled}},
		{id: "claude-sonnet-5-5", t: ai.ThinkingOff, isToolForced: true, want: Thinking{Mode: ModeBetweenTools}},
		{id: "claude-opus-5-5", t: ai.ThinkingOff, want: Thinking{Mode: ModeAdaptive, Effort: "low"}},
		{id: "claude-fable-5", t: ai.ThinkingOff, want: Thinking{Mode: ModeAdaptive, Effort: "low"}},
		{id: "claude-mythos-preview", t: ai.ThinkingOff, want: Thinking{Mode: ModeAdaptive, Effort: "low"}},
		{id: "claude-latest", t: ai.ThinkingHigh, want: Thinking{Mode: ModeAdaptive, Effort: "high"}},
		// Budgets: minimal has the lowest, efforts above high get high's.
		{id: "claude-sonnet-4-5", t: ai.ThinkingMinimal, want: Thinking{Mode: ModeBudget, Budget: 1024, Interleaved: true}},
		{id: "claude-sonnet-4-5", t: ai.ThinkingXHigh, want: Thinking{Mode: ModeBudget, Budget: 24576, Interleaved: true}},
		{id: "claude-3-7-sonnet", t: ai.ThinkingMax, want: Thinking{Mode: ModeBudget, Budget: 24576}},
		// Adaptive efforts: minimal gets low, max on all, xhigh from 4.7 on.
		{id: "claude-opus-4-6", t: ai.ThinkingMinimal, want: Thinking{Mode: ModeAdaptive, Effort: "low"}},
		{id: "claude-opus-4-6", t: ai.ThinkingMax, want: Thinking{Mode: ModeAdaptive, Effort: "max"}},
		{id: "claude-sonnet-4-6", t: ai.ThinkingXHigh, want: Thinking{Mode: ModeAdaptive, Effort: "high"}},
		{id: "claude-opus-4-7", t: ai.ThinkingXHigh, want: Thinking{Mode: ModeAdaptive, Effort: "xhigh"}},
		{id: "anthropic/claude-sonnet-5.5", t: ai.ThinkingXHigh, want: Thinking{Mode: ModeAdaptive, Effort: "xhigh"}},
		{id: "claude-fable-5", t: ai.ThinkingMax, want: Thinking{Mode: ModeAdaptive, Effort: "max"}},
		{id: "claude-latest", t: ai.ThinkingXHigh, want: Thinking{Mode: ModeAdaptive, Effort: "xhigh"}},
	} {
		if got := ThinkingFor(tc.id, tc.t, tc.isToolForced); got != tc.want {
			t.Errorf("%s %q forced=%v: %+v, want %+v", tc.id, tc.t, tc.isToolForced, got, tc.want)
		}
	}
}

func TestThinking_Fields(t *testing.T) {
	for _, tc := range []struct {
		t    Thinking
		want string
	}{
		{t: Thinking{Mode: ModeAdaptive}, want: `{"thinking":{"display":"summarized","type":"adaptive"}}`},
		{
			t:    Thinking{Mode: ModeAdaptive, Effort: "low"},
			want: `{"output_config":{"effort":"low"},"thinking":{"display":"summarized","type":"adaptive"}}`,
		},
		{
			t:    Thinking{Mode: ModeBudget, Budget: 2048},
			want: `{"thinking":{"budget_tokens":2048,"display":"summarized","type":"enabled"}}`,
		},
		{t: Thinking{Mode: ModeBetweenTools}, want: `{"thinking":{"type":"between_tools"}}`},
		{t: Thinking{Mode: ModeOmit}, want: `null`},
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
		{name: "claude 3 takes both", id: "claude-3-5-haiku-latest", wantTemperature: temperature, wantTopP: topP},
		{
			name:            "claude 4 takes one",
			id:              "claude-sonnet-4-5",
			thinking:        Thinking{Mode: ModeDisabled},
			wantTemperature: temperature,
		},
		{name: "budget thinking", id: "claude-sonnet-4-5", thinking: Thinking{Mode: ModeBudget, Budget: 2048}},
		{name: "adaptive thinking", id: "claude-opus-4-6", thinking: Thinking{Mode: ModeAdaptive}},
		{name: "between tools", id: "claude-sonnet-5-5", thinking: Thinking{Mode: ModeBetweenTools}},
		{name: "opus 4.7 rejects sampling", id: "claude-opus-4-7"},
		{name: "claude 5 rejects sampling", id: "claude-sonnet-5", thinking: Thinking{Mode: ModeDisabled}},
		{name: "unknown version is current", id: "claude-sonnet-latest"},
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

func TestThinking_FitMaxTokens(t *testing.T) {
	for _, tc := range []struct {
		thinking Thinking
		in, want int
	}{
		{thinking: Thinking{Mode: ModeBudget, Budget: 2048}, in: 1000, want: 2048 + 4096},
		{thinking: Thinking{Mode: ModeBudget, Budget: 2048}, in: 2048, want: 2048 + 4096},
		{thinking: Thinking{Mode: ModeBudget, Budget: 2048}, in: 2049, want: 2049},
		{thinking: Thinking{Mode: ModeAdaptive}, in: 1000, want: 1000},
		{thinking: Thinking{Mode: ModeOmit}, in: 0, want: 0},
	} {
		if got := tc.thinking.FitMaxTokens(tc.in); got != tc.want {
			t.Errorf("%+v.FitMaxTokens(%d) = %d, want %d", tc.thinking, tc.in, got, tc.want)
		}
	}
}

var acceptedToolID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func TestToolID(t *testing.T) {
	for in, want := range map[string]string{
		"toolu_01A-b":           "toolu_01A-b",
		"functions.bash:0":      "functions_bash_0",
		"":                      "_",
		strings.Repeat("a", 70): strings.Repeat("a", 64),
		strings.Repeat("b", 64): strings.Repeat("b", 64),
		"讀檔_1":                  "___1",
		"\xff\xfe":              "__",
		// The cut at 64 bytes leaves two of the three bytes of 讀.
		strings.Repeat("c", 62) + "讀1": strings.Repeat("c", 62) + "__",
		strings.Repeat("讀", 30):        strings.Repeat("_", 21+1),
	} {
		got := ToolID(in)
		if got != want {
			t.Errorf("ToolID(%q) = %q, want %q", in, got, want)
		}
		if !acceptedToolID.MatchString(got) {
			t.Errorf("ToolID(%q) = %q, which the API rejects", in, got)
		}
	}
	valid := "toolu_01A09q90qw90lq917835lq9-0123456789"
	if allocs := testing.AllocsPerRun(10, func() { ToolID(valid) }); allocs != 0 {
		t.Errorf("ToolID of a valid id allocates %v times, want 0", allocs)
	}
}
