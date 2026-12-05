package bedrockconverse

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/cache"
)

const (
	claudeID = "us.anthropic.claude-sonnet-4-5-20250929-v1:0"
	novaID   = "us.amazon.nova-pro-v1:0"
	llamaID  = "us.meta.llama4-maverick-17b-instruct-v1:0" // takes no cache points
)

var pngPart = ai.Part{Type: ai.PartImage, MediaType: "image/png", Data: []byte("png")}

// convertMessages converts req for model id served as testProvider, and
// returns the system prompt and each message as "role: block | block".
func convertMessages(t *testing.T, m *Model, req ai.ChatRequest) (system string, msgs []string) {
	t.Helper()
	if m.Provider == "" {
		m.Provider = testProvider
	}
	in := m.convert(req)
	var sys []string
	for _, b := range in.System {
		switch b := b.(type) {
		case *types.SystemContentBlockMemberText:
			sys = append(sys, "text "+b.Value)
		case *types.SystemContentBlockMemberCachePoint:
			sys = append(sys, cachePointString(b.Value))
		default:
			t.Fatalf("unexpected system block %T", b)
		}
	}
	for _, msg := range in.Messages {
		blocks := make([]string, len(msg.Content))
		for i, b := range msg.Content {
			blocks[i] = blockString(t, b)
		}
		msgs = append(msgs, string(msg.Role)+": "+strings.Join(blocks, " | "))
	}
	return strings.Join(sys, " | "), msgs
}

func blockString(t *testing.T, b types.ContentBlock) string {
	t.Helper()
	switch b := b.(type) {
	case *types.ContentBlockMemberText:
		return "text " + b.Value
	case *types.ContentBlockMemberImage:
		return imageString(b.Value)
	case *types.ContentBlockMemberDocument:
		return documentBlockString(b.Value)
	case *types.ContentBlockMemberCachePoint:
		return cachePointString(b.Value)
	case *types.ContentBlockMemberToolUse:
		return fmt.Sprintf(
			"tool_use %s %s %s",
			aws.ToString(b.Value.ToolUseId),
			aws.ToString(b.Value.Name),
			documentString(t, b.Value.Input),
		)
	case *types.ContentBlockMemberToolResult:
		var content []string
		for _, c := range b.Value.Content {
			switch c := c.(type) {
			case *types.ToolResultContentBlockMemberText:
				content = append(content, "text "+c.Value)
			case *types.ToolResultContentBlockMemberImage:
				content = append(content, imageString(c.Value))
			case *types.ToolResultContentBlockMemberDocument:
				content = append(content, documentBlockString(c.Value))
			default:
				t.Fatalf("unexpected tool result block %T", c)
			}
		}
		status := cmp.Or(string(b.Value.Status), "-")
		return fmt.Sprintf("tool_result %s %s [%s]", aws.ToString(b.Value.ToolUseId), status, strings.Join(content, ", "))
	case *types.ContentBlockMemberReasoningContent:
		switch r := b.Value.(type) {
		case *types.ReasoningContentBlockMemberReasoningText:
			return fmt.Sprintf("reasoning %s sig=%s", aws.ToString(r.Value.Text), aws.ToString(r.Value.Signature))
		case *types.ReasoningContentBlockMemberRedactedContent:
			return "redacted " + string(r.Value)
		}
	}
	t.Fatalf("unexpected block %T", b)
	return ""
}

func imageString(img types.ImageBlock) string {
	src, _ := img.Source.(*types.ImageSourceMemberBytes)
	if src == nil {
		return "image " + string(img.Format) + " without bytes"
	}
	return "image " + string(img.Format) + " " + string(src.Value)
}

func documentBlockString(d types.DocumentBlock) string {
	src, _ := d.Source.(*types.DocumentSourceMemberBytes)
	return fmt.Sprintf("document %s %q %s", d.Format, aws.ToString(d.Name), src.Value)
}

func cachePointString(p types.CachePointBlock) string {
	return "cache " + cmp.Or(string(p.Ttl), "default")
}

