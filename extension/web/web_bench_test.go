package web

import (
	"strings"
	"testing"
)

// benchmarkPage returns a page of about n bytes of Markdown-like text.
func benchmarkPage(url string, n int) Page {
	const line = "Configure the client with a timeout and a retry policy before calling the API.\n"
	return Page{
		URL:   url,
		Title: "Guide",
		Text:  strings.Repeat(line, n/len(line)) + "The Retry-After header says how long to wait.\n",
	}
}

func BenchmarkFindPassages(b *testing.B) {
	page := benchmarkPage("https://example.com/docs", DefaultMaxBodyBytes)
	for _, query := range []string{"retry-after", "timeout", "größe"} {
		b.Run(query, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				findPassages(page, query, DefaultMaxBytes)
			}
		})
	}
}
