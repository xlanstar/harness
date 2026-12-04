package proxy_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/proxy"
)

// benchReply is a stream reply of 400 frames: a metadata chunk, text
// deltas, tool argument deltas and the final chunk.
var benchReply = func() []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	frame := func(c ai.Chunk) { _ = enc.Encode(proxy.Frame{Chunk: &c}) }
	frame(ai.Chunk{Provider: "anthropic", Model: "claude-x"})
	for range 300 {
		frame(ai.Chunk{Index: 0, Type: ai.PartText, Text: "word "})
	}
	frame(ai.Chunk{Index: 1, Type: ai.PartToolCall, ToolCallID: "toolu_1", ToolName: "echo"})
	for range 97 {
		frame(ai.Chunk{Index: 1, Type: ai.PartToolCall, Args: `"ab"`})
	}
	frame(finalChunk)
	return b.Bytes()
}()

// replayTransport answers every request with body, without a network, so
// that the benchmark measures the client rather than loopback I/O.
type replayTransport struct{ body []byte }

func (t replayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/x-ndjson"}},
		Body:       io.NopCloser(bytes.NewReader(t.body)),
		Request:    req,
	}, nil
}

// BenchmarkModel_Stream reads a reply of 400 frames, decoding included.
func BenchmarkModel_Stream(b *testing.B) {
	c := &proxy.Client{
		URL:        "http://proxy.invalid",
		Token:      token,
		HTTPClient: &http.Client{Transport: replayTransport{body: benchReply}},
	}
	m := c.Model(chatInfo)
	req := ai.ChatRequest{Messages: []ai.Message{ai.UserText("hi")}}
	b.ReportAllocs()
	for b.Loop() {
		for _, err := range m.Stream(b.Context(), req) {
			if err != nil {
				b.Fatal(err)
			}
		}
	}
}
