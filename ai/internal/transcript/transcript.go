// Package transcript prepares a provider-neutral history for one API, the
// rules every adapter shares (pi's transform-messages): what another
// provider produced, tool call IDs, unpaired tool calls, and images and
// documents the target cannot take, or too many images.
package transcript

import (
	"slices"
	"strconv"

	"github.com/xlanstar/harness/ai"
)

// Placeholders for content the target cannot take.
const (
	omittedImageText  = "(image omitted: model does not support images)"
	droppedImageText  = "(image omitted: too many images)"
	missingResultText = "No result provided"
	movedImageText    = "(image attached after the tool results)"
	movedImagesHeader = "Images from the error result of tool call "
)

// Options describe the target of a request.
type Options struct {
	// Provider is the target's provider name: thinking of other providers
	// is dropped (ai.Normalize).
	Provider string
	// TextOnly replaces images with a note.
	TextOnly bool
	// MaxImages is the most images the target takes; the oldest beyond it
	// are replaced with a note. 0 is no limit.
	MaxImages int
	// NoDocuments replaces documents with a note, for models that do not
	// read them.
	NoDocuments bool
	// ToolID maps tool call IDs to the form the API accepts; calls and their
	// results map the same way, so pairs stay matched. Nil keeps them.
	ToolID func(string) string
}

// Prepare returns msgs ready to convert for the target. The input is not
// modified.
//
// Besides the mappings of Options, every tool call gets a result: an
// unanswered call gets an error result before the next message (APIs
// reject unpaired calls), and a system message between a call and its
// results moves after the results.
func Prepare(msgs []ai.Message, o Options) []ai.Message {
	msgs = ai.Normalize(msgs, o.Provider)
	out := make([]ai.Message, 0, len(msgs))
	images := o.omittedImages(msgs)
	var (
		pending  []ai.ToolCall // calls of the last assistant message
		answered = map[string]bool{}
		held     []ai.Message // system messages while calls are pending
	)
	// settle answers the pending calls that have no result, then releases
	// the held system messages.
	settle := func() {
		for _, c := range pending {
			if !answered[c.ID] {
				out = append(out, ai.Message{
					Role: ai.RoleTool, ToolCallID: c.ID, ToolName: c.Name, IsError: true,
					Content: []ai.Part{ai.TextPart(missingResultText)},
				})
			}
		}
		pending = nil
		clear(answered)
		out = append(out, held...)
		held = nil
	}
	for _, m := range msgs {
		m = o.mapMessage(m, &images)
		switch {
		case m.Role == ai.RoleTool:
			answered[m.ToolCallID] = true
			out = append(out, m)
		case m.Role == ai.RoleSystem && len(pending) > 0:
			held = append(held, m)
		default:
			settle()
			out = append(out, m)
			if m.Role == ai.RoleAssistant {
				pending = m.ToolCalls()
			}
		}
	}
	settle()
	return out
}

// imageOmission is how many of the oldest images are left to replace, and
// the note that replaces them.
type imageOmission struct {
	left int
	note string
}

// omittedImages returns the images of msgs that o omits: all of them for a
// text-only target, else those beyond MaxImages.
func (o Options) omittedImages(msgs []ai.Message) imageOmission {
	var n int
	for _, m := range msgs {
		for _, p := range m.Content {
			if isImage(p) {
				n++
			}
		}
	}
	switch {
	case o.TextOnly:
		return imageOmission{left: n, note: omittedImageText}
	case o.MaxImages > 0:
		return imageOmission{left: max(n-o.MaxImages, 0), note: droppedImageText}
	}
	return imageOmission{}
}

