// Package toolschema fits the input schemas of tools to the APIs that take
// only object schemas.
package toolschema

import "encoding/json"

// Object returns raw as a schema with a top-level "type":"object", which
// the APIs require and schemas from other sources (MCP) may omit. raw is
// returned unchanged when it already has that type; one that is not a JSON
// object becomes the schema of any object.
func Object(raw json.RawMessage) json.RawMessage {
	var schema map[string]json.RawMessage
	if json.Unmarshal(raw, &schema) != nil || schema == nil {
		return json.RawMessage(`{"type":"object"}`)
	}
	var typ string
	if json.Unmarshal(schema["type"], &typ) == nil && typ == "object" {
		return raw
	}
	schema["type"] = json.RawMessage(`"object"`)
	b, err := json.Marshal(schema)
	if err != nil {
		return json.RawMessage(`{"type":"object"}`)
	}
	return b
}
