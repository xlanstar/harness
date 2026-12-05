package bedrockconverse

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"path"
	"slices"
	"strings"
	"unicode"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	smithydoc "github.com/aws/smithy-go/document"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/cache"
	"github.com/xlanstar/harness/ai/internal/claude"
	"github.com/xlanstar/harness/ai/internal/effort"
	"github.com/xlanstar/harness/ai/internal/gpt"
	"github.com/xlanstar/harness/ai/internal/transcript"
)

func (m *Model) convert(req ai.ChatRequest) *bedrockruntime.ConverseStreamInput {
	// Converse has no "none" tool choice. Without tool blocks in the history
	// sending no tool configuration meets it; with them the API requires the
	// configuration, and dropping it would also turn the history into text
	// and break the prompt cache, so the tools stay with the auto choice.
	conv := converter{
		isClaude:      claude.IsModel(m.ID),
		documentNames: map[string]bool{},
		hasToolConfig: len(req.Tools) > 0 &&
			(req.ToolChoice.Mode != ai.ToolChoiceNone || hasToolBlocks(req.Messages)),
	}
	in := &bedrockruntime.ConverseStreamInput{ModelId: aws.String(m.ID)}
	msgs := transcript.Prepare(req.Messages, transcript.Options{
		Provider: m.Provider, TextOnly: m.TextOnly, MaxImages: m.Compat.MaxImages, ToolID: claude.ToolID,
		NoDocuments: !hasDocuments(m.ID),
	})
	in.System, in.Messages = conv.messages(msgs)
	if m.Cache != cache.None && supportsCachePoints(m.ID) {
		markCache(in, m.cachePoint(conv.isClaude))
	}
	if conv.hasToolConfig {
		in.ToolConfig = toolConfig(req)
	}
	fields, maxTokens := m.additionalFields(req, conv, m.maxTokens(req))
	if s := req.OutputSchema; s != nil {
		in.OutputConfig = outputConfig(*s, fields)
	}
	if len(fields) > 0 {
		in.AdditionalModelRequestFields = document.NewLazyDocument(fields)
	}
	in.InferenceConfig = m.inferenceConfig(req, conv, maxTokens)
	return in
}

// inferenceConfig returns the output limit, sampling and stop sequences,
// or nil when there are none. Sampling is a preference, so it is dropped
// where the request would be rejected for it: OpenAI models always reason,
// and Claude follows claude.Sampling.
func (m *Model) inferenceConfig(req ai.ChatRequest, conv converter, maxTokens int) *types.InferenceConfiguration {
	temperature, topP := req.Temperature, req.TopP
	switch {
	case conv.isClaude:
		isForced := req.ToolChoice.Mode == ai.ToolChoiceRequired || req.ToolChoice.Mode == ai.ToolChoiceNamed
		temperature, topP = claude.Sampling(m.ID, claude.ThinkingFor(m.ID, req.Thinking, isForced), temperature, topP)
	case isGPT(m.ID):
		temperature, topP = nil, nil
	}
	config := types.InferenceConfiguration{StopSequences: req.Stop}
	if maxTokens > 0 {
		config.MaxTokens = aws.Int32(int32(min(maxTokens, math.MaxInt32)))
	}
	if temperature != nil {
		config.Temperature = aws.Float32(float32(*temperature))
	}
	if topP != nil {
		config.TopP = aws.Float32(float32(*topP))
	}
	hasLimits := config.MaxTokens != nil || len(config.StopSequences) > 0
	hasSampling := config.Temperature != nil || config.TopP != nil
	if !hasLimits && !hasSampling {
		return nil
	}
	return &config
}

// outputConfig returns the structured output format of s. A Claude effort
// in fields moves beside it: the model request fields would otherwise carry
// a second output_config.
func outputConfig(s ai.OutputSchema, fields map[string]any) *types.OutputConfig {
	config := &types.OutputConfig{TextFormat: &types.OutputFormat{
		Type: types.OutputFormatTypeJsonSchema,
		Structure: &types.OutputFormatStructureMemberJsonSchema{Value: types.JsonSchemaDefinition{
			Name: aws.String(s.Name), Schema: aws.String(string(s.Schema)),
		}},
	}}
	if output, ok := fields["output_config"].(map[string]any); ok {
		if effort, ok := output["effort"].(string); ok {
			config.Effort = aws.String(effort)
			delete(fields, "output_config")
		}
	}
	return config
}

