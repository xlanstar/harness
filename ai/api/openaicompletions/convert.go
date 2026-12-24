package openaicompletions

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"

	sdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/shared"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/cache"
	"github.com/xlanstar/harness/ai/internal/gpt"
	"github.com/xlanstar/harness/ai/internal/openaiwire"
	"github.com/xlanstar/harness/ai/internal/transcript"
)

func (m *Model) convert(req ai.ChatRequest) sdk.ChatCompletionNewParams {
	c := m.Compat
	out := sdk.ChatCompletionNewParams{Model: m.ID}
	if !c.NoStreamUsage {
		out.StreamOptions = sdk.ChatCompletionStreamOptionsParam{IncludeUsage: param.NewOpt(true)}
	}
	if n := transcript.ClampMaxTokens(req, m.ContextWindow, req.MaxTokens); n > 0 {
		if c.LegacyMaxTokens {
			out.MaxTokens = param.NewOpt(int64(n))
		} else {
			out.MaxCompletionTokens = param.NewOpt(int64(n))
		}
	}
	msgs := transcript.Prepare(req.Messages, transcript.Options{
		Provider: m.Provider, TextOnly: m.TextOnly, MaxImages: c.MaxImages, ToolID: m.toolID,
		NoDocuments: !m.Documents,
	})
	out.Messages = m.messages(msgs)
	out.Tools = functionTools(req.Tools)
	if len(out.Tools) > 0 { // OpenAI rejects tool_choice without tools
		out.ToolChoice = toolChoice(req.ToolChoice)
	}
	thinking := req.Thinking
	isToolForced := req.ToolChoice.Mode == ai.ToolChoiceRequired || req.ToolChoice.Mode == ai.ToolChoiceNamed
	if c.NoThinkingWhenToolForced && isToolForced && len(out.Tools) > 0 {
		thinking = ai.ThinkingOff
	}
	rejectsSampling := m.Reasoning && m.setReasoningEffort(&out, thinking)
	if !rejectsSampling {
		out.Temperature = openaiwire.Float(req.Temperature)
		out.TopP = openaiwire.Float(req.TopP)
	}
	if len(req.Stop) > 0 {
		out.Stop = sdk.ChatCompletionNewParamsStopUnion{OfStringArray: req.Stop}
	}
	if s := req.OutputSchema; s != nil {
		out.ResponseFormat = sdk.ChatCompletionNewParamsResponseFormatUnion{
			OfJSONSchema: &shared.ResponseFormatJSONSchemaParam{JSONSchema: shared.ResponseFormatJSONSchemaJSONSchemaParam{
				Name: s.Name, Schema: s.Schema, Strict: param.NewOpt(s.Strict),
			}},
		}
	}
	if c.PromptCacheKey {
		out.PromptCacheKey = openaiwire.CacheKey(req.CacheKey)
	}
	if c.CacheControl && m.Cache != cache.None {
		markCache(&out, m.Cache)
	}
	return out
}

// openAIToolIDLength is the longest tool call ID OpenAI accepts.
const openAIToolIDLength = 40

// toolID maps tool call IDs to what Chat Completions accepts. Responses API
// IDs ("call_…|fc_…", hundreds of characters) keep both parts within
// openAIToolIDLength, because calls made by the same turn share a call ID
// but not an item ID. Other IDs are cut to Compat.MaxToolIDLength.
func (m *Model) toolID(id string) string {
	call, item, ok := strings.Cut(id, "|")
	if !ok {
		if n := m.Compat.MaxToolIDLength; n > 0 && len(id) > n {
			return id[:n]
		}
		return id
	}
	call, item = openaiwire.SanitizeID(call), openaiwire.SanitizeID(item)
	combined := call
	if item != "" {
		combined += "_" + item
	}
	if len(combined) <= openAIToolIDLength {
		return combined
	}
	sum := sha256.Sum256([]byte(id))
	hash := hex.EncodeToString(sum[:4])
	prefix := call[:min(len(call), openAIToolIDLength-len(hash)-1)]
	return cmp.Or(prefix, "call") + "_" + hash
}

