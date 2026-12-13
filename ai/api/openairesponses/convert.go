package openairesponses

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"slices"
	"strings"

	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/cache"
	"github.com/xlanstar/harness/ai/internal/gpt"
	"github.com/xlanstar/harness/ai/internal/openaiwire"
	"github.com/xlanstar/harness/ai/internal/transcript"
)

// minOutputTokens is the smallest max_output_tokens the API accepts.
const minOutputTokens = 16

// maxIDLength is the longest item ID, and part of a tool call ID, the API
// accepts.
const maxIDLength = 64

func (m *Model) convert(req ai.ChatRequest) responses.ResponseNewParams {
	out := responses.ResponseNewParams{Model: m.ID, Store: param.NewOpt(false)}
	if n := transcript.ClampMaxTokens(req, m.ContextWindow, req.MaxTokens); n > 0 {
		out.MaxOutputTokens = param.NewOpt(int64(max(n, minOutputTokens)))
	}
	msgs := transcript.Prepare(req.Messages, transcript.Options{
		Provider: m.Provider, MaxImages: m.Compat.MaxImages, ToolID: toolID,
	})
	out.Input = responses.ResponseNewParamsInputUnion{OfInputItemList: m.inputItems(msgs)}
	out.Tools = functionTools(req.Tools)
	if len(out.Tools) > 0 { // a tool choice without tools may be rejected
		out.ToolChoice = toolChoice(req.ToolChoice)
	}
	isReasoning := m.Reasoning && m.setReasoning(&out, req.Thinking)
	// Reasoning models reject sampling while they reason; it is a
	// preference, so it is dropped rather than failing the request.
	if !isReasoning && !m.Compat.NoSampling {
		out.Temperature = openaiwire.Float(req.Temperature)
		out.TopP = openaiwire.Float(req.TopP)
	}
	if s := req.OutputSchema; s != nil {
		format := responses.ResponseFormatTextConfigParamOfJSONSchema(s.Name, openaiwire.SchemaObject(*s))
		format.OfJSONSchema.Strict = param.NewOpt(s.Strict)
		out.Text.Format = format
	}
	out.PromptCacheKey = openaiwire.CacheKey(req.CacheKey)
	if m.Cache == cache.Long && !m.Compat.NoCacheRetention {
		out.PromptCacheRetention = responses.ResponseNewParamsPromptCacheRetention24h
	}
	return out
}

// inputItems converts a prepared history. System messages are sent in
// place, so an update keeps the cached prefix; reasoning models take them
// with the developer role.
func (m *Model) inputItems(msgs []ai.Message) responses.ResponseInputParam {
	systemRole := responses.EasyInputMessageRoleSystem
	if m.Reasoning {
		systemRole = responses.EasyInputMessageRoleDeveloper
	}
	var input responses.ResponseInputParam
	for _, msg := range msgs {
		switch msg.Role {
		case ai.RoleSystem:
			if t := msg.Text(); strings.TrimSpace(t) != "" {
				input = append(input, responses.ResponseInputItemParamOfMessage(t, systemRole))
			}
		case ai.RoleUser:
			if item, ok := userItem(msg.Content); ok {
				input = append(input, item)
			}
		case ai.RoleAssistant:
			input = append(input, m.assistantItems(msg)...)
		case ai.RoleTool:
			input = append(input, toolOutputItem(msg))
		}
	}
	return input
}

// toolID maps tool call IDs to what the API accepts: letters, digits, "_"
// and "-", at most maxIDLength characters per part of "call_id|item_id".
func toolID(id string) string {
	call, item, ok := strings.Cut(id, "|")
	if !ok {
		return toolIDPart(id)
	}
	return toolIDPart(call) + "|" + toolIDPart(item)
}

func toolIDPart(s string) string {
	s = openaiwire.SanitizeID(s)
	return strings.TrimRight(s[:min(len(s), maxIDLength)], "_")
}

// userItem converts the content of a user message, or reports false when
// nothing is left to send.
func userItem(parts []ai.Part) (responses.ResponseInputItemUnionParam, bool) {
	var content responses.ResponseInputMessageContentListParam
	for _, p := range parts {
		switch p.Type {
		case ai.PartText:
			if p.Text != "" {
				text := &responses.ResponseInputTextParam{Text: p.Text}
				content = append(content, responses.ResponseInputContentUnionParam{OfInputText: text})
			}
		case ai.PartImage:
			content = append(content, responses.ResponseInputContentUnionParam{OfInputImage: &responses.ResponseInputImageParam{
				ImageURL: param.NewOpt(openaiwire.MediaURL(p)), Detail: responses.ResponseInputImageDetailAuto,
			}})
		case ai.PartDocument:
			file := &responses.ResponseInputFileParam{}
			if p.URL != "" {
				file.FileURL = param.NewOpt(p.URL)
			} else {
				file.FileData, file.Filename = param.NewOpt(openaiwire.MediaURL(p)), param.NewOpt(transcript.DocumentName(p))
			}
			content = append(content, responses.ResponseInputContentUnionParam{OfInputFile: file})
		}
	}
	if len(content) == 0 {
		return responses.ResponseInputItemUnionParam{}, false
	}
	return responses.ResponseInputItemParamOfMessage(content, responses.EasyInputMessageRoleUser), true
}