func documentString(t *testing.T, d document.Interface) string {
	t.Helper()
	b, err := d.MarshalSmithyDocument()
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestModel_convert_toolIDs(t *testing.T) {
	call := ai.ToolCall{ID: "functions.bash:0", Name: "bash", Args: json.RawMessage(`{"cmd":"ls"}`)}
	unanswered := ai.ToolCall{ID: "call|item", Name: "bash", Args: json.RawMessage(`"cut off`)}
	req := ai.ChatRequest{
		Messages: []ai.Message{
			ai.UserText("go"),
			{Role: ai.RoleAssistant, Content: []ai.Part{
				{Type: ai.PartToolCall, ToolCall: &call}, {Type: ai.PartToolCall, ToolCall: &unanswered},
			}},
			{Role: ai.RoleTool, ToolCallID: "functions.bash:0", ToolName: "bash", Content: []ai.Part{ai.TextPart("a.txt")}},
		},
		Tools: []ai.ToolDecl{{Name: "bash"}},
	}

	_, got := convertMessages(t, &Model{ID: novaID, Cache: cache.None}, req)

	// IDs are made valid for the API, the same way for calls and results;
	// a call without a result gets an error result; arguments that are not
	// an object are sent as an empty one.
	if len(got) != 3 {
		t.Fatalf("messages = %q", got)
	}
	if got[1] != `assistant: tool_use functions_bash_0 bash {"cmd":"ls"} | tool_use call_item bash {}` {
		t.Errorf("assistant = %q", got[1])
	}
	if !strings.HasPrefix(got[2], "user: tool_result functions_bash_0 - [text a.txt] | tool_result call_item - [text ") {
		t.Errorf("results = %q", got[2])
	}
}

func TestModel_convert_images(t *testing.T) {
	tests := []struct {
		name     string
		m        *Model
		part     ai.Part
		expected string
	}{
		{name: "inline png", m: &Model{ID: novaID}, part: pngPart, expected: "image png png"},
		{
			name:     "inline jpeg",
			m:        &Model{ID: novaID},
			part:     ai.Part{Type: ai.PartImage, MediaType: "image/jpeg", Data: []byte("jpg")},
			expected: "image jpeg jpg",
		},
		{
			name:     "url",
			m:        &Model{ID: novaID},
			part:     ai.Part{Type: ai.PartImage, URL: "https://example.com/a.png"},
			expected: "text [image: https://example.com/a.png]",
		},
		{
			name:     "unsupported format",
			m:        &Model{ID: novaID},
			part:     ai.Part{Type: ai.PartImage, MediaType: "image/bmp", Data: []byte("bmp")},
			expected: "text [image of type image/bmp omitted]",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.m.Cache = cache.None
			req := ai.ChatRequest{Messages: []ai.Message{
				{Role: ai.RoleUser, Content: []ai.Part{tt.part, ai.TextPart("what is it?")}},
			}}

			_, got := convertMessages(t, tt.m, req)

			if want := []string{"user: " + tt.expected + " | text what is it?"}; !slices.Equal(got, want) {
				t.Errorf("messages = %q, want %q", got, want)
			}
		})
	}

	// A text-only model gets a note instead.
	_, got := convertMessages(t, &Model{ID: llamaID, TextOnly: true}, ai.ChatRequest{Messages: []ai.Message{
		{Role: ai.RoleUser, Content: []ai.Part{pngPart}},
	}})
	if len(got) != 1 || strings.Contains(got[0], "image png") || !strings.HasPrefix(got[0], "user: text ") {
		t.Errorf("text only = %q", got)
	}
}

func TestModel_convert_errorResultImages(t *testing.T) {
	calls := []ai.Part{
		{Type: ai.PartToolCall, ToolCall: &ai.ToolCall{ID: "t1", Name: "shot", Args: json.RawMessage(`{}`)}},
		{Type: ai.PartToolCall, ToolCall: &ai.ToolCall{ID: "t2", Name: "shot", Args: json.RawMessage(`{}`)}},
	}
	req := ai.ChatRequest{
		Messages: []ai.Message{
			ai.UserText("shoot"),
			{Role: ai.RoleAssistant, Content: calls},
			{
				Role: ai.RoleTool, ToolCallID: "t1", ToolName: "shot", IsError: true,
				Content: []ai.Part{ai.TextPart("failed"), pngPart},
			},
			{Role: ai.RoleTool, ToolCallID: "t2", ToolName: "shot", Content: []ai.Part{pngPart}},
		},
		Tools: []ai.ToolDecl{{Name: "shot"}},
	}
	tests := []struct {
		name     string
		id       string
		expected string
	}{
		{
			// Claude takes no images in error results: they follow all the
			// turn's tool results.
			name: "claude",
			id:   claudeID,
			expected: "user: tool_result t1 error [text failed, text (image attached after the tool results)]" +
				" | tool_result t2 success [image png png]" +
				" | text Images from the error result of tool call t1 (shot): | image png png",
		},
		{
			name:     "other models",
			id:       novaID,
			expected: "user: tool_result t1 - [text failed, image png png] | tool_result t2 - [image png png]",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, got := convertMessages(t, &Model{ID: tt.id, Cache: cache.None}, req)

			if len(got) != 3 || got[2] != tt.expected {
				t.Errorf("results =\n%q\nwant\n%q", got, tt.expected)
			}
		})
	}
}