// messages converts a prepared history. Tool messages carry only text:
// the images of a run of tool results follow it in a user message.
func (m *Model) messages(msgs []ai.Message) []sdk.ChatCompletionMessageParamUnion {
	list := messageList{shouldBridge: m.Compat.AssistantAfterToolResult}
	list.messages = slices.Grow(list.messages, len(msgs)) // stays nil without messages, which omits the field
	for _, msg := range msgs {
		if msg.Role != ai.RoleTool {
			list.flushImages()
		}
		switch msg.Role {
		case ai.RoleSystem:
			list.push(m.systemMessage(msg.Text()))
		case ai.RoleUser:
			if u, ok := userMessage(msg.Content); ok {
				list.push(u)
			}
		case ai.RoleAssistant:
			if a, ok := m.assistantMessage(msg); ok {
				list.push(a)
			}
		case ai.RoleTool:
			images := toolImages(msg)
			list.pendingImages = append(list.pendingImages, images...)
			list.push(m.toolMessage(msg, len(images) > 0))
		}
	}
	list.flushImages()
	return list.messages
}

// messageList collects the messages of a request.
type messageList struct {
	messages      []sdk.ChatCompletionMessageParamUnion
	pendingImages []ai.Part // of the current run of tool messages
	shouldBridge  bool      // see bridgeMessage
	lastWasTool   bool
}

func (l *messageList) push(msg sdk.ChatCompletionMessageParamUnion) {
	bridgesToolResults := l.shouldBridge && l.lastWasTool
	if bridgesToolResults && msg.OfUser != nil {
		l.messages = append(l.messages, bridgeMessage())
	}
	l.messages = append(l.messages, msg)
	l.lastWasTool = msg.OfTool != nil
}

func (l *messageList) flushImages() {
	if len(l.pendingImages) > 0 {
		msg, _ := userMessage(l.pendingImages)
		l.push(msg)
		l.pendingImages = nil
	}
}

func (m *Model) systemMessage(text string) sdk.ChatCompletionMessageParamUnion {
	if m.Compat.DeveloperRole && m.Reasoning {
		return sdk.DeveloperMessage(text)
	}
	return sdk.SystemMessage(text)
}

// toolMessage converts the text of a tool result; hasImages tells that its
// images follow in a user message.
func (m *Model) toolMessage(msg ai.Message, hasImages bool) sdk.ChatCompletionMessageParamUnion {
	text := ai.PartsText(toolDocumentNotes(msg.Content))
	if strings.TrimSpace(text) == "" {
		text = "(no output)"
		if hasImages {
			text = "(images follow)"
		}
	}
	result := sdk.ToolMessage(text, msg.ToolCallID)
	if m.Compat.ToolResultName && msg.ToolName != "" {
		result.OfTool.SetExtraFields(map[string]any{"name": msg.ToolName})
	}
	return result
}

