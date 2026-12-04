package openaicompletions

import (
	"encoding/json"
	"slices"
	"strings"

	sdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/respjson"
)

// decodeExtraField decodes a field the SDK does not model into v, and
// reports whether it was present and decoded. The SDK marks unknown fields
// as not Valid, so the raw value is decoded directly.
func decodeExtraField(fields map[string]respjson.Field, key string, v any) bool {
	f, ok := fields[key]
	if !ok {
		return false
	}
	raw := f.Raw()
	return raw != "" && raw != "null" && json.Unmarshal([]byte(raw), v) == nil
}

// reasoningFields are the delta fields in which compatible servers stream
// reasoning text: reasoning_content (DeepSeek, llama.cpp, vLLM), reasoning
// (OpenRouter, Ollama) and reasoning_text. A server that sends several sends
// the same text in each, so only the first non-empty one is read. Its name
// is kept as the thinking signature, to replay the text in that field.
var reasoningFields = []string{"reasoning_content", "reasoning", "reasoning_text"}

// reasoningText returns the reasoning text of a delta and the field it came
// in (see reasoningFields), or false when the delta carries none.
func reasoningText(delta sdk.ChatCompletionChunkChoiceDelta) (string, string, bool) {
	for _, field := range reasoningFields {
		var text string
		if decodeExtraField(delta.JSON.ExtraFields, field, &text) && text != "" {
			return text, field, true
		}
	}
	return "", "", false
}

// reasoningDetails accumulates the reasoning_details of compatible servers
// (OpenRouter). They carry what a provider needs to continue its reasoning
// in the next request (Anthropic signatures, Gemini thought signatures,
// encrypted reasoning) and must be sent back unchanged and in order on the
// assistant message; Gemini rejects tool results without them.
//
// Streaming splits one detail into fragments sharing its type and index:
// text and summary arrive in pieces, the signature or data in one of them.
// Consecutive fragments are merged back into one detail.
type reasoningDetails []map[string]any

// add appends the details of a delta, merging fragments of the last one.
func (r *reasoningDetails) add(raw []map[string]any) {
	for _, d := range raw {
		if !validDetail(d) {
			continue
		}
		n := len(*r)
		if n > 0 && sameDetail((*r)[n-1], d) {
			mergeDetail((*r)[n-1], d)
			continue
		}
		*r = append(*r, d)
	}
}

// detailContentFields maps the known reasoning detail types to the string
// field each requires.
var detailContentFields = map[string]string{
	"reasoning.text":      "text",
	"reasoning.summary":   "summary",
	"reasoning.encrypted": "data",
}

func validDetail(d map[string]any) bool {
	field, ok := detailContentFields[asString(d["type"])]
	if !ok {
		return false
	}
	_, ok = d[field].(string)
	return ok
}

func asString(v any) string { s, _ := v.(string); return s }

// sameDetail reports whether d is a fragment of the detail prev.
func sameDetail(prev, d map[string]any) bool {
	if prev["type"] != d["type"] {
		return false
	}
	prevIndex, hasPrevIndex := prev["index"]
	index, hasIndex := d["index"]
	if hasPrevIndex || hasIndex {
		return hasPrevIndex && hasIndex && prevIndex == index
	}
	// Without an index only streamed text can be continued.
	return d["type"] == "reasoning.text" || d["type"] == "reasoning.summary"
}

// mergeDetail merges the fragment d into prev: streamed text is appended,
// other fields are set when prev lacks them.
func mergeDetail(prev, d map[string]any) {
	for k, v := range d {
		switch k {
		case "text", "summary":
			prev[k] = asString(prev[k]) + asString(v)
		default:
			isUnset := prev[k] == nil || prev[k] == ""
			if v != nil && isUnset {
				prev[k] = v
			}
		}
	}
}

// replayDetails returns the reasoning_details recorded in thinking
// signatures (see streamReader.signature), concatenated in order, or nil.
// Signatures that are not detail arrays (another API's data, or a
// reasoning field name) are skipped.
func replayDetails(signatures []string) json.RawMessage {
	isInvalid := func(d map[string]any) bool { return !validDetail(d) }
	var all []map[string]any
	for _, s := range signatures {
		// Reasoning field names, resent with every request, are skipped
		// before decoding: building the decode error cost more than the
		// rest of the message.
		if !strings.HasPrefix(strings.TrimLeft(s, " \t\r\n"), "[") {
			continue
		}
		var items []map[string]any
		if json.Unmarshal([]byte(s), &items) != nil {
			continue
		}
		if len(items) == 0 || slices.ContainsFunc(items, isInvalid) {
			continue
		}
		all = append(all, items...)
	}
	if len(all) == 0 {
		return nil
	}
	b, err := json.Marshal(all)
	if err != nil {
		return nil
	}
	return b
}