func TestModel_convert_documents(t *testing.T) {
	pdf := func(name string) ai.Part {
		return ai.Part{Type: ai.PartDocument, MediaType: "application/pdf", Data: []byte("pdf"), Name: name}
	}
	req := ai.ChatRequest{
		Messages: []ai.Message{
			{Role: ai.RoleUser, Content: []ai.Part{
				pdf("Q3 report.v2.pdf"), pdf("q3_report?.pdf"), pdf("q3_report!.pdf"), pdf(""),
				{Type: ai.PartDocument, MediaType: "text/markdown", Data: []byte("# a")},
				{Type: ai.PartDocument, MediaType: "application/pdf", URL: "https://x/a.pdf"},
				ai.TextPart("compare"),
			}},
			{Role: ai.RoleAssistant, Content: []ai.Part{
				{Type: ai.PartToolCall, ToolCall: &ai.ToolCall{ID: "t1", Name: "fetch", Args: json.RawMessage(`{}`)}},
				{Type: ai.PartToolCall, ToolCall: &ai.ToolCall{ID: "t2", Name: "fetch", Args: json.RawMessage(`{}`)}},
			}},
			{Role: ai.RoleTool, ToolCallID: "t1", ToolName: "fetch", Content: []ai.Part{pdf("a.pdf")}},
			{Role: ai.RoleTool, ToolCallID: "t2", ToolName: "fetch", IsError: true, Content: []ai.Part{pdf("b.pdf")}},
		},
		Tools: []ai.ToolDecl{{Name: "fetch"}},
	}

	_, got := convertMessages(t, &Model{ID: claudeID, Cache: cache.None}, req)

	// Names keep only the characters Converse takes and stay unique; URLs
	// get a note.
	wantUser := `user: document pdf "Q3 report-v2" pdf | document pdf "q3-report-" pdf` +
		` | document pdf "q3-report- (2)" pdf | document pdf "document" pdf | document md "document (2)" # a` +
		` | text (document "https://x/a.pdf" omitted:` +
		` the API takes inline PDF, Word, Excel, CSV, HTML, text and Markdown documents only)` +
		` | text compare`
	wantResults := `user: tool_result t1 success [document pdf "a" pdf]` +
		` | tool_result t2 error [text (document "b.pdf" omitted: error results take text only)]`
	if len(got) != 3 || got[0] != wantUser || got[2] != wantResults {
		t.Errorf("messages =\n%q\nwant\n%q\n%q", got, wantUser, wantResults)
	}

	// Claude 3 reads no documents.
	_, got = convertMessages(t, &Model{ID: "anthropic.claude-3-haiku-20240307-v1:0", Cache: cache.None}, req)
	if strings.Contains(got[0], "document pdf") {
		t.Errorf("claude 3 got documents: %q", got[0])
	}
}

func TestModel_convert_thinkingSignatures(t *testing.T) {
	redacted := base64.StdEncoding.EncodeToString([]byte("secret"))
	reply := ai.Message{Role: ai.RoleAssistant, Provider: testProvider, Content: []ai.Part{
		{Type: ai.PartThinking, Text: "signed", Signature: "SIG"},
		{Type: ai.PartThinking, Text: "cut short"},
		{Type: ai.PartThinking, Text: "other api", Signature: `{"type":"reasoning","id":"rs_1"}`},
		{Type: ai.PartThinking, Text: redacted, Redacted: true},
		{Type: ai.PartThinking, Text: " "},
		ai.TextPart("answer"),
	}}
	tests := []struct {
		name     string
		id       string
		history  ai.Message
		expected string
	}{
		{
			// Claude replays its signed reasoning; unsigned reasoning
			// becomes text, as Claude rejects it.
			name:     "claude",
			id:       claudeID,
			history:  reply,
			expected: "assistant: reasoning signed sig=SIG | text cut short | redacted secret | text answer",
		},
		{
			// Other models take reasoning without a signature.
			name:     "other models",
			id:       novaID,
			history:  reply,
			expected: "assistant: reasoning signed sig= | reasoning cut short sig= | redacted secret | text answer",
		},
		{
			name:     "another provider",
			id:       claudeID,
			history:  ai.Message{Role: ai.RoleAssistant, Provider: "anthropic", Content: reply.Content},
			expected: "assistant: text answer",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, got := convertMessages(t, &Model{ID: tt.id, Cache: cache.None}, ai.ChatRequest{
				Messages: []ai.Message{ai.UserText("hi"), tt.history, ai.UserText("more")},
			})

			if len(got) != 3 || got[1] != tt.expected {
				t.Errorf("messages =\n%q\nwant\n%q", got, tt.expected)
			}
		})
	}
}