// userMessage converts the content of a user message, or reports false
// when nothing is left to send. Text alone is sent as a plain string.
func userMessage(parts []ai.Part) (sdk.ChatCompletionMessageParamUnion, bool) {
	// Most messages are one text, resent with every request: they skip
	// building content parts only to join them again.
	isSingleText := len(parts) == 1 && parts[0].Type == ai.PartText
	if isSingleText && parts[0].Text != "" {
		return sdk.UserMessage(parts[0].Text), true
	}
	var (
		content  []sdk.ChatCompletionContentPartUnionParam
		hasFiles bool // images or documents
	)
	for _, p := range parts {
		switch {
		case p.Type == ai.PartText && p.Text != "":
			content = append(content, sdk.TextContentPart(p.Text))
		case p.Type == ai.PartImage:
			hasFiles = true
			image := sdk.ChatCompletionContentPartImageImageURLParam{URL: openaiwire.MediaURL(p)}
			content = append(content, sdk.ImageContentPart(image))
		case p.Type == ai.PartDocument && p.URL == "":
			hasFiles = true
			content = append(content, sdk.FileContentPart(sdk.ChatCompletionContentPartFileFileParam{
				FileData: param.NewOpt(openaiwire.MediaURL(p)), Filename: param.NewOpt(transcript.DocumentName(p)),
			}))
		case p.Type == ai.PartDocument:
			note := transcript.DocumentNote(p, "the API takes inline documents only")
			content = append(content, sdk.TextContentPart(note.Text))
		}
	}
	switch {
	case len(content) == 0:
		return sdk.ChatCompletionMessageParamUnion{}, false
	case !hasFiles:
		var text strings.Builder
		for _, c := range content {
			text.WriteString(c.OfText.Text)
		}
		return sdk.UserMessage(text.String()), true
	}
	return sdk.UserMessage(content), true
}

// assistantMessage converts an assistant message, or reports false when
// nothing is left to send (servers reject empty assistant messages).
func (m *Model) assistantMessage(msg ai.Message) (sdk.ChatCompletionMessageParamUnion, bool) {
	text, thinking, signatures := assistantParts(msg.Content)
	a := &sdk.ChatCompletionAssistantMessageParam{ToolCalls: assistantToolCalls(msg.ToolCalls())}
	switch {
	case len(thinking) > 0 && m.Compat.ThinkingAsText:
		texts := []string{strings.Join(thinking, "\n\n")}
		if len(text) > 0 {
			texts = append(texts, strings.Join(text, ""))
		}
		a.Content.OfArrayOfContentParts = assistantTextParts(texts)
	case len(text) > 0:
		// A plain string: some models mirror content parts in their output.
		a.Content.OfString = param.NewOpt(strings.Join(text, ""))
	}
	isEmpty := !a.Content.OfString.Valid() && len(a.Content.OfArrayOfContentParts) == 0 && len(a.ToolCalls) == 0
	if isEmpty {
		return sdk.ChatCompletionMessageParamUnion{}, false
	}
	if extra := m.reasoningExtra(thinking, signatures); len(extra) > 0 {
		a.SetExtraFields(extra)
	}
	return sdk.ChatCompletionMessageParamUnion{OfAssistant: a}, true
}

// assistantParts returns the non-blank text and thinking of an assistant
// message, and the signatures of its thinking. Redacted thinking is left
// out.
func assistantParts(parts []ai.Part) (text, thinking, signatures []string) {
	for _, p := range parts {
		isBlank := strings.TrimSpace(p.Text) == ""
		switch {
		case p.Type == ai.PartText && !isBlank:
			text = append(text, p.Text)
		case p.Type == ai.PartThinking && !p.Redacted:
			if !isBlank {
				thinking = append(thinking, p.Text)
			}
			if p.Signature != "" {
				signatures = append(signatures, p.Signature)
			}
		}
	}
	return text, thinking, signatures
}

func assistantToolCalls(calls []ai.ToolCall) []sdk.ChatCompletionMessageToolCallUnionParam {
	var out []sdk.ChatCompletionMessageToolCallUnionParam
	for _, call := range calls {
		function := sdk.ChatCompletionMessageFunctionToolCallFunctionParam{
			Name: call.Name, Arguments: openaiwire.ObjectArgs(call.Args),
		}
		out = append(out, sdk.ChatCompletionMessageToolCallUnionParam{
			OfFunction: &sdk.ChatCompletionMessageFunctionToolCallParam{ID: call.ID, Function: function},
		})
	}
	return out
}

