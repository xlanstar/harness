package anthropicmessages

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/param"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/cache"
	"github.com/xlanstar/harness/ai/internal/claude"
	"github.com/xlanstar/harness/ai/internal/transcript"
)

// convert builds the SDK request, with tools named as names sends them,
// and the betas it needs.
func (m *Model) convert(req ai.ChatRequest, names toolNames) (sdk.MessageNewParams, []string) {
	out := sdk.MessageNewParams{Model: m.ID, MaxTokens: int64(m.maxTokens(req))}
	msgs := transcript.Prepare(req.Messages, transcript.Options{
		Provider: m.Provider, ToolID: claude.ToolID, MaxImages: m.Compat.MaxImages,
		NoDocuments: !claude.HasDocuments(m.ID),
	})
	out.System, out.Messages = convertMessages(msgs, names)
	if p := m.Compat.SystemPreamble; p != "" {
		out.System = slices.Insert(out.System, 0, sdk.TextBlockParam{Text: p})
	}
	if cc, ok := m.cacheControl(); ok {
		markCache(&out, cc)
	}
	out.Tools = toolParams(req.Tools, names)
	if len(out.Tools) > 0 { // Anthropic rejects tool_choice without tools
		out.ToolChoice = toolChoice(req.ToolChoice, names)
	}
	isForced := req.ToolChoice.Mode == ai.ToolChoiceRequired || req.ToolChoice.Mode == ai.ToolChoiceNamed
	thinking := claude.ThinkingFor(m.ID, req.Thinking, isForced)
	betas := setThinking(&out, thinking)
	setSampling(&out, m.ID, thinking, req)
	if s := req.OutputSchema; s != nil {
		var schema map[string]any
		_ = json.Unmarshal(s.Schema, &schema) // Validate checked it is an object
		out.OutputConfig.Format = sdk.JSONOutputFormatParam{Schema: schema}
	}
	return out, betas
}

// setSampling sets the sampling settings the model takes. SDK v2 has no
// temperature and top_p fields, as current models reject them; older
// models still take them.
func setSampling(out *sdk.MessageNewParams, id string, t claude.Thinking, req ai.ChatRequest) {
	out.StopSequences = req.Stop
	temperature, topP := claude.Sampling(id, t, req.Temperature, req.TopP)
	extra := map[string]any{}
	if temperature != nil {
		extra["temperature"] = *temperature
	}
	if topP != nil {
		extra["top_p"] = *topP
	}
	if len(extra) > 0 {
		out.SetExtraFields(extra)
	}
}

// maxTokens returns the request's limit, else the model's default, kept
// within the context window when it is set.
func (m *Model) maxTokens(req ai.ChatRequest) int {
	n := req.MaxTokens
	if n <= 0 {
		n = m.maxOutput()
	}
	if m.ContextWindow > 0 {
		n = transcript.ClampMaxTokens(req, m.ContextWindow, n)
	}
	return n
}

// convertMessages converts a prepared history. Leading system messages
// become the system prompt; later ones (Loadout differences) become user
// text: the API takes mid-conversation system messages only from some
// models, and only right after a user turn.
func convertMessages(msgs []ai.Message, names toolNames) (system []sdk.TextBlockParam, out []sdk.MessageParam) {
	var i int
	for ; i < len(msgs) && msgs[i].Role == ai.RoleSystem; i++ {
		if t := msgs[i].Text(); strings.TrimSpace(t) != "" {
			system = append(system, sdk.TextBlockParam{Text: t})
		}
	}
	for _, msg := range msgs[i:] {
		switch msg.Role {
		case ai.RoleSystem:
			if t := msg.Text(); strings.TrimSpace(t) != "" {
				note := sdk.NewTextBlock("<system>\n" + t + "\n</system>")
				out = appendMessage(out, sdk.NewUserMessage(note))
			}
		case ai.RoleUser:
			out = appendMessage(out, sdk.NewUserMessage(contentBlocks(msg.Content, names)...))
		case ai.RoleAssistant:
			out = appendMessage(out, sdk.NewAssistantMessage(contentBlocks(msg.Content, names)...))
		case ai.RoleTool:
			// Error results take only text: their images follow the turn's
			// tool results.
			content, after := transcript.SplitErrorImages(msg)
			msg.Content = content
			out = appendMessage(out, sdk.NewUserMessage(toolResultBlock(msg)))
			out = appendMessage(out, sdk.NewUserMessage(contentBlocks(after, names)...))
		}
	}
	return system, out
}

