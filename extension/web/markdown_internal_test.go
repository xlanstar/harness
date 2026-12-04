package web

import (
	"net/url"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

func TestPageMarkdown(t *testing.T) {
	base, err := url.Parse("https://example.com/docs/guide")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name          string
		page          string
		expectedTitle string
		expected      string
	}{
		{
			name: "blocks, inline and whitespace",
			page: `<html><head><title> The
				Guide </title><style>p{}</style></head><body>
				<h1>Install</h1>
				<p>Run   <code>go  get</code> and
				see <a href="/docs/faq#a">the <b>FAQ</b></a>.<br>Next line.</p>
				<pre>line 1
  indented</pre>
				<hr><p>&amp; done&nbsp;</p></body></html>`,
			expectedTitle: "The Guide",
			expected: "# Install\n\n" +
				"Run `go get` and see [the FAQ](https://example.com/docs/faq#a).\nNext line.\n\n" +
				"```\nline 1\n  indented\n```\n\n---\n\n& done",
		},
		{
			name: "main content only",
			page: `<body><nav><a href="/">Home</a></nav><header>Site</header>
				<main><h2>Title</h2><p>Body</p></main><footer>© 2026</footer></body>`,
			expected: "## Title\n\nBody",
		},
		{
			name:     "single article without main",
			page:     `<body><div>Menu</div><article><p>Story</p></article><aside>Ads</aside></body>`,
			expected: "Story",
		},
		{
			name:     "several articles keep the body",
			page:     `<body><article><p>One</p></article><article><p>Two</p></article></body>`,
			expected: "One\n\nTwo",
		},
		{
			name: "lists",
			page: `<body><ul><li>a</li><li>b<ul><li>c</li></ul></li></ul>` +
				`<ol start="3"><li>x</li><li>y</li></ol></body>`,
			expected: "- a\n- b\n  - c\n\n3. x\n4. y",
		},
		{
			name:     "tables",
			page:     `<body><table><tr><th>k</th><th>v</th></tr><tr><td>a</td><td>1</td></tr></table></body>`,
			expected: "k | v\na | 1",
		},
		{
			name: "hidden content and unfollowable links",
			page: `<body><p hidden>secret</p><span aria-hidden="true">icon</span>` +
				`<p><a href="javascript:void(0)">js</a> <a href="#top">top</a> <a href="/x"><img src="i.png"></a></p></body>`,
			expected: "js top",
		},
		{
			name:     "whitespace-only link label",
			page:     `<body><p>a <a href="/x"> <b>` + "\n\t" + `</b> </a> b</p></body>`,
			expected: "a b",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			doc, err := html.Parse(strings.NewReader(tt.page))
			if err != nil {
				t.Fatal(err)
			}
			title, text := pageMarkdown(doc, base)
			if title != tt.expectedTitle {
				t.Errorf("title = %q, want %q", title, tt.expectedTitle)
			}
			if text != tt.expected {
				t.Errorf("text =\n%s\nwant\n%s", text, tt.expected)
			}
		})
	}
}

func TestHasText(t *testing.T) {
	// U+3000 IDEOGRAPHIC SPACE split across two text nodes: neither node is
	// valid UTF-8, and only the joined text shows that it is whitespace.
	splitSpace := []string{"\xe3", "\x80\x80"}
	tests := []struct {
		name     string
		texts    []string
		expected bool
	}{
		{name: "no text", expected: false},
		{name: "whitespace", texts: []string{" \n", "\u3000\t"}, expected: false},
		{name: "text in a later node", texts: []string{" ", "  label "}, expected: true},
		{name: "rune split across nodes", texts: splitSpace, expected: false},
		{name: "invalid byte", texts: []string{" \xff "}, expected: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			link := &html.Node{Type: html.ElementNode, Data: "a"}
			for _, text := range tt.texts {
				wrapper := &html.Node{Type: html.ElementNode, Data: "b"}
				wrapper.AppendChild(&html.Node{Type: html.TextNode, Data: text})
				link.AppendChild(wrapper)
			}
			if got := hasText(link); got != tt.expected {
				t.Errorf("hasText = %v, want %v", got, tt.expected)
			}
			if got := strings.TrimSpace(textContent(link)) != ""; got != tt.expected {
				t.Errorf("joined text has text = %v, want %v", got, tt.expected)
			}
		})
	}
}
