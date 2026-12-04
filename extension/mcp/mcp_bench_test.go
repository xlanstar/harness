package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/xlanstar/harness/extension/mcp"
)

// BenchmarkTools_Specs builds the specs of a server listing 50 tools, as
// every session opened with the server does in Install.
func BenchmarkTools_Specs(b *testing.B) {
	srv := sdk.NewServer(&sdk.Implementation{Name: "bench", Version: "1"}, nil)
	for i := range 50 {
		schema := json.RawMessage(fmt.Sprintf(`{"type":"object","properties":{
			"path":{"type":"string","description":"File path %d, relative to the workspace root"},
			"recursive":{"type":"boolean","description":"Include subdirectories"},
			"depth":{"type":"integer","minimum":0,"maximum":10},
			"pattern":{"type":"string","pattern":"^[a-z*?]+$"},
			"mode":{"type":"string","enum":["read","write","append"]},
			"tags":{"type":"array","items":{"type":"string"}},
			"options":{"type":"object","properties":{"follow":{"type":"boolean"},"limit":{"type":"number"}}}
		},"required":["path"]}`, i))
		srv.AddTool(&sdk.Tool{Name: fmt.Sprintf("tool_%d", i), Description: "A tool.", InputSchema: schema},
			func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
				return &sdk.CallToolResult{}, nil
			})
	}
	st, ct := sdk.NewInMemoryTransports()
	tools := mcp.Tools{Servers: []*mcp.Server{dial(b, srv, st, ct)}}
	b.ReportAllocs()
	for b.Loop() {
		tools.Specs()
	}
}

// BenchmarkToResult joins many 100-byte text blocks. It must grow linearly:
// appending each block to the joined text once made 20k blocks allocate
// 20 GB.
func BenchmarkToResult(b *testing.B) {
	for _, blocks := range []int{1_000, 10_000} {
		res := &sdk.CallToolResult{}
		for range blocks {
			res.Content = append(res.Content, &sdk.TextContent{Text: strings.Repeat("x", 100)})
		}
		b.Run(fmt.Sprintf("blocks=%d", blocks), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				mcp.ToResult(res, "t")
			}
		})
	}
}