// appendMessage appends a user or assistant message to msgs, dropping it
// when empty. Consecutive messages of the same role are merged, and tool
// results go first in their user message, as the API requires.
func appendMessage(msgs []sdk.MessageParam, msg sdk.MessageParam) []sdk.MessageParam {
	blocks := *blocksOf(&msg)
	if len(blocks) == 0 {
		return msgs
	}
	n := len(msgs)
	if n == 0 || *msgs[n-1].GetRole() != *msg.GetRole() {
		return append(msgs, msg)
	}
	prev := blocksOf(&msgs[n-1])
	if blocks[0].OfToolResult == nil {
		*prev = append(*prev, blocks...)
		return msgs
	}
	var nResults int
	for nResults < len(*prev) && (*prev)[nResults].OfToolResult != nil {
		nResults++
	}
	*prev = slices.Concat((*prev)[:nResults:nResults], blocks, (*prev)[nResults:])
	return msgs
}

// blocksOf returns the content of a user or assistant message, which
// convertMessages builds only.
func blocksOf(msg *sdk.MessageParam) *[]sdk.ContentBlockParamUnion {
	if msg.OfAssistant != nil {
		return &msg.OfAssistant.Content
	}
	return &msg.OfUser.Content
}

func contentBlocks(parts []ai.Part, names toolNames) []sdk.ContentBlockParamUnion {
	var out []sdk.ContentBlockParamUnion
	for _, p := range parts {
		switch p.Type {
		case ai.PartText:
			if strings.TrimSpace(p.Text) != "" {
				out = append(out, sdk.NewTextBlock(p.Text))
			}
		case ai.PartImage:
			out = append(out, sdk.ContentBlockParamUnion{OfImage: imageBlock(p)})
		case ai.PartDocument:
			if doc, ok := documentBlock(p); ok {
				out = append(out, sdk.ContentBlockParamUnion{OfDocument: doc})
			} else {
				out = append(out, sdk.NewTextBlock(documentNote(p).Text))
			}
		case ai.PartThinking:
			if b, ok := thinkingBlock(p); ok {
				out = append(out, b)
			}
		case ai.PartToolCall:
			if c := p.ToolCall; c != nil {
				out = append(out, sdk.NewToolUseBlock(c.ID, objectArgs(c.Args), names.wire(c.Name)))
			}
		}
	}
	return out
}

// thinkingBlock returns the replay of a thinking part, or false. Data in
// another API's form (JSON) is dropped: a provider name can serve several
// APIs. Unsigned thinking (a stream cut short) cannot be replayed as
// thinking and becomes text.
func thinkingBlock(p ai.Part) (sdk.ContentBlockParamUnion, bool) {
	switch {
	case p.Redacted:
		if claude.IsSignature(p.Text) {
			return sdk.NewRedactedThinkingBlock(p.Text), true
		}
	case claude.IsSignature(p.Signature):
		return sdk.NewThinkingBlock(p.Signature, p.Text), true
	case p.Signature == "" && strings.TrimSpace(p.Text) != "":
		return sdk.NewTextBlock(p.Text), true
	}
	return sdk.ContentBlockParamUnion{}, false
}

func imageBlock(p ai.Part) *sdk.ImageBlockParam {
	if p.URL != "" {
		return &sdk.ImageBlockParam{Source: sdk.ImageBlockParamSourceUnion{
			OfURL: &sdk.URLImageSourceParam{URL: p.URL},
		}}
	}
	return &sdk.ImageBlockParam{Source: sdk.ImageBlockParamSourceUnion{OfBase64: &sdk.Base64ImageSourceParam{
		MediaType: sdk.Base64ImageSourceMediaType(p.MediaType),
		Data:      base64.StdEncoding.EncodeToString(p.Data),
	}}}
}

// documentBlock returns a document the API takes (PDF, inline or by URL,
// and inline plain text), or false.
func documentBlock(p ai.Part) (*sdk.DocumentBlockParam, bool) {
	doc := &sdk.DocumentBlockParam{}
	if p.Name != "" {
		doc.Title = sdk.String(p.Name)
	}
	switch {
	case p.MediaType == "application/pdf" && p.URL != "":
		doc.Source.OfURL = &sdk.URLPDFSourceParam{URL: p.URL}
	case p.MediaType == "application/pdf" && len(p.Data) > 0:
		doc.Source.OfBase64 = &sdk.Base64PDFSourceParam{Data: base64.StdEncoding.EncodeToString(p.Data)}
	case p.MediaType == "text/plain" && len(p.Data) > 0:
		doc.Source.OfText = &sdk.PlainTextSourceParam{Data: string(p.Data)}
	default:
		return nil, false
	}
	return doc, true
}

