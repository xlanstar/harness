package web

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

// benchmarkHTML returns a documentation-like page of about sections*1.5 KB:
// navigation, headings, paragraphs with inline code and links, lists and a
// table per section.
func benchmarkHTML(sections int) string {
	var b strings.Builder
	b.WriteString(`<html><head><title>Guide</title><script>var x = 1;</script></head><body>`)
	b.WriteString(`<nav><a href="/">Home</a> <a href="/docs">Docs</a></nav><main>`)
	for i := range sections {
		fmt.Fprintf(&b, `<h2 id="s%d">Section %d</h2>`, i, i)
		fmt.Fprintf(&b, `<p>Run   <code>go  get example.com/pkg%d</code> and
			see <a href="/docs/faq#q%d">the <b>FAQ</b></a> for   details about
			configuring the client, the server and the <em>retry</em> policy.</p>`, i, i)
		b.WriteString(`<ul><li>First <a href="https://example.org/a">item</a></li>` +
			`<li>Second item with some text</li><li>Third <code>value</code></li></ul>`)
		b.WriteString(`<table><tr><th>Name</th><th>Value</th></tr>` +
			`<tr><td>timeout</td><td>30s</td></tr><tr><td>retries</td><td>3</td></tr></table>`)
		b.WriteString(`<div class="note"><p>Note: the defaults work for most applications;
			change them only when <a href="#tuning">tuning</a> shows a need.</p></div>`)
	}
	b.WriteString(`</main><footer>© 2026</footer></body></html>`)
	return b.String()
}

func BenchmarkPageMarkdown(b *testing.B) {
	base, err := url.Parse("https://example.com/docs/guide")
	if err != nil {
		b.Fatal(err)
	}
	doc, err := html.Parse(strings.NewReader(benchmarkHTML(300)))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		pageMarkdown(doc, base)
	}
}
