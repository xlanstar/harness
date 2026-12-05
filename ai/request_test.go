package ai

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"unicode"
)

func TestChatRequest_Validate(t *testing.T) {
	tools := []ToolDecl{{Name: "a"}, {Name: "b"}}
	schema := json.RawMessage(`{"type":"object"}`)
	tests := []struct {
		name    string
		req     ChatRequest
		isValid bool
	}{
		{name: "zero request", req: ChatRequest{}, isValid: true},
		{
			name:    "all settings",
			isValid: true,
			req: ChatRequest{
				Messages: []Message{UserText("hi")}, Tools: tools, Thinking: ThinkingHigh, MaxTokens: 100,
				ToolChoice: ToolChoice{Mode: ToolChoiceNamed, Name: "b"},
			},
		},
		{
			name:    "required with tools",
			req:     ChatRequest{Tools: tools, ToolChoice: ToolChoice{Mode: ToolChoiceRequired}},
			isValid: true,
		},
		{name: "none without tools", req: ChatRequest{ToolChoice: ToolChoice{Mode: ToolChoiceNone}}, isValid: true},
		{name: "negative max tokens", req: ChatRequest{MaxTokens: -1}},
		{name: "minimal thinking", req: ChatRequest{Thinking: ThinkingMinimal}, isValid: true},
		{name: "xhigh thinking", req: ChatRequest{Thinking: ThinkingXHigh}, isValid: true},
		{name: "max thinking", req: ChatRequest{Thinking: ThinkingMax}, isValid: true},
		{name: "unknown thinking", req: ChatRequest{Thinking: "maximum"}},
		{name: "unnamed tool", req: ChatRequest{Tools: []ToolDecl{{Description: "d"}}}},
		{name: "duplicate tool", req: ChatRequest{Tools: []ToolDecl{{Name: "a"}, {Name: "a"}}}},
		{name: "required without tools", req: ChatRequest{ToolChoice: ToolChoice{Mode: ToolChoiceRequired}}},
		{name: "named without tools", req: ChatRequest{ToolChoice: ToolChoice{Mode: ToolChoiceNamed, Name: "a"}}},
		{name: "named without a name", req: ChatRequest{Tools: tools, ToolChoice: ToolChoice{Mode: ToolChoiceNamed}}},
		{
			name: "named tool not among the tools",
			req:  ChatRequest{Tools: tools, ToolChoice: ToolChoice{Mode: ToolChoiceNamed, Name: "c"}},
		},
		{name: "unknown tool choice mode", req: ChatRequest{Tools: tools, ToolChoice: ToolChoice{Mode: "any"}}},
		{
			name:    "sampling and output settings",
			isValid: true,
			req: ChatRequest{
				Temperature: new(0.0), TopP: new(1.0), Stop: []string{"END"}, CacheKey: "k",
				OutputSchema: &OutputSchema{Name: "answer_1", Schema: json.RawMessage(" {\"type\":\"object\"}\n"), Strict: true},
			},
		},
		{name: "highest temperature", req: ChatRequest{Temperature: new(2.0)}, isValid: true},
		{name: "negative temperature", req: ChatRequest{Temperature: new(-0.1)}},
		{name: "temperature above 2", req: ChatRequest{Temperature: new(2.1)}},
		{name: "nan temperature", req: ChatRequest{Temperature: new(math.NaN())}},
		{name: "top p above 1", req: ChatRequest{TopP: new(1.5)}},
		{name: "negative top p", req: ChatRequest{TopP: new(-1.0)}},
		{name: "empty stop sequence", req: ChatRequest{Stop: []string{"END", ""}}},
		{name: "output schema without a name", req: ChatRequest{OutputSchema: &OutputSchema{Schema: schema}}},
		{
			name: "output schema name with a space",
			req:  ChatRequest{OutputSchema: &OutputSchema{Name: "an answer", Schema: schema}},
		},
		{name: "output schema without a schema", req: ChatRequest{OutputSchema: &OutputSchema{Name: "a"}}},
		{
			name: "output schema that is not json",
			req:  ChatRequest{OutputSchema: &OutputSchema{Name: "a", Schema: json.RawMessage(`{`)}},
		},
		{
			name: "output schema that is not an object",
			req:  ChatRequest{OutputSchema: &OutputSchema{Name: "a", Schema: json.RawMessage(`true`)}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.req.Validate()
			if isValid := err == nil; isValid != tt.isValid {
				t.Fatalf("Validate() = %v, want valid %v", err, tt.isValid)
			}
		})
	}
}

func TestChatRequest_Clone(t *testing.T) {
	tests := []struct {
		name string
		req  ChatRequest
	}{
		{name: "zero request", req: ChatRequest{}},
		{name: "empty slices", req: ChatRequest{Messages: []Message{}, Tools: []ToolDecl{}}},
		{name: "message without content", req: ChatRequest{Messages: []Message{{Role: RoleUser}}}},
		{name: "message with empty content", req: ChatRequest{Messages: []Message{{Role: RoleUser, Content: []Part{}}}}},
		{
			name: "messages and tools",
			req:  ChatRequest{Messages: []Message{UserText("q"), AssistantText("a")}, Tools: []ToolDecl{{Name: "t"}}},
		},
		{name: "empty stop", req: ChatRequest{Stop: []string{}}},
		{
			name: "sampling and output settings",
			req: ChatRequest{
				Temperature: new(0.5), TopP: new(0.9), Stop: []string{"END"},
				OutputSchema: &OutputSchema{Name: "a", Schema: json.RawMessage(`{"type":"object"}`)},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			want, err := json.Marshal(tt.req)
			if err != nil {
				t.Fatal(err)
			}

			clone := tt.req.Clone()

			got, err := json.Marshal(clone)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(want) {
				t.Fatalf("clone marshals to %s, want %s", got, want)
			}
			for i := range clone.Messages {
				clone.Messages[i].Role = RoleSystem
				for j := range clone.Messages[i].Content {
					clone.Messages[i].Content[j].Text = "changed"
				}
			}
			for i := range clone.Tools {
				clone.Tools[i].Name = "changed"
			}
			if clone.Temperature != nil {
				*clone.Temperature = 1
			}
			if clone.TopP != nil {
				*clone.TopP = 0
			}
			for i := range clone.Stop {
				clone.Stop[i] = "changed"
			}
			if clone.OutputSchema != nil {
				clone.OutputSchema.Name = "changed"
			}
			if again, _ := json.Marshal(tt.req); string(again) != string(want) {
				t.Fatalf("changing the clone changed the original: %s", again)
			}
		})
	}
}