func TestModel_convert_cachePoints(t *testing.T) {
	req := ai.ChatRequest{Messages: []ai.Message{
		ai.SystemText("sys"),
		ai.UserText("one"), ai.AssistantText("a"),
		ai.UserText("two"), ai.AssistantText("b"),
		ai.UserText("three"),
	}}
	tests := []struct {
		name       string
		m          *Model
		wantSystem string
		wantMarked []bool // per message
		wantPoint  string
	}{
		{
			// After the system prompt and the last two user messages.
			name:       "claude",
			m:          &Model{ID: claudeID},
			wantSystem: "text sys | cache default",
			wantMarked: []bool{false, false, true, false, true},
			wantPoint:  "cache default",
		},
		{
			name:       "claude long",
			m:          &Model{ID: claudeID, Cache: cache.Long},
			wantSystem: "text sys | cache 1h",
			wantMarked: []bool{false, false, true, false, true},
			wantPoint:  "cache 1h",
		},
		{
			// Only Claude takes the hour.
			name:       "nova long",
			m:          &Model{ID: novaID, Cache: cache.Long},
			wantSystem: "text sys | cache default",
			wantMarked: []bool{false, false, true, false, true},
			wantPoint:  "cache default",
		},
		{
			name:       "none",
			m:          &Model{ID: claudeID, Cache: cache.None},
			wantSystem: "text sys",
			wantMarked: []bool{false, false, false, false, false},
		},
		{
			name:       "model without cache points",
			m:          &Model{ID: llamaID},
			wantSystem: "text sys",
			wantMarked: []bool{false, false, false, false, false},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			system, got := convertMessages(t, tt.m, req)

			if system != tt.wantSystem {
				t.Errorf("system = %q, want %q", system, tt.wantSystem)
			}
			if len(got) != len(tt.wantMarked) {
				t.Fatalf("messages = %q", got)
			}
			for i, msg := range got {
				isMarked := strings.HasSuffix(msg, " | "+tt.wantPoint) && tt.wantPoint != ""
				if isMarked != tt.wantMarked[i] {
					t.Errorf("message %d = %q, want marked %t", i, msg, tt.wantMarked[i])
				}
			}
		})
	}
}

func TestModel_convert_withoutToolConfig(t *testing.T) {
	call := ai.ToolCall{ID: "t1", Name: "search", Args: json.RawMessage(`{"q":"go"}`)}
	req := ai.ChatRequest{Messages: []ai.Message{
		ai.UserText("find"),
		{Role: ai.RoleAssistant, Content: []ai.Part{{Type: ai.PartToolCall, ToolCall: &call}}},
		{Role: ai.RoleTool, ToolCallID: "t1", ToolName: "search", Content: []ai.Part{ai.TextPart("found")}},
		ai.SystemText("late note"),
	}}

	_, got := convertMessages(t, &Model{ID: novaID, Cache: cache.None}, req)

	// Without tools, calls and results are replayed as text, and a system
	// message after the first turn joins the user message.
	want := []string{
		"user: text find",
		`assistant: text [called tool search with {"q":"go"}]`,
		"user: text [result of tool search]\nfound | text <system>\nlate note\n</system>",
	}
	if !slices.Equal(got, want) {
		t.Errorf("messages =\n%q\nwant\n%q", got, want)
	}
}

