package googlegenai

import (
	"encoding/json"
	"strings"
	"testing"

	"google.golang.org/genai"

	"github.com/xlanstar/harness/ai"
)

func TestModel_convert_settings(t *testing.T) {
	m := &Model{Provider: testProvider, ID: "gemini-3-flash-preview", MaxOutput: 8192}
	temperature, topP := 0.5, 0.9
	tools := []ai.ToolDecl{{Name: "a"}, {Name: "b", Schema: json.RawMessage(`{"type":"object"}`)}}
	req := ai.ChatRequest{
		Messages: []ai.Message{ai.UserText("hi")}, Temperature: &temperature, TopP: &topP, Stop: []string{"END"},
		OutputSchema: &ai.OutputSchema{Name: "answer", Schema: json.RawMessage(`{"type":"object"}`)},
		Tools:        tools, ToolChoice: ai.ToolChoice{Mode: ai.ToolChoiceNamed, Name: "b"},
	}
	_, config := m.convert(req)
	if config.MaxOutputTokens != 8192 || *config.Temperature != 0.5 || *config.TopP != 0.9 ||
		config.StopSequences[0] != "END" || config.ResponseMIMEType != "application/json" {
		t.Errorf("config = %+v", config)
	}
	if s, ok := config.ResponseJsonSchema.(json.RawMessage); !ok || string(s) != `{"type":"object"}` {
		t.Errorf("response schema = %v", config.ResponseJsonSchema)
	}
	decls := config.Tools[0].FunctionDeclarations
	if string(decls[0].ParametersJsonSchema.(json.RawMessage)) != `{"type":"object"}` {
		t.Errorf("schema of a tool without one = %s", decls[0].ParametersJsonSchema)
	}
	calling := config.ToolConfig.FunctionCallingConfig
	if calling.Mode != genai.FunctionCallingConfigModeAny || len(calling.AllowedFunctionNames) != 1 ||
		calling.AllowedFunctionNames[0] != "b" {
		t.Errorf("function calling = %+v", calling)
	}

	for mode, want := range map[ai.ToolChoiceMode]genai.FunctionCallingConfigMode{
		ai.ToolChoiceNone:     genai.FunctionCallingConfigModeNone,
		ai.ToolChoiceRequired: genai.FunctionCallingConfigModeAny,
	} {
		req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("hi")}, Tools: tools, ToolChoice: ai.ToolChoice{Mode: mode}}
		if _, config := m.convert(req); config.ToolConfig.FunctionCallingConfig.Mode != want {
			t.Errorf("%s: mode = %q, want %q", mode, config.ToolConfig.FunctionCallingConfig.Mode, want)
		}
	}

	// Without tools, nothing about them is sent; without limits, the
	// model's default output limit applies.
	m.MaxOutput = 0
	_, config = m.convert(ai.ChatRequest{
		Messages:   []ai.Message{ai.UserText("hi")},
		ToolChoice: ai.ToolChoice{Mode: ai.ToolChoiceNone},
	})
	if config.Tools != nil || config.ToolConfig != nil || config.MaxOutputTokens != 0 || config.Temperature != nil {
		t.Errorf("config = %+v", config)
	}
}

func TestModel_convert_media(t *testing.T) {
	m := &Model{Provider: testProvider, ID: "gemini-3-flash-preview"}
	contents, _ := m.convert(ai.ChatRequest{Messages: []ai.Message{{Role: ai.RoleUser, Content: []ai.Part{
		{Type: ai.PartImage, MediaType: "image/png", Data: []byte("png")},
		{Type: ai.PartImage, MediaType: "image/jpeg", URL: "https://example.com/a.jpg"},
		{Type: ai.PartDocument, MediaType: "application/pdf", Data: []byte("%PDF"), Name: "a.pdf"},
		{Type: ai.PartDocument, MediaType: "text/markdown", Data: []byte("# a")},
		{Type: ai.PartDocument, MediaType: "application/msword", Data: []byte("doc"), Name: "a.doc"},
	}}}})
	parts := contents[0].Parts
	if len(parts) != 5 ||
		parts[0].InlineData.MIMEType != "image/png" || string(parts[0].InlineData.Data) != "png" ||
		parts[1].FileData.FileURI != "https://example.com/a.jpg" || parts[1].FileData.MIMEType != "image/jpeg" ||
		parts[2].InlineData.MIMEType != "application/pdf" || parts[3].InlineData.MIMEType != "text/markdown" ||
		!strings.Contains(parts[4].Text, `"a.doc" omitted`) {
		t.Fatalf("parts = %s", jsonOf(parts))
	}
}

