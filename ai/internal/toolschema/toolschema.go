// Package toolschema fits the input schemas of tools to the APIs that take
// only object schemas.
package toolschema

import "encoding/json"

// Object returns raw as a schema with a top-level "type":"object", which
// the APIs require and schemas from other sources (MCP) may omit. raw is
// returned unchanged when it is already well formed; one that is not a JSON
// object becomes the schema of any object.
func Object(raw json.RawMessage) json.RawMessage {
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
