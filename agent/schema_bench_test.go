package agent_test

import (
	"encoding/json"
	"testing"

	"github.com/xlanstar/harness/agent"
)

// BenchmarkValidateArgs validates one call against a schema with a pattern
// and enums, as every tool call does. About two thirds of the time decodes
// the schema, which does not change between calls.
func BenchmarkValidateArgs(b *testing.B) {
	schema := json.RawMessage(`{"type":"object","properties":{
		"path":{"type":"string","pattern":"^[A-Za-z0-9_./-]+$","minLength":1},
		"mode":{"type":"string","enum":["read","write","append","overwrite","patch","delete"]},
		"offset":{"type":"integer","minimum":0},
		"limit":{"type":"integer","minimum":1,"maximum":10000},
		"content":{"type":"string"},
		"tags":{"type":"array","items":{"type":"string","enum":["a","b","c","d"]}}
	},"required":["path","mode"],"additionalProperties":false}`)
	args := json.RawMessage(`{"path":"src/main/app.go","mode":"patch","offset":10,"limit":200,` +
		`"content":"hello world","tags":["c","d"]}`)
	b.ReportAllocs()
	for b.Loop() {
		if err := agent.ValidateArgs(schema, args); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkValidateArgs_emptySchema validates one call of a tool without
// parameters, whose empty schema accepts any JSON value.
func BenchmarkValidateArgs_emptySchema(b *testing.B) {
	args := json.RawMessage(`{"path":"src/main/app.go","mode":"patch","offset":10,"limit":200,` +
		`"content":"hello world","tags":["c","d"]}`)
	b.ReportAllocs()
	for b.Loop() {
		if err := agent.ValidateArgs(nil, args); err != nil {
			b.Fatal(err)
		}
	}
}
