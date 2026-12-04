package tool_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/agent/tool"
)

// BenchmarkTyped_Call decodes the arguments and encodes a struct result, as
// every call of a typed tool does.
func BenchmarkTyped_Call(b *testing.B) {
	type in struct {
		Path   string `json:"path"`
		Offset int    `json:"offset,omitempty"`
		Limit  int    `json:"limit,omitempty"`
	}
	type out struct {
		Lines []string `json:"lines"`
		Total int      `json:"total"`
	}
	read := tool.MustNew(agent.ToolSpec{Name: "read"}, func(_ context.Context, in in) (out, error) {
		return out{Lines: []string{in.Path, "package main", "func main() {}"}, Total: 3}, nil
	})
	args := json.RawMessage(`{"path":"src/main.go","offset":10,"limit":200}`)
	b.ReportAllocs()
	for b.Loop() {
		if res := read.Call(b.Context(), args); res.IsError {
			b.Fatal(res.Text())
		}
	}
}