// assistantItems converts an assistant message to output items.
//
// Reasoning items are replayed only when an item they led to follows them
// in the message, and not from an aborted reply: the API rejects a
// reasoning item without its following item. Message and function call
// item IDs are kept only for this provider, which knows them.
func (m *Model) assistantItems(msg ai.Message) []responses.ResponseInputItemUnionParam {
	isSameProvider := msg.Provider == m.Provider
	isAborted := msg.StopReason == ai.StopAborted
	var out []responses.ResponseInputItemUnionParam
	for i, p := range msg.Content {
		switch p.Type {
		case ai.PartThinking:
			isFollowed := slices.ContainsFunc(msg.Content[i+1:], func(q ai.Part) bool { return q.Type != ai.PartThinking })
			isReplayable := isFollowed && !isAborted
			if raw, ok := reasoningItem(p.Signature); ok && isReplayable {
				out = append(out, param.Override[responses.ResponseInputItemUnionParam](raw))
			}
		case ai.PartText:
			if strings.TrimSpace(p.Text) == "" {
				continue
			}
			if sig, ok := parseTextSignature(p.Signature); ok && isSameProvider {
				out = append(out, outputMessageItem(p.Text, sig))
			} else {
				out = append(out, responses.ResponseInputItemParamOfMessage(p.Text, responses.EasyInputMessageRoleAssistant))
			}
		case ai.PartToolCall:
			call := p.ToolCall
			if call == nil {
				continue
			}
			callID, itemID, _ := strings.Cut(call.ID, "|")
			fc := &responses.ResponseFunctionToolCallParam{
				CallID: callID, Name: call.Name, Arguments: openaiwire.ObjectArgs(call.Args),
			}
			if isSameProvider && strings.HasPrefix(itemID, "fc_") {
				fc.ID = param.NewOpt(itemID)
			}
			out = append(out, responses.ResponseInputItemUnionParam{OfFunctionCall: fc})
		}
	}
	return out
}

// outputMessageItem replays text as the message item it came in.
func outputMessageItem(text string, sig textSignature) responses.ResponseInputItemUnionParam {
	content := &responses.ResponseOutputTextParam{
		Text: text, Annotations: []responses.ResponseOutputTextAnnotationUnionParam{},
	}
	return responses.ResponseInputItemUnionParam{OfOutputMessage: &responses.ResponseOutputMessageParam{
		ID:      sig.ID,
		Status:  responses.ResponseOutputMessageStatusCompleted,
		Phase:   responses.ResponseOutputMessagePhase(sig.Phase),
		Content: []responses.ResponseOutputMessageContentUnionParam{{OfOutputText: content}},
	}}
}

// textSignature is the signature of a text part: the ID and phase of the
// message item it came in.
type textSignature struct {
	V     int    `json:"v"`
	ID    string `json:"id"`
	Phase string `json:"phase,omitempty"`
}

// parseTextSignature parses the signature of a text part, or reports
// false for other data.
func parseTextSignature(s string) (textSignature, bool) {
	var sig textSignature
	if json.Unmarshal([]byte(s), &sig) != nil {
		return textSignature{}, false
	}
	hasValidID := sig.ID != "" && len(sig.ID) <= maxIDLength
	if sig.V != 1 || !hasValidID {
		return textSignature{}, false
	}
	return sig, true
}

// replayedReasoning is a reasoning item with the fields an input item
// takes. It spares building and sorting a map for every replayed item; the
// fields are sorted by name, as a map encodes them, so the bytes sent stay
// the same.
type replayedReasoning struct {
	Content          []any  `json:"content,omitempty"`
	EncryptedContent string `json:"encrypted_content,omitempty"`
	ID               string `json:"id"`
	Summary          []any  `json:"summary"`
	Type             string `json:"type"`
}