// reasoningExtra returns the fields that replay the reasoning of an
// assistant message, which the SDK's type lacks.
//
// Signatures hold the reasoning_details read from this provider, or the
// field its reasoning text came in (ai.Normalize drops those of other
// providers).
func (m *Model) reasoningExtra(thinking, signatures []string) map[string]any {
	extra := map[string]any{}
	if details := replayDetails(signatures); details != nil {
		extra["reasoning_details"] = details
	} else if len(thinking) > 0 && !m.Compat.ThinkingAsText {
		isReasoningField := func(signature string) bool { return slices.Contains(reasoningFields, signature) }
		if i := slices.IndexFunc(signatures, isReasoningField); i >= 0 {
			extra[signatures[i]] = strings.Join(thinking, "\n")
		}
	}
	_, hasReasoningContent := extra["reasoning_content"]
	needsReasoningContent := m.Compat.EmptyReasoningContent && m.Reasoning
	if needsReasoningContent && !hasReasoningContent {
		extra["reasoning_content"] = ""
	}
	return extra
}

func assistantTextParts(texts []string) []sdk.ChatCompletionAssistantMessageParamContentArrayOfContentPartUnion {
	var parts []sdk.ChatCompletionAssistantMessageParamContentArrayOfContentPartUnion
	for _, text := range texts {
		parts = append(parts, sdk.ChatCompletionAssistantMessageParamContentArrayOfContentPartUnion{
			OfText: &sdk.ChatCompletionContentPartTextParam{Text: text},
		})
	}
	return parts
}

// toolImages returns the images of a tool result as user content, headed by
// a note naming the call. Tool messages only carry text, so images follow
// the batch's tool messages in a user message.
func toolImages(msg ai.Message) []ai.Part {
	var out []ai.Part
	for _, p := range msg.Content {
		if p.Type == ai.PartImage {
			if out == nil {
				out = append(out, ai.TextPart("Images returned by tool call "+msg.ToolCallID+":"))
			}
			out = append(out, p)
		}
	}
	return out
}

// toolDocumentNotes returns parts with documents replaced by notes: tool
// messages carry only text, and documents do not follow them as images do.
func toolDocumentNotes(parts []ai.Part) []ai.Part {
	if !slices.ContainsFunc(parts, func(p ai.Part) bool { return p.Type == ai.PartDocument }) {
		return parts
	}
	out := make([]ai.Part, len(parts))
	for i, p := range parts {
		if p.Type == ai.PartDocument {
			p = transcript.DocumentNote(p, "tool results take text and images only")
		}
		out[i] = p
	}
	return out
}

// bridgeMessage returns the assistant message for servers that reject a
// user message right after tool results. Each call returns a new message:
// markCache modifies the messages of a request in place.
func bridgeMessage() sdk.ChatCompletionMessageParamUnion {
	return sdk.AssistantMessage("I have processed the tool results.")
}

func functionTools(decls []ai.ToolDecl) []sdk.ChatCompletionToolUnionParam {
	var out []sdk.ChatCompletionToolUnionParam
	for _, t := range decls {
		function := shared.FunctionDefinitionParam{Name: t.Name, Parameters: openaiwire.FunctionParameters(t.Schema)}
		if t.Description != "" {
			function.Description = param.NewOpt(t.Description)
		}
		out = append(out, sdk.ChatCompletionFunctionTool(function))
	}
	return out
}

func toolChoice(choice ai.ToolChoice) sdk.ChatCompletionToolChoiceOptionUnionParam {
	var out sdk.ChatCompletionToolChoiceOptionUnionParam
	switch choice.Mode {
	case ai.ToolChoiceNone:
		out.OfAuto = param.NewOpt("none")
	case ai.ToolChoiceRequired:
		out.OfAuto = param.NewOpt("required")
	case ai.ToolChoiceNamed:
		out = sdk.ToolChoiceOptionFunctionToolChoice(sdk.ChatCompletionNamedToolChoiceFunctionParam{Name: choice.Name})
	}
	return out
}