// maxTokens returns the request's limit, else the model's default, kept
// within the context window when it is set. Zero sends none.
func (m *Model) maxTokens(req ai.ChatRequest) int {
	n := req.MaxTokens
	if n <= 0 {
		n = m.MaxOutput
	}
	if m.ContextWindow > 0 {
		n = transcript.ClampMaxTokens(req, m.ContextWindow, n)
	}
	return n
}

// hasToolBlocks reports whether msgs have tool calls or results.
func hasToolBlocks(msgs []ai.Message) bool {
	for _, msg := range msgs {
		if msg.Role == ai.RoleTool || len(msg.ToolCalls()) > 0 {
			return true
		}
	}
	return false
}

type converter struct {
	isClaude      bool
	hasToolConfig bool // false: render tool calls and results as text
	// documentNames are the names given to the request's documents, which
	// must differ.
	documentNames map[string]bool
}

// messages converts a prepared history. Leading system messages become the
// system prompt; later ones become user text.
func (c converter) messages(msgs []ai.Message) (system []types.SystemContentBlock, out []types.Message) {
	var i int
	for ; i < len(msgs) && msgs[i].Role == ai.RoleSystem; i++ {
		if t := msgs[i].Text(); strings.TrimSpace(t) != "" {
			system = append(system, &types.SystemContentBlockMemberText{Value: t})
		}
	}
	for _, msg := range msgs[i:] {
		switch msg.Role {
		case ai.RoleSystem:
			if t := msg.Text(); strings.TrimSpace(t) != "" {
				note := &types.ContentBlockMemberText{Value: "<system>\n" + t + "\n</system>"}
				out = appendBlocks(out, types.ConversationRoleUser, []types.ContentBlock{note})
			}
		case ai.RoleUser:
			out = appendBlocks(out, types.ConversationRoleUser, c.contentBlocks(msg.Content))
		case ai.RoleAssistant:
			out = appendBlocks(out, types.ConversationRoleAssistant, c.contentBlocks(msg.Content))
		case ai.RoleTool:
			// Claude takes only text in error results: their images follow
			// the turn's tool results.
			var after []ai.Part
			if c.isClaude && c.hasToolConfig {
				msg.Content, after = transcript.SplitErrorImages(msg)
			}
			out = appendBlocks(out, types.ConversationRoleUser, []types.ContentBlock{c.toolResultBlock(msg)})
			out = appendBlocks(out, types.ConversationRoleUser, c.contentBlocks(after))
		}
	}
	return system, out
}

// appendBlocks appends blocks to msgs as a message of role. Consecutive
// messages of the same role are merged, and tool results go first in their
// user message, as the API requires.
func appendBlocks(
	msgs []types.Message, role types.ConversationRole, blocks []types.ContentBlock,
) []types.Message {
	if len(blocks) == 0 {
		return msgs
	}
	n := len(msgs)
	if n == 0 || msgs[n-1].Role != role {
		return append(msgs, types.Message{Role: role, Content: blocks})
	}
	prev := &msgs[n-1]
	if !isToolResult(blocks[0]) {
		prev.Content = append(prev.Content, blocks...)
		return msgs
	}
	var nResults int
	for nResults < len(prev.Content) && isToolResult(prev.Content[nResults]) {
		nResults++
	}
	prev.Content = slices.Concat(prev.Content[:nResults:nResults], blocks, prev.Content[nResults:])
	return msgs
}

func isToolResult(b types.ContentBlock) bool {
	_, ok := b.(*types.ContentBlockMemberToolResult)
	return ok
}