// reasoningItem returns the reasoning item a thinking signature holds, with
// the fields an input item takes, or false for other data (another API's).
func reasoningItem(sig string) (json.RawMessage, bool) {
	// Decoded into a struct rather than a map: v2 matches names exactly, as
	// a map would, without allocating an entry per field.
	var item struct {
		Type             string `json:"type"`
		ID               any    `json:"id"`
		EncryptedContent any    `json:"encrypted_content"`
		Summary          any    `json:"summary"`
		Content          any    `json:"content"`
	}
	if jsonv2.Unmarshal([]byte(sig), &item) != nil {
		return nil, false
	}
	if item.Type != "reasoning" || asString(item.ID) == "" {
		return nil, false
	}
	out := replayedReasoning{
		EncryptedContent: asString(item.EncryptedContent), ID: asString(item.ID), Summary: []any{}, Type: "reasoning",
	}
	if s, ok := item.Summary.([]any); ok {
		out.Summary = s
	}
	if c, ok := item.Content.([]any); ok && len(c) > 0 {
		out.Content = c
	}
	b, err := json.Marshal(out)
	return b, err == nil
}

// toolOutputItem converts a tool result. Text alone is sent as a string;
// with images or documents, as a list of items.
func toolOutputItem(msg ai.Message) responses.ResponseInputItemUnionParam {
	callID, _, _ := strings.Cut(msg.ToolCallID, "|")
	text := msg.Text()
	var items responses.ResponseFunctionCallOutputItemListParam
	for _, p := range msg.Content {
		switch p.Type {
		case ai.PartImage:
			image := &responses.ResponseInputImageContentParam{
				ImageURL: param.NewOpt(openaiwire.MediaURL(p)), Detail: responses.ResponseInputImageContentDetailAuto,
			}
			items = append(items, responses.ResponseFunctionCallOutputItemUnionParam{OfInputImage: image})
		case ai.PartDocument:
			file := &responses.ResponseInputFileContentParam{}
			if p.URL != "" {
				file.FileURL = param.NewOpt(p.URL)
			} else {
				file.FileData, file.Filename = param.NewOpt(openaiwire.MediaURL(p)), param.NewOpt(transcript.DocumentName(p))
			}
			items = append(items, responses.ResponseFunctionCallOutputItemUnionParam{OfInputFile: file})
		}
	}
	out := &responses.ResponseInputItemFunctionCallOutputParam{CallID: param.NewOpt(callID)}
	switch {
	case len(items) == 0 && strings.TrimSpace(text) == "":
		out.Output.OfString = param.NewOpt("(no output)")
	case len(items) == 0:
		out.Output.OfString = param.NewOpt(text)
	default:
		if strings.TrimSpace(text) != "" {
			textItem := &responses.ResponseInputTextContentParam{Text: text}
			items = slices.Insert(items, 0, responses.ResponseFunctionCallOutputItemUnionParam{OfInputText: textItem})
		}
		out.Output.OfResponseFunctionCallOutputItemArray = items
	}
	return responses.ResponseInputItemUnionParam{OfFunctionCallOutput: out}
}

func functionTools(decls []ai.ToolDecl) []responses.ToolUnionParam {
	var out []responses.ToolUnionParam
	for _, t := range decls {
		// strict defaults to true, which rejects schemas that are not
		// written for it (optional properties, open objects).
		tool := &responses.FunctionToolParam{
			Name: t.Name, Parameters: openaiwire.FunctionParameters(t.Schema), Strict: param.NewOpt(false),
		}
		if t.Description != "" {
			tool.Description = param.NewOpt(t.Description)
		}
		out = append(out, responses.ToolUnionParam{OfFunction: tool})
	}
	return out
}

func toolChoice(choice ai.ToolChoice) responses.ResponseNewParamsToolChoiceUnion {
	var out responses.ResponseNewParamsToolChoiceUnion
	switch choice.Mode {
	case ai.ToolChoiceNone:
		out.OfToolChoiceMode = param.NewOpt(responses.ToolChoiceOptionsNone)
	case ai.ToolChoiceRequired:
		out.OfToolChoiceMode = param.NewOpt(responses.ToolChoiceOptionsRequired)
	case ai.ToolChoiceNamed:
		out.OfFunctionTool = &responses.ToolChoiceFunctionParam{Name: choice.Name}
	}
	return out
}

// setReasoning sets the reasoning effort for thinking level t and reports
// whether the model reasons. Unless the effort is "none", the reasoning
// summary and the encrypted reasoning are requested, to show and to replay.
func (m *Model) setReasoning(out *responses.ResponseNewParams, t ai.Thinking) bool {
	effort, ok := gpt.Effort(m.ID, m.Efforts, gpt.OffEffort(m.ID), t)
	if ok && effort == string(shared.ReasoningEffortNone) {
		out.Reasoning = shared.ReasoningParam{Effort: shared.ReasoningEffortNone}
		return false
	}
	out.Reasoning = shared.ReasoningParam{Effort: shared.ReasoningEffort(effort), Summary: shared.ReasoningSummaryAuto}
	out.Include = []responses.ResponseIncludable{responses.ResponseIncludableReasoningEncryptedContent}
	return true
}

func asString(v any) string { s, _ := v.(string); return s }