// setReasoningEffort sets the reasoning effort for thinking level t, in
// the field the server takes it in (Compat.Thinking), and reports whether
// the model then rejects sampling: OpenAI's reasoning models do unless the
// effort is "none". Sampling is a preference, so it is dropped rather than
// failing the request. Other reasoning models (Qwen, DeepSeek) take it, and
// OpenRouter drops what a model does not take itself.
func (m *Model) setReasoningEffort(out *sdk.ChatCompletionNewParams, t ai.Thinking) bool {
	off := gpt.OffEffort(m.ID)
	if m.Compat.Thinking == ThinkingFormatReasoning {
		off = gpt.EffortNone
		if _, isOverridden := m.Efforts[t]; !isOverridden && t == ai.ThinkingMax {
			// OpenRouter's efforts stop at xhigh.
			t = ai.ThinkingXHigh
		}
	}
	effort, ok := gpt.Effort(m.ID, m.Efforts, off, t)
	switch {
	case m.Compat.Thinking == ThinkingFormatReasoning:
		if ok {
			out.SetExtraFields(map[string]any{"reasoning": map[string]any{"effort": effort}})
		}
		return false
	case ok:
		out.ReasoningEffort = shared.ReasoningEffort(effort)
	}
	return gpt.IsReasoning(m.ID) && effort != gpt.EffortNone
}

// markCache sets Anthropic cache breakpoints, as OpenRouter forwards them:
// the system prompt, the last tool and the last message with text.
func markCache(out *sdk.ChatCompletionNewParams, r cache.Retention) {
	cc := map[string]any{"type": "ephemeral"}
	if r == cache.Long {
		cc["ttl"] = "1h"
	}
	markedText := func(text string) sdk.ChatCompletionContentPartTextParam {
		p := sdk.ChatCompletionContentPartTextParam{Text: text}
		p.SetExtraFields(map[string]any{"cache_control": cc})
		return p
	}
	for _, msg := range out.Messages {
		if s := msg.OfSystem; s != nil && s.Content.OfString.Valid() {
			parts := []sdk.ChatCompletionContentPartTextParam{markedText(s.Content.OfString.Value)}
			s.Content = sdk.ChatCompletionSystemMessageParamContentUnion{OfArrayOfContentParts: parts}
			break
		}
		if d := msg.OfDeveloper; d != nil && d.Content.OfString.Valid() {
			parts := []sdk.ChatCompletionContentPartTextParam{markedText(d.Content.OfString.Value)}
			d.Content = sdk.ChatCompletionDeveloperMessageParamContentUnion{OfArrayOfContentParts: parts}
			break
		}
	}
	if n := len(out.Tools); n > 0 && out.Tools[n-1].OfFunction != nil {
		out.Tools[n-1].OfFunction.SetExtraFields(map[string]any{"cache_control": cc})
	}
	for _, msg := range slices.Backward(out.Messages) {
		switch {
		case msg.OfUser != nil:
			u := &msg.OfUser.Content
			if u.OfString.Valid() {
				p := markedText(u.OfString.Value)
				u.OfString, u.OfArrayOfContentParts = param.Opt[string]{}, []sdk.ChatCompletionContentPartUnionParam{{OfText: &p}}
				return
			}
			for _, part := range slices.Backward(u.OfArrayOfContentParts) {
				if t := part.OfText; t != nil {
					*t = markedText(t.Text)
					return
				}
			}
		case msg.OfTool != nil && msg.OfTool.Content.OfString.Valid():
			t := &msg.OfTool.Content
			t.OfArrayOfContentParts = []sdk.ChatCompletionContentPartTextParam{markedText(t.OfString.Value)}
			t.OfString = param.Opt[string]{}
			return
		case msg.OfAssistant != nil && msg.OfAssistant.Content.OfString.Valid():
			a := &msg.OfAssistant.Content
			p := markedText(a.OfString.Value)
			a.OfArrayOfContentParts = []sdk.ChatCompletionAssistantMessageParamContentArrayOfContentPartUnion{{OfText: &p}}
			a.OfString = param.Opt[string]{}
			return
		}
	}
}