func documentNote(p ai.Part) ai.Part {
	return transcript.DocumentNote(p, "the API takes PDF and plain text documents only")
}

func toolResultBlock(msg ai.Message) sdk.ContentBlockParamUnion {
	var content []sdk.ToolResultBlockParamContentUnion
	for _, p := range msg.Content {
		switch p.Type {
		case ai.PartText:
			if strings.TrimSpace(p.Text) != "" {
				text := &sdk.TextBlockParam{Text: p.Text}
				content = append(content, sdk.ToolResultBlockParamContentUnion{OfText: text})
			}
		case ai.PartImage:
			content = append(content, sdk.ToolResultBlockParamContentUnion{OfImage: imageBlock(p)})
		case ai.PartDocument:
			content = append(content, toolResultDocument(msg, p))
		}
	}
	if len(content) == 0 {
		content = []sdk.ToolResultBlockParamContentUnion{{OfText: &sdk.TextBlockParam{Text: "(no output)"}}}
	}
	block := &sdk.ToolResultBlockParam{ToolUseID: msg.ToolCallID, Content: content}
	if msg.IsError {
		block.IsError = sdk.Bool(true)
	}
	return sdk.ContentBlockParamUnion{OfToolResult: block}
}

// toolResultDocument returns document p of a tool result, or a note for
// documents the API does not take, and in error results, which take text
// only.
func toolResultDocument(msg ai.Message, p ai.Part) sdk.ToolResultBlockParamContentUnion {
	if doc, ok := documentBlock(p); ok && !msg.IsError {
		return sdk.ToolResultBlockParamContentUnion{OfDocument: doc}
	}
	note := documentNote(p)
	if msg.IsError {
		note = transcript.DocumentNote(p, "error results take text only")
	}
	return sdk.ToolResultBlockParamContentUnion{OfText: &sdk.TextBlockParam{Text: note.Text}}
}

// objectArgs returns raw, or {} when it is not a JSON object (arguments cut
// off by the output limit): the API takes only objects.
func objectArgs(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	opensObject := len(trimmed) > 0 && trimmed[0] == '{'
	if opensObject && json.Valid(trimmed) {
		return raw
	}
	return json.RawMessage("{}")
}

// cacheControl returns the cache breakpoint marker, or false for cache.None.
func (m *Model) cacheControl() (sdk.CacheControlEphemeralParam, bool) {
	cc := sdk.NewCacheControlEphemeralParam()
	switch m.Cache {
	case cache.None:
		return cc, false
	case cache.Long:
		cc.TTL = sdk.CacheControlEphemeralTTLTTL1h
	}
	return cc, true
}

// markCache sets the prompt cache breakpoints: the system prompt (which
// also covers the tools, they render before it) and the last two user
// messages. The cache lookup only walks back about 20 blocks from a
// breakpoint; a tool loop can add more than that per turn, so the previous
// request's breakpoint is kept to hit what it wrote.
func markCache(out *sdk.MessageNewParams, cc sdk.CacheControlEphemeralParam) {
	if n := len(out.System); n > 0 {
		out.System[n-1].CacheControl = cc
	}
	var marked int
	for _, msg := range slices.Backward(out.Messages) {
		if msg.OfUser == nil {
			continue
		}
		content := msg.OfUser.Content
		if p := content[len(content)-1].GetCacheControl(); p != nil {
			*p = cc
		}
		if marked++; marked == 2 {
			break
		}
	}
}

func toolParams(decls []ai.ToolDecl, names toolNames) []sdk.ToolUnionParam {
	if len(decls) == 0 {
		return nil // an empty list would be sent as "tools": []
	}
	out := make([]sdk.ToolUnionParam, 0, len(decls))
	for _, t := range decls {
		tool := &sdk.ToolParam{
			Name:        names.wire(t.Name),
			InputSchema: param.Override[sdk.ToolInputSchemaParam](objectSchema(t.Schema)),
			// Stream the arguments as they are generated rather than after
			// the whole call, which matters for calls that carry documents.
			EagerInputStreaming: sdk.Bool(true),
		}
		if t.Description != "" {
			tool.Description = sdk.String(t.Description)
		}
		out = append(out, sdk.ToolUnionParam{OfTool: tool})
	}
	return out
}

