package googlegenai

import (
	"encoding/base64"
	"encoding/json"
	"math"
	"strings"

	"google.golang.org/genai"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/internal/claude"
	"github.com/xlanstar/harness/ai/internal/transcript"
)

// Gemini's roles.
const (
	roleUser  = "user"
	roleModel = "model"
)

// convert builds the SDK request.
func (m *Model) convert(req ai.ChatRequest) ([]*genai.Content, *genai.GenerateContentConfig) {
	opts := transcript.Options{Provider: m.Provider, MaxImages: m.Compat.MaxImages}
	if isGemini3(m.ID) {
		// Gemini 3 pairs calls and responses by ID, in the form Claude's
		// IDs take (as pi).
		opts.ToolID = claude.ToolID
	}
	msgs := transcript.Prepare(req.Messages, opts)
	c := converter{provider: m.Provider, isGemini3: isGemini3(m.ID)}
	system, contents := c.messages(msgs)
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = m.MaxOutput
	}
	config := &genai.GenerateContentConfig{
		SystemInstruction: system,
		MaxOutputTokens:   int32(min(max(maxTokens, 0), math.MaxInt32)),
		StopSequences:     req.Stop,
		ThinkingConfig:    thinkingConfig(m.ID, req.Thinking),
	}
	if req.Temperature != nil {
		config.Temperature = new(float32(*req.Temperature))
	}
	if req.TopP != nil {
		config.TopP = new(float32(*req.TopP))
	}
	if s := req.OutputSchema; s != nil {
		// Name and Strict do not apply: Gemini always constrains.
		config.ResponseMIMEType, config.ResponseJsonSchema = "application/json", s.Schema
	}
	if len(req.Tools) > 0 { // tool_config without tools is rejected
		config.Tools = []*genai.Tool{{FunctionDeclarations: functionDeclarations(req.Tools)}}
		config.ToolConfig = toolConfig(req.ToolChoice)
	}
	return contents, config
}

func functionDeclarations(decls []ai.ToolDecl) []*genai.FunctionDeclaration {
	out := make([]*genai.FunctionDeclaration, 0, len(decls))
	for _, t := range decls {
		out = append(out, &genai.FunctionDeclaration{
			Name: t.Name, Description: t.Description, ParametersJsonSchema: objectSchema(t.Schema),
		})
	}
	return out
}

// objectSchema returns raw as function parameters, which must be an object
// schema: schemas from other sources (MCP) may omit the type.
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

func toolConfig(choice ai.ToolChoice) *genai.ToolConfig {
	calling := &genai.FunctionCallingConfig{}
	switch choice.Mode {
	case ai.ToolChoiceAuto:
		return nil
	case ai.ToolChoiceNone:
		calling.Mode = genai.FunctionCallingConfigModeNone
	case ai.ToolChoiceRequired:
		calling.Mode = genai.FunctionCallingConfigModeAny
	case ai.ToolChoiceNamed:
		calling.Mode, calling.AllowedFunctionNames = genai.FunctionCallingConfigModeAny, []string{choice.Name}
	}
	return &genai.ToolConfig{FunctionCallingConfig: calling}
}

// converter converts a prepared history for one model.
type converter struct {
	provider string
	// isGemini3 reports a model that takes tool call IDs and media in
	// function responses; older models get neither.
	isGemini3 bool
	// toolNames maps call IDs to tool names, for results without a name:
	// Gemini pairs responses with calls by name.
	toolNames map[string]string
}

