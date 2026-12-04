// Package tool builds an [agent.Tool] from a typed Go function.
//
// The function receives its arguments already decoded into a Go value, and
// the JSON Schema that the model sees is inferred from that value's type.
// The schema and the decoder come from the same type, so they cannot drift
// apart.
//
// # Usage
//
//	type SearchArgs struct {
//		Query string `json:"query" jsonschema:"text to search for"`
//		Limit int    `json:"limit,omitempty" jsonschema:"maximum number of hits"`
//	}
//
//	type Hit struct {
//		Title string `json:"title"`
//		URL   string `json:"url"`
//	}
//
//	var Search = tool.MustNew(
//		agent.ToolSpec{
//			Name:        "search",
//			Description: "Search the documentation.",
//			Annotations: agent.Annotations{ReadOnly: true, Idempotent: true},
//			Replay:      agent.ReplaySafe,
//		},
//		func(ctx context.Context, in SearchArgs) ([]Hit, error) {
//			return index.Search(ctx, in.Query, in.Limit)
//		},
//	)
//
// Register the tool from an Extension like any other agent.Tool:
//
//	func (e MyExt) Install(b *session.Builder) error {
//		b.AddTool(Search)
//		return nil
//	}
//
// The model is offered this schema for search:
//
//	{"type":"object","properties":{
//	  "query":{"type":"string","description":"text to search for"},
//	  "limit":{"type":"integer","description":"maximum number of hits"}},
//	 "required":["query"],"additionalProperties":false}
//
// # Schema inference
//
// The schema is inferred once, in [New], when [agent.ToolSpec].Schema is
// empty. The output bytes depend only on the type, so the tool declaration
// stays identical across runs and does not invalidate the prompt cache.
//
// The input type must encode as a JSON object: a struct, a map with string
// (or integer, or encoding.TextUnmarshaler) keys, or a pointer to one.
// json.RawMessage and interface types are accepted too and get the open
// schema {"type":"object"}.
//
// Struct fields follow encoding/json:
//
//   - The property name is the json tag name, or the field name if untagged.
//   - Fields tagged json:"-" and unexported fields are skipped.
//   - Untagged embedded structs are inlined.
//   - A field is required unless its json tag has omitempty or omitzero.
//   - The jsonschema tag is the property description; the whole tag is the
//     text, for example jsonschema:"text to search for".
//   - Structs do not allow unknown properties (additionalProperties: false)
//     and always declare properties, even when empty, as some
//     OpenAI-compatible endpoints require.
//   - The json ",string" option is not supported.
//
// Go types map to schema types as follows:
//
//	bool                        boolean
//	int, int8 … int64           integer
//	uint, uint8 … uintptr       integer, minimum 0
//	float32, float64            number
//	string                      string
//	[]byte                      string (base64, as encoding/json)
//	time.Time                   string, format date-time
//	encoding.TextUnmarshaler    string
//	json.Unmarshaler            {} (any value; the type decodes itself)
//	json.RawMessage, any        {} (any value)
//	[]T, [N]T                   array of T
//	map[string]T                object whose values are T
//	struct                      object
//	*T                          same as T
//
// Channels, functions, complex numbers and recursive types are rejected
// with an error from New.
//
// # Explicit schema
//
// Inference only produces type, properties, required, items,
// additionalProperties, description and minimum. For other constraints
// (enum, pattern, minLength, …), set [agent.ToolSpec].Schema yourself. It is
// kept byte for byte, and you must keep it consistent with the input type:
//
//	tool.MustNew(agent.ToolSpec{
//		Name:   "set_level",
//		Schema: json.RawMessage(`{"type":"object",` +
//			`"properties":{"level":{"type":"string","enum":["debug","info"]}},` +
//			`"required":["level"],"additionalProperties":false}`),
//	}, func(ctx context.Context, in struct {
//		Level string `json:"level"`
//	}) (string, error) {
//		return "level set to " + in.Level, nil
//	})
//
// Alternatively, check the constraint in the function and return an error.
//
// # Results
//
// The function's results become the [agent.Result] sent back to the model:
//
//   - a non-nil error becomes an error result with err.Error() as its text,
//     ambiguous if it wraps [agent.ErrOutcomeUnknown] (see [agent.IsAmbiguous]);
//   - an [agent.Result] is returned as is, which gives access to Suspend,
//     Detail, Terminate and Usage;
//   - a string becomes a text result;
//   - any other value is encoded as JSON into both Content (for the model)
//     and Data (for programs).
//
// # Validation and errors
//
// The kernel validates the arguments against the schema before calling the
// tool, so the function only sees arguments that match it. If decoding
// still fails (for example with a hand-written schema that disagrees with
// the type), the model gets an "invalid arguments" error result. The
// function must not panic; return an error instead.
//
// # When not to use this package
//
// If the schema is only known at run time (for example tools proxied from an
// MCP server), implement [agent.Tool] directly: Spec returns the schema as
// json.RawMessage and Call receives the raw arguments.
//
// This package uses reflection, so it lives outside the kernel (agent and
// session), which does not.
package tool