// objectSchema returns raw as a tool input schema. The API requires a
// top-level "type":"object", which schemas from other sources (MCP) may
// omit; raw is passed through unchanged when it is already well formed.
func objectSchema(raw json.RawMessage) json.RawMessage {
	if isObjectSchema(raw) {
		return raw
	}
	var schema map[string]any
	if json.Unmarshal(raw, &schema) != nil || schema == nil {
		return json.RawMessage(`{"type":"object"}`)
	}
	if schema["type"] == "object" {
		return raw
	}
	schema["type"] = "object"
	b, err := json.Marshal(schema)
	if err != nil {
		return json.RawMessage(`{"type":"object"}`)
	}
	return b
}

// isObjectSchema reports whether raw is a JSON object whose "type" is
// "object" and which decoding into a map[string]any accepts, without that
// decoding, which every request would repeat for every tool.
func isObjectSchema(raw []byte) bool {
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil || string(top["type"]) != `"object"` {
		return false
	}
	return !mayOverflowFloat64(raw)
}

// mayOverflowFloat64 reports whether raw may hold a number beyond float64,
// which decoding into any rejects. Only an exponent or 309 integer digits
// write one; digits in strings may report one that is not there.
func mayOverflowFloat64(raw []byte) bool {
	var digits int
	for _, c := range raw {
		switch {
		case c >= '0' && c <= '9':
			if digits++; digits >= 309 {
				return true
			}
			continue
		case (c == 'e' || c == 'E') && digits > 0:
			return true
		}
		digits = 0
	}
	return false
}

func toolChoice(choice ai.ToolChoice, names toolNames) sdk.ToolChoiceUnionParam {
	switch choice.Mode {
	case ai.ToolChoiceNone:
		return sdk.ToolChoiceUnionParam{OfNone: &sdk.ToolChoiceNoneParam{}}
	case ai.ToolChoiceRequired:
		return sdk.ToolChoiceUnionParam{OfAny: &sdk.ToolChoiceAnyParam{}}
	case ai.ToolChoiceNamed:
		return sdk.ToolChoiceParamOfTool(names.wire(choice.Name))
	}
	return sdk.ToolChoiceUnionParam{}
}

// toolNames maps the request's tool names to the names they are sent
// under (Compat.ToolNames) and back. The zero value sends every name as
// it is.
type toolNames struct{ toWire, fromWire map[string]string }

func newToolNames(spellings []string, decls []ai.ToolDecl) toolNames {
	if len(spellings) == 0 || len(decls) == 0 {
		return toolNames{}
	}
	names := toolNames{toWire: map[string]string{}, fromWire: map[string]string{}}
	for _, spelling := range spellings {
		var match string
		var nMatches int
		for _, d := range decls {
			if strings.EqualFold(d.Name, spelling) {
				match = d.Name
				nMatches++
			}
		}
		if nMatches == 1 && match != spelling {
			names.toWire[match] = spelling
			names.fromWire[spelling] = match
		}
	}
	return names
}

func (n toolNames) wire(name string) string { return cmp.Or(n.toWire[name], name) }

func (n toolNames) local(name string) string { return cmp.Or(n.fromWire[name], name) }

// setThinking sets the thinking configuration of out, whose max_tokens and
// tools are set, and returns the betas it needs.
func setThinking(out *sdk.MessageNewParams, t claude.Thinking) []string {
	switch t.Mode {
	case claude.ModeDisabled:
		out.Thinking = sdk.ThinkingConfigParamUnion{OfDisabled: &sdk.ThinkingConfigDisabledParam{}}
	case claude.ModeBetweenTools:
		out.Thinking = sdk.ThinkingConfigParamUnion{OfBetweenTools: &sdk.ThinkingConfigBetweenToolsParam{}}
	case claude.ModeAdaptive:
		out.Thinking = sdk.ThinkingConfigParamUnion{OfAdaptive: &sdk.ThinkingConfigAdaptiveParam{
			Display: claude.ThinkingDisplay,
		}}
		out.OutputConfig.Effort = sdk.OutputConfigEffort(t.Effort)
	case claude.ModeBudget:
		out.Thinking = sdk.ThinkingConfigParamUnion{OfEnabled: &sdk.ThinkingConfigEnabledParam{
			BudgetTokens: int64(t.Budget), Display: claude.ThinkingDisplay,
		}}
		out.MaxTokens = int64(t.FitMaxTokens(int(out.MaxTokens)))
		if t.Interleaved && len(out.Tools) > 0 {
			return []string{claude.InterleavedBeta}
		}
	}
	return nil
}