func TestModel_convert_toolResults(t *testing.T) {
	call := func(id string) ai.Part {
		return ai.Part{Type: ai.PartToolCall, ToolCall: &ai.ToolCall{ID: id, Name: "shot", Args: json.RawMessage(`"cut`)}}
	}
	image := ai.Part{Type: ai.PartImage, MediaType: "image/png", Data: []byte("png")}
	msgs := []ai.Message{
		ai.UserText("hi"),
		{Role: ai.RoleAssistant, Provider: testProvider, Content: []ai.Part{call("functions.shot:0"), call("c2")}},
		{Role: ai.RoleTool, ToolCallID: "functions.shot:0", Content: []ai.Part{ai.TextPart("ok"), image}},
		{Role: ai.RoleTool, ToolCallID: "c2", ToolName: "shot", IsError: true, Content: []ai.Part{ai.TextPart("failed")}},
		ai.UserText("next"),
	}

	t.Run("gemini 3", func(t *testing.T) {
		contents, _ := (&Model{Provider: testProvider, ID: "gemini-3-flash-preview"}).convert(ai.ChatRequest{Messages: msgs})
		if len(contents) != 4 {
			t.Fatalf("contents = %s", jsonOf(contents))
		}
		calls, results := contents[1].Parts, contents[2].Parts
		if calls[0].FunctionCall.ID != "functions_shot_0" || len(calls[0].FunctionCall.Args) != 0 {
			t.Errorf("call = %s", jsonOf(calls[0]))
		}
		first, second := results[0].FunctionResponse, results[1].FunctionResponse
		if len(results) != 2 || first.ID != "functions_shot_0" || first.Name != "shot" || first.Response["output"] != "ok" ||
			len(first.Parts) != 1 || first.Parts[0].InlineData.MIMEType != "image/png" {
			t.Errorf("first result = %s", jsonOf(first))
		}
		if second.ID != "c2" || second.Response["error"] != "failed" {
			t.Errorf("second result = %s", jsonOf(second))
		}
	})

	t.Run("gemini 2.5", func(t *testing.T) {
		contents, _ := (&Model{Provider: testProvider, ID: "gemini-2.5-flash"}).convert(ai.ChatRequest{Messages: msgs})
		if len(contents) != 5 {
			t.Fatalf("contents = %s", jsonOf(contents))
		}
		results, media := contents[2].Parts, contents[3].Parts
		if contents[1].Parts[0].FunctionCall.ID != "" || results[0].FunctionResponse.ID != "" ||
			results[0].FunctionResponse.Parts != nil {
			t.Errorf("results = %s", jsonOf(results))
		}
		if len(media) != 2 || !strings.Contains(media[0].Text, "functions.shot:0") || media[1].InlineData == nil {
			t.Errorf("media = %s", jsonOf(media))
		}
	})
}

func TestObjectSchema(t *testing.T) {
	tests := []struct {
		name, schema, want string
	}{
		{name: "object", schema: `{"type":"object","required":["a"]}`, want: `{"type":"object","required":["a"]}`},
		{name: "spaced object", schema: ` {"type":"object"} `, want: ` {"type":"object"} `},
		{name: "escaped type", schema: `{"type":"\u006fbject"}`, want: `{"type":"\u006fbject"}`},
		{name: "exponent", schema: `{"type":"object","maximum":1e300}`, want: `{"type":"object","maximum":1e300}`},
		{name: "number beyond float64", schema: `{"type":"object","maximum":1e400}`, want: `{"type":"object"}`},
		{
			name:   "integer beyond float64",
			schema: `{"type":"object","maximum":` + strings.Repeat("9", 400) + `}`,
			want:   `{"type":"object"}`,
		},
		{name: "later type", schema: `{"type":"object","type":"string"}`, want: `{"type":"object"}`},
		{name: "other case", schema: `{"TYPE":"object"}`, want: `{"TYPE":"object","type":"object"}`},
		{
			name:   "untyped",
			schema: `{"properties":{"a":{"type":"string"}}}`,
			want:   `{"properties":{"a":{"type":"string"}},"type":"object"}`,
		},
		{name: "null", schema: `null`, want: `{"type":"object"}`},
		{name: "array", schema: `[{"type":"object"}]`, want: `{"type":"object"}`},
		{name: "truncated", schema: `{"type":"object"`, want: `{"type":"object"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := objectSchema(json.RawMessage(tt.schema)); string(got) != tt.want {
				t.Errorf("objectSchema(%s) = %s, want %s", tt.schema, got, tt.want)
			}
		})
	}
}

func TestParseSignature(t *testing.T) {
	for s, want := range map[string]string{
		`{"thoughtSignature":"U0lH"}`:            "SIG",
		"":                                       "",
		"EqQBCkgIBxABGAIiQL":                     "", // Claude's
		`{"type":"reasoning","id":"rs_1"}`:       "", // OpenAI Responses'
		`[{"type":"reasoning.text","text":"a"}]`: "", // OpenRouter's
		`{"thoughtSignature":"U0lH","other":1}`:  "SIG",
		`{"thoughtSignature":"U0\/H"}`:           "SO\xc7",
		`{"thoughtSignature":"U0lH\n"}`:          "SIG",
		`{"thoughtSignature":"U0l"}`:             "",
		`{"thoughtsignature":"U0lH"}`:            "SIG",
	} {
		if got := string(parseSignature(s)); got != want {
			t.Errorf("parseSignature(%q) = %q, want %q", s, got, want)
		}
	}
	if parseSignature(`{"thoughtSignature":""}`) == nil {
		t.Error("an empty signature is not kept")
	}
	if s := formatSignature([]byte("SIG")); string(parseSignature(s)) != "SIG" {
		t.Errorf("round trip = %q", s)
	}
}

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