func (c converter) contentBlocks(parts []ai.Part) []types.ContentBlock {
	var out []types.ContentBlock
	for _, p := range parts {
		switch p.Type {
		case ai.PartText:
			if strings.TrimSpace(p.Text) != "" {
				out = append(out, &types.ContentBlockMemberText{Value: p.Text})
			}
		case ai.PartImage:
			if img, ok := imageBlock(p); ok {
				out = append(out, &types.ContentBlockMemberImage{Value: img})
			} else {
				out = append(out, &types.ContentBlockMemberText{Value: imagePlaceholder(p)})
			}
		case ai.PartDocument:
			if doc, ok := c.documentBlock(p); ok {
				out = append(out, &types.ContentBlockMemberDocument{Value: doc})
			} else {
				out = append(out, &types.ContentBlockMemberText{Value: documentNote(p)})
			}
		case ai.PartThinking:
			if b := c.reasoningBlock(p); b != nil {
				out = append(out, b)
			}
		case ai.PartToolCall:
			if b := c.toolUseBlock(p.ToolCall); b != nil {
				out = append(out, b)
			}
		}
	}
	return out
}

// toolUseBlock returns the replay of call, as text without a tool
// configuration, or nil for a part without a call.
func (c converter) toolUseBlock(call *ai.ToolCall) types.ContentBlock {
	switch {
	case call == nil:
		return nil
	case !c.hasToolConfig:
		return &types.ContentBlockMemberText{Value: fmt.Sprintf("[called tool %s with %s]", call.Name, call.Args)}
	}
	return &types.ContentBlockMemberToolUse{Value: types.ToolUseBlock{
		ToolUseId: aws.String(call.ID),
		Name:      aws.String(call.Name),
		Input:     document.NewLazyDocument(objectArgs(call.Args)),
	}}
}

// reasoningBlock returns the replay of a thinking part, or nil. Encrypted
// reasoning (Claude's redacted thinking, OpenAI's on Bedrock) is replayed
// as is. Claude needs the signature of its reasoning: unsigned Claude
// thinking (a stream cut short) becomes text. Other models take reasoning
// text without a signature field. Data in another API's form (JSON) is
// dropped.
func (c converter) reasoningBlock(p ai.Part) types.ContentBlock {
	isOtherAPI := p.Signature != "" && !claude.IsSignature(p.Signature)
	isBlank := strings.TrimSpace(p.Text) == ""
	switch {
	case p.Redacted:
		data, err := base64.StdEncoding.DecodeString(p.Text)
		if err != nil || len(data) == 0 {
			return nil
		}
		return &types.ContentBlockMemberReasoningContent{
			Value: &types.ReasoningContentBlockMemberRedactedContent{Value: data},
		}
	case isOtherAPI, isBlank:
		return nil
	case !c.isClaude:
		return &types.ContentBlockMemberReasoningContent{Value: &types.ReasoningContentBlockMemberReasoningText{
			Value: types.ReasoningTextBlock{Text: aws.String(p.Text)},
		}}
	case p.Signature == "":
		return &types.ContentBlockMemberText{Value: p.Text}
	}
	return &types.ContentBlockMemberReasoningContent{Value: &types.ReasoningContentBlockMemberReasoningText{
		Value: types.ReasoningTextBlock{Text: aws.String(p.Text), Signature: aws.String(p.Signature)},
	}}
}

func (c converter) toolResultBlock(msg ai.Message) types.ContentBlock {
	if !c.hasToolConfig {
		text := msg.Text()
		if strings.TrimSpace(text) == "" {
			text = "(no output)"
		}
		return &types.ContentBlockMemberText{Value: fmt.Sprintf("[result of tool %s]\n%s", msg.ToolName, text)}
	}
	var content []types.ToolResultContentBlock
	for _, p := range msg.Content {
		switch p.Type {
		case ai.PartText:
			if strings.TrimSpace(p.Text) != "" {
				content = append(content, &types.ToolResultContentBlockMemberText{Value: p.Text})
			}
		case ai.PartImage:
			if img, ok := imageBlock(p); ok {
				content = append(content, &types.ToolResultContentBlockMemberImage{Value: img})
			} else {
				content = append(content, &types.ToolResultContentBlockMemberText{Value: imagePlaceholder(p)})
			}
		case ai.PartDocument:
			content = append(content, c.toolResultDocument(msg, p))
		}
	}
	if len(content) == 0 {
		content = []types.ToolResultContentBlock{&types.ToolResultContentBlockMemberText{Value: "(no output)"}}
	}
	block := types.ToolResultBlock{ToolUseId: aws.String(msg.ToolCallID), Content: content}
	// The status field is only accepted by Claude models.
	if c.isClaude {
		block.Status = types.ToolResultStatusSuccess
		if msg.IsError {
			block.Status = types.ToolResultStatusError
		}
	}
	return &types.ContentBlockMemberToolResult{Value: block}
}

