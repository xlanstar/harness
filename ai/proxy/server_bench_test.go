package proxy_test

import (
	"net/http"
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/proxy"
)

// discardWriter is a flushable http.ResponseWriter that keeps nothing.
type discardWriter struct{ header http.Header }

func (w discardWriter) Header() http.Header       { return w.header }
func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }
func (discardWriter) WriteHeader(int)             {}
func (discardWriter) Flush()                      {}

// BenchmarkStreamWriter_Send writes one text delta frame, as a proxy does
// for every chunk of a reply.
func BenchmarkStreamWriter_Send(b *testing.B) {
	s := proxy.NewStreamWriter(discardWriter{header: http.Header{}})
	c := ai.Chunk{Index: 0, Type: ai.PartText, Text: "word "}
	b.ReportAllocs()
	for b.Loop() {
		if err := s.Send(c); err != nil {
			b.Fatal(err)
		}
	}
}
