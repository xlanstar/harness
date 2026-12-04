package openairesponses

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/openai/openai-go/v3/packages/ssestream"
	"github.com/openai/openai-go/v3/responses"

	"github.com/xlanstar/harness/ai"
)

// benchStream is a response streamed token by token: a reasoning summary,
// text, then a tool call whose arguments arrive in fragments.
var benchStream = func() string {
	encrypted := strings.Repeat("A", 8192)
	events := []string{
		`{"type":"response.created","response":{"id":"resp_1","model":"gpt-5.5-2026"}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[]}}`,
		`{"type":"response.reasoning_summary_part.added","output_index":0,"summary_index":0}`,
	}
	for range 200 {
		events = append(events, `{"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"think "}`)
	}
	events = append(events,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_1",`+
			`"summary":[{"type":"summary_text","text":"think"}],"encrypted_content":"`+encrypted+`"}}`,
		`{"type":"response.output_item.added","output_index":1,`+
			`"item":{"type":"message","id":"msg_1","role":"assistant","content":[]}}`,
	)
	for range 200 {
		events = append(events, `{"type":"response.output_text.delta","output_index":1,"delta":"word "}`)
	}
	args := strings.Repeat("ab", 100)
	events = append(events,
		`{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"msg_1",`+
			`"role":"assistant","content":[{"type":"output_text","text":"word"}]}}`,
		`{"type":"response.output_item.added","output_index":2,`+
			`"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"echo","arguments":""}}`,
	)
	for range 100 {
		events = append(events, `{"type":"response.function_call_arguments.delta","output_index":2,"delta":"ab"}`)
	}
	events = append(events,
		`{"type":"response.function_call_arguments.done","output_index":2,"arguments":"`+args+`"}`,
		`{"type":"response.output_item.done","output_index":2,`+
			`"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"echo","arguments":"`+args+`"}}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.5-2026",`+
			`"output":[],"usage":{"input_tokens":100,"output_tokens":500}}}`,
	)
	return sse(events...)
}()

// BenchmarkReadStream reads a streamed response of about 500 events,
// decoding included, as every model call does.
func BenchmarkReadStream(b *testing.B) {
	m := newModel("gpt-5")
	yield := func(ai.Chunk, error) bool { return true }
	b.ReportAllocs()
	for b.Loop() {
		res := &http.Response{
			Header: http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:   io.NopCloser(strings.NewReader(benchStream)),
		}
		stream := ssestream.NewStream[responses.ResponseStreamEventUnion](ssestream.NewDecoder(res), nil)
		m.readStream(stream, yield)
	}
}