func TestModel_additionalFields(t *testing.T) {
	const nova2ID = "us.amazon.nova-2-lite-v1:0"
	tests := []struct {
		name     string
		id       string
		level    ai.Thinking
		expected string
	}{
		{
			name:     "nova 2 minimal",
			id:       nova2ID,
			level:    ai.ThinkingMinimal,
			expected: `{"reasoningConfig":{"maxReasoningEffort":"low","type":"enabled"}}`,
		},
		{
			name:     "nova 2 max",
			id:       nova2ID,
			level:    ai.ThinkingMax,
			expected: `{"reasoningConfig":{"maxReasoningEffort":"high","type":"enabled"}}`,
		},
		{name: "nova 2 off", id: nova2ID, level: ai.ThinkingOff, expected: `{"reasoningConfig":{"type":"disabled"}}`},
		{name: "nova 2 default", id: nova2ID, expected: `{}`},
		{name: "gpt-oss max", id: "openai.gpt-oss-120b-1:0", level: ai.ThinkingMax, expected: `{"reasoning_effort":"high"}`},
		{name: "gpt minimal", id: "openai.gpt-5.5", level: ai.ThinkingMinimal, expected: `{"reasoning":{"effort":"low"}}`},
		{name: "gpt xhigh", id: "openai.gpt-5.5", level: ai.ThinkingXHigh, expected: `{"reasoning":{"effort":"xhigh"}}`},
		{name: "gpt default", id: "openai.gpt-5.5", expected: `{}`},
		{
			name: "claude adaptive max", id: "us.anthropic.claude-opus-4-6-v1", level: ai.ThinkingMax,
			expected: `{"output_config":{"effort":"max"},"thinking":{"display":"summarized","type":"adaptive"}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &Model{ID: tt.id}
			conv := converter{isClaude: strings.Contains(tt.id, "claude")}
			fields, _ := m.additionalFields(ai.ChatRequest{Thinking: tt.level}, conv, 0)
			b, err := json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != tt.expected {
				t.Errorf("fields = %s, want %s", b, tt.expected)
			}
		})
	}
}

func TestModel_convert_sampling(t *testing.T) {
	sampling := ai.ChatRequest{Temperature: new(0.5), TopP: new(0.25), Stop: []string{"END"}}
	tests := []struct {
		name            string
		id              string
		thinking        ai.Thinking
		wantTemperature *float32
		wantTopP        *float32
	}{
		{name: "nova takes both", id: novaID, wantTemperature: aws.Float32(0.5), wantTopP: aws.Float32(0.25)},
		{name: "claude 4 takes temperature", id: claudeID, wantTemperature: aws.Float32(0.5)},
		{name: "claude thinking drops sampling", id: claudeID, thinking: ai.ThinkingHigh},
		{name: "current claude drops sampling", id: "us.anthropic.claude-opus-4-8-v1"},
		{name: "openai models reason", id: "openai.gpt-oss-120b-1:0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := sampling
			req.Thinking = tt.thinking
			m := &Model{Provider: testProvider, ID: tt.id}

			config := m.convert(req).InferenceConfig

			if config == nil {
				t.Fatal("no inference configuration")
			}
			if !equalFloat(config.Temperature, tt.wantTemperature) || !equalFloat(config.TopP, tt.wantTopP) {
				t.Errorf("temperature, top p = %v, %v; want %v, %v",
					aws.ToFloat32(config.Temperature), aws.ToFloat32(config.TopP),
					aws.ToFloat32(tt.wantTemperature), aws.ToFloat32(tt.wantTopP))
			}
			if !slices.Equal(config.StopSequences, []string{"END"}) {
				t.Errorf("stop sequences = %v, want [END]", config.StopSequences)
			}
		})
	}
	if config := (&Model{Provider: testProvider, ID: novaID}).convert(ai.ChatRequest{}).InferenceConfig; config != nil {
		t.Errorf("default request has inference configuration %+v", config)
	}
}

func equalFloat(a, b *float32) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

func TestModel_convert_outputSchema(t *testing.T) {
	schema := &ai.OutputSchema{Name: "answer", Schema: json.RawMessage(`{"type":"object"}`)}
	m := &Model{Provider: testProvider, ID: "us.anthropic.claude-opus-4-6-v1"}

	in := m.convert(ai.ChatRequest{Thinking: ai.ThinkingHigh, OutputSchema: schema})

	format := in.OutputConfig.TextFormat
	jsonSchema, ok := format.Structure.(*types.OutputFormatStructureMemberJsonSchema)
	if format.Type != types.OutputFormatTypeJsonSchema || !ok ||
		aws.ToString(jsonSchema.Value.Name) != "answer" || aws.ToString(jsonSchema.Value.Schema) != `{"type":"object"}` {
		t.Errorf("text format = %+v", format)
	}
	if aws.ToString(in.OutputConfig.Effort) != "high" {
		t.Errorf("effort = %q, want the thinking effort beside the format", aws.ToString(in.OutputConfig.Effort))
	}
	fields, err := in.AdditionalModelRequestFields.MarshalSmithyDocument()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(fields), "output_config") || !strings.Contains(string(fields), `"adaptive"`) {
		t.Errorf("model request fields = %s, want thinking without output_config", fields)
	}
}
