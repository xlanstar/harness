package anthropicmessages

import (
	"io"
	"net/http"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/ssestream"

	"github.com/xlanstar/harness/ai"
)

// benchStream is a reply streamed token by token: thinking, text, then a
// tool call whose arguments arrive in fragments.
var benchStream = func() string {
	var b strings.Builder
	event := func(name, data string) { b.WriteString("event: " + name + "\ndata: " + data + "\n\n") }
	event("message_start", `{"type":"message_start","message":{"model":"claude-x-20250101",`+
		`"usage":{"input_tokens":10,"output_tokens":1}}}`)
	event("content_block_start",
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`)
	for range 200 {
		event("content_block_delta",
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"think "}}`)
	}
	event("content_block_delta", `{"type":"content_block_delta","index":0,`+
		`"delta":{"type":"signature_delta","signature":"`+strings.Repeat("A", 512)+`"}}`)
	event("content_block_stop", `{"type":"content_block_stop","index":0}`)
	event("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`)
	for range 200 {
		event("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"word "}}`)
	}
	event("content_block_stop", `{"type":"content_block_stop","index":1}`)
	event("content_block_start", `{"type":"content_block_start","index":2,`+
		`"content_block":{"type":"tool_use","id":"toolu_1","name":"echo","input":{}}}`)
	for range 100 {
		event("content_block_delta",
			`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"ab"}}`)
	}
	event("content_block_stop", `{"type":"content_block_stop","index":2}`)
	event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":500}}`)
	event("message_stop", `{"type":"message_stop"}`)
	return b.String()
}()

// BenchmarkReadStream reads a streamed reply of about 500 events, decoding
// included, as every model call does.
func BenchmarkReadStream(b *testing.B) {
	m := &Model{Provider: testProvider, ID: "claude-sonnet-4-5"}
	yield := func(_ ai.Chunk, err error) bool {
		if err != nil {
			b.Fatal(err)
		}
		return true
	}
	b.ReportAllocs()
	for b.Loop() {
		res := &http.Response{
			Header: http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:   io.NopCloser(strings.NewReader(benchStream)),
		}
		stream := ssestream.NewStream[sdk.MessageStreamEventUnion](ssestream.NewDecoder(res), nil)
		m.readStream(stream, toolNames{}, yield)
	}
}
