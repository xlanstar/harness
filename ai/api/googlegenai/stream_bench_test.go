package googlegenai

import (
	"encoding/json"
	"iter"
	"testing"

	"google.golang.org/genai"

	"github.com/xlanstar/harness/ai"
)

// benchResponses is a reply streamed token by token: thoughts, text, then
// a signed function call.
func benchResponses(b *testing.B) []*genai.GenerateContentResponse {
	b.Helper()
	var bodies []string
	for range 200 {
		bodies = append(bodies, `{"candidates":[{"content":{"role":"model","parts":[{"text":"think ","thought":true}]}}],`+
			`"modelVersion":"gemini-x-001"}`)
	}
	for range 200 {
		bodies = append(bodies,
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"word "}]}}],"modelVersion":"gemini-x-001"}`)
	}
	bodies = append(bodies, `{"candidates":[{"content":{"role":"model","parts":[`+
		`{"functionCall":{"id":"fc1","name":"echo","args":{"text":"x"}},"thoughtSignature":"U0lH"}]},`+
		`"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":400},`+
		`"modelVersion":"gemini-x-001"}`)
	out := make([]*genai.GenerateContentResponse, len(bodies))
	for i, body := range bodies {
		out[i] = &genai.GenerateContentResponse{}
		if err := json.Unmarshal([]byte(body), out[i]); err != nil {
			b.Fatal(err)
		}
	}
	return out
}

// BenchmarkStreamReaderRead reads a streamed reply of about 400 responses,
// already decoded, as every model call does.
func BenchmarkStreamReaderRead(b *testing.B) {
	responses := benchResponses(b)
	m := &Model{Provider: testProvider, ID: "gemini-3-pro-preview"}
	yield := func(_ ai.Chunk, err error) bool {
		if err != nil {
			b.Fatal(err)
		}
		return true
	}
	stream := func(yield func(*genai.GenerateContentResponse, error) bool) {
		for _, resp := range responses {
			if !yield(resp, nil) {
				return
			}
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		r := streamReader{m: m, rec: &replyRecorder{}, yield: yield, model: m.ID}
		r.read(iter.Seq2[*genai.GenerateContentResponse, error](stream))
	}
}