// imageBlock returns an image Converse takes inline, or false for images it
// cannot take: URLs and unsupported formats.
func imageBlock(p ai.Part) (types.ImageBlock, bool) {
	var f types.ImageFormat
	switch p.MediaType {
	case "image/png":
		f = types.ImageFormatPng
	case "image/jpeg", "image/jpg":
		f = types.ImageFormatJpeg
	case "image/gif":
		f = types.ImageFormatGif
	case "image/webp":
		f = types.ImageFormatWebp
	default:
		return types.ImageBlock{}, false
	}
	if len(p.Data) == 0 {
		return types.ImageBlock{}, false
	}
	return types.ImageBlock{Format: f, Source: &types.ImageSourceMemberBytes{Value: p.Data}}, true
}

// imagePlaceholder stands in for an image Converse cannot take (a URL, an
// unsupported format).
func imagePlaceholder(p ai.Part) string {
	if p.URL != "" {
		return "[image: " + p.URL + "]"
	}
	return "[image of type " + p.MediaType + " omitted]"
}

// objectArgs returns raw as a document, or an empty object when it is not a
// JSON object (arguments cut off by the output limit): the API takes only
// objects.
func objectArgs(raw json.RawMessage) any {
	if v, err := toDocument(raw); err == nil {
		if obj, ok := v.(map[string]any); ok {
			return obj
		}
	}
	return map[string]any{}
}

// objectSchema returns a tool input schema with a top-level "type":"object".
func objectSchema(raw json.RawMessage) any {
	v, err := toDocument(raw)
	obj, ok := v.(map[string]any)
	if err != nil || !ok {
		obj = map[string]any{}
	}
	obj["type"] = "object"
	return obj
}

// toDocument converts JSON to a document value, keeping numbers exact.
func toDocument(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return smithyNumbers(v), nil
}

// smithyNumbers replaces the JSON numbers in v with document numbers, in
// place.
func smithyNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		return smithydoc.Number(x)
	case map[string]any:
		for k, e := range x {
			x[k] = smithyNumbers(e)
		}
	case []any:
		for i, e := range x {
			x[i] = smithyNumbers(e)
		}
	}
	return v
}

// cachePoint returns the cache point to mark. Only Claude takes the one hour
// TTL of cache.Long.
func (m *Model) cachePoint(isClaude bool) types.CachePointBlock {
	point := types.CachePointBlock{Type: types.CachePointTypeDefault}
	if m.Cache == cache.Long && isClaude {
		point.Ttl = types.CacheTTLOneHour
	}
	return point
}

// markCache adds cache points as the Anthropic API places its breakpoints:
// after the system prompt and the last two user messages.
func markCache(in *bedrockruntime.ConverseStreamInput, point types.CachePointBlock) {
	if len(in.System) > 0 {
		in.System = append(in.System, &types.SystemContentBlockMemberCachePoint{Value: point})
	}
	var marked int
	for i, msg := range slices.Backward(in.Messages) {
		if msg.Role != types.ConversationRoleUser {
			continue
		}
		in.Messages[i].Content = append(in.Messages[i].Content, &types.ContentBlockMemberCachePoint{Value: point})
		if marked++; marked == 2 {
			break
		}
	}
}

func toolConfig(req ai.ChatRequest) *types.ToolConfiguration {
	config := &types.ToolConfiguration{}
	for _, t := range req.Tools {
		spec := types.ToolSpecification{
			Name:        aws.String(t.Name),
			InputSchema: &types.ToolInputSchemaMemberJson{Value: document.NewLazyDocument(objectSchema(t.Schema))},
		}
		if t.Description != "" {
			spec.Description = aws.String(t.Description)
		}
		config.Tools = append(config.Tools, &types.ToolMemberToolSpec{Value: spec})
	}
	switch req.ToolChoice.Mode {
	case ai.ToolChoiceRequired:
		config.ToolChoice = &types.ToolChoiceMemberAny{}
	case ai.ToolChoiceNamed:
		named := types.SpecificToolChoice{Name: aws.String(req.ToolChoice.Name)}
		config.ToolChoice = &types.ToolChoiceMemberTool{Value: named}
	}
	return config
}