func TestRequestHelpers(t *testing.T) {
	r := ChatRequest{Messages: []Message{
		SystemText("sys a@b.c"), UserText("first"), AssistantText("x"), UserText("mail a@b.c"),
	}}
	m := r.MapText(func(s string) string { return s + "!" })
	if r.Messages[3].Text() != "mail a@b.c" || m.Messages[3].Text() != "mail a@b.c!" {
		t.Fatal("MapText modified the original or did not apply")
	}
	c := r.AppendContext("ctx")
	if len(r.Messages) != 4 || len(c.Messages) != 5 || c.LastUserText() != "ctx" || r.LastUserText() != "mail a@b.c" {
		t.Fatal("AppendContext")
	}
	if EstimateTokens(r) <= 0 {
		t.Fatal("estimate")
	}
}

func TestEstimateTextTokens(t *testing.T) {
	for _, tc := range []struct {
		text string
		want int
	}{
		{text: "", want: 0},
		{text: "hello", want: 2},            // (5+3)/4
		{text: "abcdefghijklmnop", want: 4}, // 16 ASCII
		{text: "你好世界", want: 4},             // one per Han character
		{text: "こんにちは", want: 5},            // Hiragana
		{text: "カタカナ", want: 4},             // Katakana
		{text: "안녕하세요", want: 5},            // Hangul
		{text: "你好hello world", want: 5},    // 2 + (11+3)/4
		{text: "café", want: 2},             // (3+3)/4 + (1+1)/2
		{text: "你好，世界！", want: 5},           // 4 Han + (2 full-width punctuation+1)/2
	} {
		if got := EstimateTextTokens(tc.text); got != tc.want {
			t.Errorf("EstimateTextTokens(%q) = %d, want %d", tc.text, got, tc.want)
		}
	}
	args := []byte(`{"q":"台北天氣"}`)
	if got := estimateBytesTokens(args); got != 4+(8+3)/4 {
		t.Errorf("estimateBytesTokens = %d, want %d", got, 4+(8+3)/4)
	}
	if got := estimateBytesTokens([]byte("caf\xc3")); got != (3+3)/4+(1+1)/2 { // invalid UTF-8 counts as U+FFFD
		t.Errorf("estimateBytesTokens of invalid utf-8 = %d, want %d", got, (3+3)/4+(1+1)/2)
	}
	long := []byte(strings.Repeat(`{"path":"internal/lexer.go"}`, 4))
	if allocs := testing.AllocsPerRun(10, func() { estimateBytesTokens(long) }); allocs != 0 {
		t.Errorf("estimateBytesTokens allocates %v times, want 0", allocs)
	}
}

func TestIsCJK(t *testing.T) {
	for r := range rune(unicode.MaxRune + 1) {
		want := unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
		if got := isCJK(r); got != want {
			t.Fatalf("isCJK(%U) = %v, want %v", r, got, want)
		}
	}
}

func TestEstimateMessageTokens_Document(t *testing.T) {
	twoPages := []byte("%PDF-1.7\n1 0 obj << /Type /Pages /Kids [2 0 R 3 0 R] >>\n" +
		"2 0 obj << /Type /Page >>\n3 0 obj <</Type/Page/Parent 1 0 R>>\n")
	for _, tc := range []struct {
		name string
		part Part
		want int
	}{
		{
			name: "pdf pages",
			part: Part{Type: PartDocument, MediaType: "application/pdf", Data: twoPages},
			want: 2 * documentPageTokens,
		},
		{
			name: "compressed pdf by size",
			part: Part{Type: PartDocument, MediaType: "application/pdf", Data: make([]byte, 3*documentPageBytes)},
			want: 3 * documentPageTokens,
		},
		{
			name: "url is one page",
			part: Part{Type: PartDocument, MediaType: "application/pdf", URL: "https://example.com/a.pdf"},
			want: documentPageTokens,
		},
		{name: "text by script", part: Part{Type: PartDocument, MediaType: "text/plain", Data: []byte("你好世界")}, want: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := Message{Role: RoleUser, Content: []Part{tc.part}}
			if got := EstimateMessageTokens(msg) - messageOverheadTokens; got != tc.want {
				t.Errorf("EstimateMessageTokens = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestNormalize(t *testing.T) {
	msgs := []Message{
		{Role: RoleAssistant, Provider: "a", Content: []Part{{Type: PartThinking, Text: "t", Signature: "s"}, TextPart("x")}},
		{Role: RoleAssistant, Provider: "b", Content: []Part{{Type: PartThinking, Text: "t", Signature: "s"}, TextPart("y")}},
	}
	out := Normalize(msgs, "a")
	if len(out[0].Content) != 2 || len(out[1].Content) != 1 || out[1].Content[0].Text != "y" {
		t.Fatalf("normalize = %+v", out)
	}
	if len(msgs[1].Content) != 2 {
		t.Fatal("input modified")
	}
}