// messages converts a prepared history. Leading system messages become the
// system instruction; later ones (Loadout differences) become user text, as
// the API has no system role in contents.
func (c *converter) messages(msgs []ai.Message) (system *genai.Content, out []*genai.Content) {
	var i int
	for ; i < len(msgs) && msgs[i].Role == ai.RoleSystem; i++ {
		if t := msgs[i].Text(); strings.TrimSpace(t) != "" {
			if system == nil {
				system = &genai.Content{}
			}
			system.Parts = append(system.Parts, &genai.Part{Text: t})
		}
	}
	c.toolNames = map[string]string{}
	for i < len(msgs) {
		msg := msgs[i]
		i++
		switch msg.Role {
		case ai.RoleSystem:
			if t := msg.Text(); strings.TrimSpace(t) != "" {
				out = appendContent(out, roleUser, []*genai.Part{{Text: "<system>\n" + t + "\n</system>"}})
			}
		case ai.RoleUser:
			out = appendContent(out, roleUser, c.userParts(msg.Content))
		case ai.RoleAssistant:
			out = appendContent(out, roleModel, c.modelParts(msg))
		case ai.RoleTool:
			// A turn's function responses go in one content, as the API
			// pairs them with the turn's calls.
			results := []ai.Message{msg}
			for ; i < len(msgs) && msgs[i].Role == ai.RoleTool; i++ {
				results = append(results, msgs[i])
			}
			responses, media := c.functionResponses(results)
			out = appendContent(out, roleUser, responses)
			out = appendContent(out, roleUser, media)
		}
	}
	return system, out
}

// appendContent appends a content of role with parts, dropping it when
// empty.
func appendContent(out []*genai.Content, role string, parts []*genai.Part) []*genai.Content {
	if len(parts) == 0 {
		return out
	}
	return append(out, &genai.Content{Role: role, Parts: parts})
}

func (c *converter) userParts(parts []ai.Part) []*genai.Part {
	var out []*genai.Part
	for _, p := range parts {
		switch p.Type {
		case ai.PartText:
			if strings.TrimSpace(p.Text) != "" {
				out = append(out, &genai.Part{Text: p.Text})
			}
		case ai.PartImage, ai.PartDocument:
			out = append(out, mediaPart(p))
		}
	}
	return out
}

// modelParts converts an assistant message. Thought signatures are replayed
// to the provider that produced them only, and only in Gemini's form: other
// APIs' signatures (Claude's, OpenAI's) are dropped.
func (c *converter) modelParts(msg ai.Message) []*genai.Part {
	isSameProvider := msg.Provider == "" || msg.Provider == c.provider
	signatureOf := func(p ai.Part) []byte {
		if !isSameProvider {
			return nil
		}
		return parseSignature(p.Signature)
	}
	var out []*genai.Part
	for _, p := range msg.Content {
		sig := signatureOf(p)
		switch p.Type {
		case ai.PartText:
			// A signed part may have no text, and must be replayed anyway.
			if strings.TrimSpace(p.Text) != "" || sig != nil {
				out = append(out, &genai.Part{Text: p.Text, ThoughtSignature: sig})
			}
		case ai.PartThinking:
			hasContent := strings.TrimSpace(p.Text) != "" || sig != nil
			if !p.Redacted && hasContent {
				out = append(out, &genai.Part{Text: p.Text, Thought: true, ThoughtSignature: sig})
			}
		case ai.PartToolCall:
			if call := p.ToolCall; call != nil {
				c.toolNames[call.ID] = call.Name
				fc := &genai.FunctionCall{Name: call.Name, Args: objectArgs(call.Args)}
				if c.isGemini3 {
					fc.ID = call.ID
				}
				out = append(out, &genai.Part{FunctionCall: fc, ThoughtSignature: sig})
			}
		case ai.PartImage, ai.PartDocument:
			out = append(out, mediaPart(p))
		}
	}
	return out
}

// objectArgs returns raw as an object, or an empty one when it is not a
// JSON object (arguments cut off by the output limit): the API takes only
// objects.
func objectArgs(raw json.RawMessage) map[string]any {
	var args map[string]any
	if json.Unmarshal(raw, &args) != nil || args == nil {
		return map[string]any{}
	}
	return args
}