// additionalFields returns the reasoning configuration of the model family
// with m.AdditionalFields applied over it, and maxTokens raised above a
// Claude thinking budget.
func (m *Model) additionalFields(req ai.ChatRequest, conv converter, maxTokens int) (map[string]any, int) {
	fields := map[string]any{}
	switch {
	case conv.isClaude:
		isForced := req.ToolChoice.Mode == ai.ToolChoiceRequired || req.ToolChoice.Mode == ai.ToolChoiceNamed
		t := claude.ThinkingFor(m.ID, req.Thinking, isForced)
		t.Interleaved = t.Interleaved && conv.hasToolConfig
		maps.Copy(fields, t.Fields())
		if maxTokens > 0 {
			maxTokens = t.FitMaxTokens(maxTokens)
		}
	case isNova2(m.ID):
		switch req.Thinking {
		case ai.ThinkingDefault:
		case ai.ThinkingOff:
			fields["reasoningConfig"] = map[string]any{"type": "disabled"}
		default:
			level := effort.Clamp(req.Thinking, ai.ThinkingLow, ai.ThinkingMedium, ai.ThinkingHigh)
			fields["reasoningConfig"] = map[string]any{"type": "enabled", "maxReasoningEffort": string(level)}
		}
	case isGPT(m.ID):
		// gpt-oss takes a flat reasoning_effort, GPT-5 and later a nested
		// one; neither has an off level, so off is the lowest effort.
		value, ok := gpt.Effort(m.ID, nil, gpt.EffortLow, req.Thinking)
		switch {
		case !ok:
		case strings.Contains(m.ID, "gpt-oss"):
			fields["reasoning_effort"] = value
		default:
			fields["reasoning"] = map[string]any{"effort": value}
		}
	}
	maps.Copy(fields, m.AdditionalFields)
	return fields, maxTokens
}

// documentBlock returns a document Converse takes inline, or false for
// documents it cannot take: URLs and unsupported formats.
func (c converter) documentBlock(p ai.Part) (types.DocumentBlock, bool) {
	format := strings.TrimPrefix(transcript.DocumentExtension(p.MediaType), ".")
	if format == "" || len(p.Data) == 0 {
		return types.DocumentBlock{}, false
	}
	return types.DocumentBlock{
		Name:   aws.String(c.documentName(p)),
		Format: types.DocumentFormat(format),
		Source: &types.DocumentSourceMemberBytes{Value: p.Data},
	}, true
}

// documentName returns the name of document p in the form Converse takes
// (letters, digits, single spaces, hyphens, parentheses and brackets),
// numbered when another document of the request has it.
func (c converter) documentName(p ai.Part) string {
	name := transcript.DocumentName(p)
	name = strings.TrimSuffix(name, path.Ext(name))
	name = strings.Join(strings.Fields(strings.Map(documentNameRune, name)), " ")
	if name == "" {
		name = "document"
	}
	unique := name
	for n := 2; c.documentNames[unique]; n++ {
		unique = fmt.Sprintf("%s (%d)", name, n)
	}
	c.documentNames[unique] = true
	return unique
}

func documentNameRune(r rune) rune {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', strings.ContainsRune("-()[]", r):
		return r
	case unicode.IsSpace(r):
		return ' '
	}
	return '-'
}

// toolResultDocument returns document p of a tool result, or a note for
// documents Converse does not take, and in Claude's error results, which
// take text only.
func (c converter) toolResultDocument(msg ai.Message, p ai.Part) types.ToolResultContentBlock {
	if c.isClaude && msg.IsError {
		return &types.ToolResultContentBlockMemberText{Value: transcript.DocumentNote(p, "error results take text only").Text}
	}
	if doc, ok := c.documentBlock(p); ok {
		return &types.ToolResultContentBlockMemberDocument{Value: doc}
	}
	return &types.ToolResultContentBlockMemberText{Value: documentNote(p)}
}

// documentNote stands in for a document Converse cannot take.
func documentNote(p ai.Part) string {
	const reason = "the API takes inline PDF, Word, Excel, CSV, HTML, text and Markdown documents only"
	return transcript.DocumentNote(p, reason).Text
}
