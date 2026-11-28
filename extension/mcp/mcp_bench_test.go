package mcp_test

import (
	"fmt"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/futurenestit/harness/extension/mcp"
)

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