// functionResponses converts the results of a turn's tool calls. Gemini 3
// takes images and documents in the responses; older models get them in
// media, a user content that follows the responses (as pi).
func (c *converter) functionResponses(results []ai.Message) (responses, media []*genai.Part) {
	for _, msg := range results {
		var texts []string
		var attached []*genai.Part
		for _, p := range msg.Content {
			switch p.Type {
			case ai.PartText:
				texts = append(texts, p.Text)
			case ai.PartImage, ai.PartDocument:
				part := mediaPart(p)
				if part.Text != "" { // a document the API does not take
					texts = append(texts, part.Text)
					continue
				}
				attached = append(attached, part)
			}
		}
		output := strings.Join(texts, "\n")
		switch {
		case strings.TrimSpace(output) != "":
		case len(attached) > 0:
			output = "(see attached files)"
		default:
			output = "(no output)"
		}
		key := "output"
		if msg.IsError {
			key = "error"
		}
		name := msg.ToolName
		if name == "" {
			name = c.toolNames[msg.ToolCallID]
		}
		fr := &genai.FunctionResponse{Name: name, Response: map[string]any{key: output}}
		if c.isGemini3 {
			fr.ID = msg.ToolCallID
			fr.Parts = functionResponseParts(attached)
		} else if len(attached) > 0 {
			media = append(media, &genai.Part{Text: "Files from the result of tool call " + msg.ToolCallID + " (" + name + "):"})
			media = append(media, attached...)
		}
		responses = append(responses, &genai.Part{FunctionResponse: fr})
	}
	return responses, media
}

func functionResponseParts(parts []*genai.Part) []*genai.FunctionResponsePart {
	var out []*genai.FunctionResponsePart
	for _, p := range parts {
		switch {
		case p.InlineData != nil:
			out = append(out, &genai.FunctionResponsePart{InlineData: &genai.FunctionResponseBlob{
				MIMEType: p.InlineData.MIMEType, Data: p.InlineData.Data,
			}})
		case p.FileData != nil:
			out = append(out, &genai.FunctionResponsePart{FileData: &genai.FunctionResponseFileData{
				MIMEType: p.FileData.MIMEType, FileURI: p.FileData.FileURI,
			}})
		}
	}
	return out
}

// mediaPart converts an image or document: inline data, or a file by URL.
// Documents the API does not read (formats other than PDF and text) become
// a note. File names are not sent: the API takes none for inline data.
func mediaPart(p ai.Part) *genai.Part {
	if p.Type == ai.PartDocument && !isReadableDocument(p.MediaType) {
		return &genai.Part{Text: transcript.DocumentNote(p, "the API takes PDF and text documents only").Text}
	}
	if p.URL != "" {
		return &genai.Part{FileData: &genai.FileData{FileURI: p.URL, MIMEType: p.MediaType}}
	}
	return &genai.Part{InlineData: &genai.Blob{MIMEType: p.MediaType, Data: p.Data}}
}

// isReadableDocument reports whether Gemini reads documents of mediaType:
// PDF natively, and text formats as text.
func isReadableDocument(mediaType string) bool {
	return mediaType == "application/pdf" || strings.HasPrefix(mediaType, "text/")
}

// signature is the form of Gemini's thought signatures on parts: a JSON
// object, so that other APIs tell it apart (Claude's signatures are not
// JSON; OpenAI's are objects without this field, or arrays).
type signature struct {
	ThoughtSignature []byte `json:"thoughtSignature"`
}

// formatSignature returns the part signature of a thought signature, or ""
// for none.
func formatSignature(sig []byte) string {
	if len(sig) == 0 {
		return ""
	}
	b, err := json.Marshal(signature{ThoughtSignature: sig})
	if err != nil {
		return ""
	}
	return string(b)
}

// parseSignature returns the thought signature of a part signature, or nil
// when s is empty or another API's.
func parseSignature(s string) []byte {
	if sig, ok := parseFormattedSignature(s); ok {
		return sig
	}
	var sig signature
	if s == "" || json.Unmarshal([]byte(s), &sig) != nil {
		return nil
	}
	return sig.ThoughtSignature
}

// parseFormattedSignature decodes a part signature exactly as
// formatSignature writes it, or returns false: it skips the JSON decoder
// and its copy of s, as every request replays the signatures of the
// history. Escapes and line breaks are left to the decoder.
func parseFormattedSignature(s string) ([]byte, bool) {
	encoded, ok := strings.CutPrefix(s, `{"thoughtSignature":"`)
	if !ok {
		return nil, false
	}
	encoded, ok = strings.CutSuffix(encoded, `"}`)
	if !ok || strings.ContainsAny(encoded, "\"\\\r\n") {
		return nil, false
	}
	sig, err := base64.StdEncoding.DecodeString(encoded)
	return sig, err == nil
}
