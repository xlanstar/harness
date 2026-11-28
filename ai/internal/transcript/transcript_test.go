package transcript

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/futurenestit/harness/ai"
)

// toolCallPart returns a call of tool "t" with id.
func toolCallPart(id string) ai.Part {
	return ai.Part{Type: ai.PartToolCall, ToolCall: &ai.ToolCall{ID: id, Name: "t", Args: json.RawMessage(`{}`)}}
}

// toolResult returns the result of call id of tool "t".
func toolResult(id string, parts ...ai.Part) ai.Message {
	return ai.Message{Role: ai.RoleTool, ToolCallID: id, ToolName: "t", Content: parts}
}

// roles renders a history as role:toolCallID tokens.
func roles(msgs []ai.Message) string {
	var out []string
	for _, m := range msgs {
		s := string(m.Role)
		if m.ToolCallID != "" {
			s += ":" + m.ToolCallID
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

func TestPrepareAnswersEveryCall(t *testing.T) {
	msgs := []ai.Message{
		ai.UserText("go"),
		{Role: ai.RoleAssistant, Content: []ai.Part{toolCallPart("a"), toolCallPart("b")}},
		ai.SystemText("update"), // between the calls and their results
		toolResult("a", ai.TextPart("ok")),
		ai.UserText("next"),
		{Role: ai.RoleAssistant, Content: []ai.Part{toolCallPart("c")}},
	}
	got := Prepare(msgs, Options{})
	if r := roles(got); r != "user assistant tool:a tool:b system user assistant tool:c" {
		t.Fatalf("roles = %s", r)
	}
	if b := got[3]; !b.IsError || b.Text() != missingResultText || b.ToolName != "t" {
		t.Fatalf("synthetic result = %+v", b)
	}
}

func TestPrepareMapsIDsAndImages(t *testing.T) {
	img := ai.Part{Type: ai.PartImage, MediaType: "image/png", Data: []byte("x")}
	msgs := []ai.Message{
		{Role: ai.RoleUser, Content: []ai.Part{img, img, ai.TextPart("look")}},
		{Role: ai.RoleAssistant, Content: []ai.Part{toolCallPart("a.1")}},
		toolResult("a.1", img),
	}
	dotToUnderscore := func(id string) string { return strings.ReplaceAll(id, ".", "_") }
	got := Prepare(msgs, Options{TextOnly: true, ToolID: dotToUnderscore})
	if got[1].Content[0].ToolCall.ID != "a_1" || got[2].ToolCallID != "a_1" {
		t.Fatalf("ids = %+v", got)
	}
	if c := got[0].Content; len(c) != 2 || c[0].Text != omittedImageText || c[1].Text != "look" ||
		got[2].Content[0].Text != omittedImageText {
		t.Fatalf("images = %+v", got)
	}
	// The input is not modified.
	if msgs[1].Content[0].ToolCall.ID != "a.1" || msgs[0].Content[0].Type != ai.PartImage {
		t.Fatalf("input modified: %+v", msgs)
	}
}

func TestPrepareMaxImages(t *testing.T) {
	img := func(name string) ai.Part {
		return ai.Part{Type: ai.PartImage, MediaType: "image/png", Data: []byte(name)}
	}
	msgs := []ai.Message{
		{Role: ai.RoleUser, Content: []ai.Part{img("1"), img("2"), ai.TextPart("look")}},
		{Role: ai.RoleAssistant, Content: []ai.Part{toolCallPart("a")}},
		toolResult("a", img("3"), img("4")),
	}
	got := Prepare(msgs, Options{MaxImages: 1})
	if c := got[0].Content; len(c) != 2 || c[0].Text != droppedImageText || c[1].Text != "look" {
		t.Fatalf("first message = %+v", c)
	}
	if c := got[2].Content; len(c) != 2 || c[0].Text != droppedImageText || string(c[1].Data) != "4" {
		t.Fatalf("tool result = %+v", c)
	}
	if got := Prepare(msgs, Options{MaxImages: 4}); len(got[0].Content) != 3 || len(got[2].Content) != 2 {
		t.Fatalf("within the limit = %+v", got)
	}
	// TextOnly omits every image, whatever the limit.
	got = Prepare(msgs, Options{TextOnly: true, MaxImages: 3})
	if got[2].Content[0].Text != omittedImageText || len(got[2].Content) != 1 {
		t.Fatalf("text only = %+v", got)
	}
}

func TestPrepareNoDocuments(t *testing.T) {
	pdf := ai.Part{Type: ai.PartDocument, MediaType: "application/pdf", Data: []byte("%PDF"), Name: "report.pdf"}
	msgs := []ai.Message{{Role: ai.RoleUser, Content: []ai.Part{pdf, ai.TextPart("summarize")}}}
	if got := Prepare(msgs, Options{}); got[0].Content[0].Type != ai.PartDocument {
		t.Fatalf("documents kept by default: %+v", got)
	}
	got := Prepare(msgs, Options{NoDocuments: true})
	want := `(document "report.pdf" omitted: model does not support documents)`
	if c := got[0].Content; len(c) != 2 || c[0].Text != want || c[1].Text != "summarize" {
		t.Fatalf("content = %+v", c)
	}
	if msgs[0].Content[0].Type != ai.PartDocument {
		t.Fatalf("input modified: %+v", msgs)
	}
}

func TestDocumentNote(t *testing.T) {
	for _, tc := range []struct {
		name string
		part ai.Part
		want string
	}{
		{"by name", ai.Part{Name: "a.pdf", URL: "https://x/a.pdf"}, `(document "a.pdf" omitted: why)`},
		{"by url", ai.Part{URL: "https://x/a.pdf"}, `(document "https://x/a.pdf" omitted: why)`},
		{"unnamed", ai.Part{MediaType: "application/pdf"}, "(document omitted: why)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := DocumentNote(tc.part, "why"); got.Type != ai.PartText || got.Text != tc.want {
				t.Errorf("DocumentNote = %+v, want %q", got, tc.want)
			}
		})
	}
}

func TestDocumentName(t *testing.T) {
	for _, tc := range []struct {
		name string
		part ai.Part
		want string
	}{
		{"named", ai.Part{Name: "q3.pdf", MediaType: "application/pdf"}, "q3.pdf"},
		{"pdf", ai.Part{MediaType: "application/pdf"}, "document.pdf"},
		{"unknown format", ai.Part{MediaType: "application/x-thing"}, "document"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := DocumentName(tc.part); got != tc.want {
				t.Errorf("DocumentName = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSplitErrorImages(t *testing.T) {
	img := ai.Part{Type: ai.PartImage, MediaType: "image/png", Data: []byte("x")}
	msg := toolResult("a", ai.TextPart("failed"), img, img)
	if _, after := SplitErrorImages(msg); after != nil {
		t.Fatal("split a successful result")
	}
	msg.IsError = true
	content, after := SplitErrorImages(msg)
	if len(content) != 2 || content[1].Text != movedImageText ||
		len(after) != 3 || !strings.Contains(after[0].Text, "tool call a (t)") {
		t.Fatalf("content = %+v, after = %+v", content, after)
	}
}

func TestMaxTokens(t *testing.T) {
	req := ai.ChatRequest{Messages: []ai.Message{ai.UserText(strings.Repeat("x", 400_000))}}
	input := ai.EstimateTokens(req) // 100_004
	for _, tc := range []struct{ window, max, want int }{
		{0, 32000, 32000},                                    // unknown window
		{200_000, 32000, 32000},                              // fits
		{120_000, 32000, 120_000 - input - safetyTokens},     // clamped to the room left
		{input + safetyTokens + minOutput - 1, 32000, 32000}, // no room: sent as is, to overflow
	} {
		if got := ClampMaxTokens(req, tc.window, tc.max); got != tc.want {
			t.Errorf("MaxTokens(window %d, %d) = %d, want %d", tc.window, tc.max, got, tc.want)
		}
	}
}
