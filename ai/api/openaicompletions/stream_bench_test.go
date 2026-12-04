package openaicompletions

import (
	"io"
	"net/http"
	"strings"
	"testing"

	sdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/ssestream"

	"github.com/xlanstar/harness/ai"
)

// benchStream is a reply streamed token by token: reasoning, text, then two
// tool calls whose arguments arrive in fragments.
var benchStream = func() string {
	var b strings.Builder
	line := func(data string) {
		b.WriteString("data: ")
		b.WriteString(data)
		b.WriteString("\n\n")
	}
	line(`{"model":"gpt-x-2025","choices":[{"index":0,"delta":{"role":"assistant"}}]}`)
	for range 200 {
		line(`{"choices":[{"index":0,"delta":{"reasoning_content":"think "}}]}`)
	}
	for range 200 {
		line(`{"choices":[{"index":0,"delta":{"content":"word "}}]}`)
	}
	for _, id := range []string{"0", "1"} {
		line(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":` + id + `,"id":"call_` + id +
			`","type":"function","function":{"name":"echo","arguments":""}}]}}]}`)
		for range 100 {
			line(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":` + id + `,"function":{"arguments":"ab"}}]}}]}`)
		}
	}
	line(`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
	line(`{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":40}}}`)
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}()

// BenchmarkReadStream reads a streamed reply of 700 chunks, decoding
// included, as every model call does.
func BenchmarkReadStream(b *testing.B) {
	m := &Model{Provider: testProvider, ID: "gpt-x"}
	yield := func(ai.Chunk, error) bool { return true }
	b.ReportAllocs()
	for b.Loop() {
		res := &http.Response{
			Header: http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:   io.NopCloser(strings.NewReader(benchStream)),
		}
		stream := ssestream.NewStream[sdk.ChatCompletionChunk](ssestream.NewDecoder(res), nil)
		m.readStream(stream, yield)
	}
}