// mapMessage returns a copy of m with the ID and image mappings applied; it
// consumes images.left as it omits them, oldest first.
func (o Options) mapMessage(m ai.Message, images *imageOmission) ai.Message {
	if o.ToolID != nil && m.ToolCallID != "" {
		m.ToolCallID = o.ToolID(m.ToolCallID)
	}
	mapsCallIDs := o.ToolID != nil && slices.ContainsFunc(m.Content, o.changesCallID)
	omitsImages := images.left > 0 && slices.ContainsFunc(m.Content, isImage)
	omitsDocuments := o.NoDocuments && slices.ContainsFunc(m.Content, isDocument)
	if !mapsCallIDs && !omitsImages && !omitsDocuments {
		return m
	}
	parts := make([]ai.Part, 0, len(m.Content))
	for _, p := range m.Content {
		switch {
		case p.Type == ai.PartDocument && o.NoDocuments:
			parts = append(parts, DocumentNote(p, "model does not support documents"))
			continue
		case p.Type == ai.PartImage && images.left > 0:
			images.left--
			if n := len(parts); n == 0 || parts[n-1].Text != images.note {
				parts = append(parts, ai.TextPart(images.note))
			}
			continue
		case p.ToolCall != nil && o.ToolID != nil:
			c := *p.ToolCall
			c.ID = o.ToolID(c.ID)
			p.ToolCall = &c
		}
		parts = append(parts, p)
	}
	m.Content = parts
	return m
}

// changesCallID reports whether ToolID changes the ID of p's tool call.
// Most IDs are already in the API's form, and their messages are then
// kept rather than copied on every request.
func (o Options) changesCallID(p ai.Part) bool {
	return p.ToolCall != nil && o.ToolID(p.ToolCall.ID) != p.ToolCall.ID
}

func isImage(p ai.Part) bool { return p.Type == ai.PartImage }

func isDocument(p ai.Part) bool { return p.Type == ai.PartDocument }

// DocumentNote returns the text part that stands in for document p, which
// the target cannot take for reason. It names the document so that the
// model can tell the user what it did not read.
func DocumentNote(p ai.Part, reason string) ai.Part {
	label := p.Name
	if label == "" {
		label = p.URL
	}
	if label == "" {
		return ai.TextPart("(document omitted: " + reason + ")")
	}
	return ai.TextPart("(document " + strconv.Quote(label) + " omitted: " + reason + ")")
}

// documentExtensions are the file extensions of the document formats the
// APIs take, for documents without a name.
var documentExtensions = map[string]string{
	"application/pdf":    ".pdf",
	"text/plain":         ".txt",
	"text/markdown":      ".md",
	"text/csv":           ".csv",
	"text/html":          ".html",
	"application/msword": ".doc",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document": ".docx",
	"application/vnd.ms-excel": ".xls",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet": ".xlsx",
}

// DocumentName returns the file name of document p: its Name, or
// "document" with the extension of its media type, for APIs that require a
// name and read the format from it.
func DocumentName(p ai.Part) string {
	if p.Name != "" {
		return p.Name
	}
	return "document" + documentExtensions[p.MediaType]
}

// DocumentExtension returns the file extension of a document media type,
// e.g. ".pdf", or "" for formats the APIs do not take.
func DocumentExtension(mediaType string) string { return documentExtensions[mediaType] }

// SplitErrorImages splits the images out of an error tool result, for APIs
// that reject images in error results (Claude). It returns the result
// content with each run of images replaced by a note, and the parts to send
// after all tool results of the turn, in the same user message. after is
// nil when the result needs no split.
func SplitErrorImages(msg ai.Message) (content, after []ai.Part) {
	if !msg.IsError || !slices.ContainsFunc(msg.Content, isImage) {
		return msg.Content, nil
	}
	after = []ai.Part{ai.TextPart(movedImagesHeader + msg.ToolCallID + " (" + msg.ToolName + "):")}
	for _, p := range msg.Content {
		if p.Type != ai.PartImage {
			content = append(content, p)
			continue
		}
		after = append(after, p)
		if n := len(content); n == 0 || content[n-1].Text != movedImageText {
			content = append(content, ai.TextPart(movedImageText))
		}
	}
	return content, after
}

// Room the clamp leaves for estimation error, and the smallest output it
// clamps to: below it, the request is sent as is so the provider reports
// the overflow and the kernel compacts.
const (
	safetyTokens = 4096
	minOutput    = 1024
)

// ClampMaxTokens limits maxTokens to what fits in contextWindow after the
// estimated input of req, since some APIs reject requests whose input plus
// max_tokens exceeds the window. Zero values disable the clamp.
func ClampMaxTokens(req ai.ChatRequest, contextWindow, maxTokens int) int {
	if contextWindow <= 0 || maxTokens <= 0 {
		return maxTokens
	}
	available := contextWindow - ai.EstimateTokens(req) - safetyTokens
	if available < minOutput {
		return maxTokens
	}
	return min(maxTokens, available)
}
