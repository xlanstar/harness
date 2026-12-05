package web

import (
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// pageMarkdown returns the title of doc and its readable content as
// Markdown. It is a light readability pass, not a full one: pages that mark
// their content (one <main>, or a single <article>) are reduced to it, and
// chrome such as navigation, footers and forms is dropped everywhere.
func pageMarkdown(doc *html.Node, base *url.URL) (title, text string) {
	if t := firstElement(doc, atom.Title); t != nil {
		title = strings.Join(strings.Fields(textContent(t)), " ")
	}
	w := markdownWriter{base: base}
	w.children(contentRoot(doc))
	return title, w.b.String()
}

func contentRoot(doc *html.Node) *html.Node {
	var mains, articles []*html.Node
	for n := range doc.Descendants() {
		switch {
		case n.Type != html.ElementNode:
		case n.DataAtom == atom.Main || attr(n, "role") == "main":
			mains = append(mains, n)
		case n.DataAtom == atom.Article:
			articles = append(articles, n)
		}
	}
	switch {
	case len(mains) == 1:
		return mains[0]
	case len(articles) == 1:
		return articles[0]
	}
	if body := firstElement(doc, atom.Body); body != nil {
		return body
	}
	return doc
}

// skippedElements are elements whose content is not part of the page's text.
var skippedElements = map[atom.Atom]bool{
	atom.Head: true, atom.Script: true, atom.Style: true, atom.Noscript: true,
	atom.Template: true, atom.Svg: true, atom.Math: true, atom.Iframe: true,
	atom.Object: true, atom.Canvas: true, atom.Nav: true, atom.Footer: true,
	atom.Aside: true, atom.Form: true, atom.Button: true, atom.Select: true,
	atom.Input: true, atom.Textarea: true, atom.Dialog: true,
}

// paragraphElements are blocks set apart by a blank line; lineElements are
// blocks that start on a new line.
var (
	paragraphElements = map[atom.Atom]bool{
		atom.P: true, atom.Section: true, atom.Article: true, atom.Main: true,
		atom.Header: true, atom.Blockquote: true, atom.Figure: true,
		atom.Table: true, atom.Dl: true, atom.Details: true,
	}
	lineElements = map[atom.Atom]bool{
		atom.Div: true, atom.Tr: true, atom.Dt: true, atom.Dd: true,
		atom.Figcaption: true, atom.Summary: true, atom.Caption: true,
		atom.Address: true,
	}
	headingLevels = map[atom.Atom]int{
		atom.H1: 1, atom.H2: 2, atom.H3: 3, atom.H4: 4, atom.H5: 5, atom.H6: 6,
	}
)

// markdownWriter writes Markdown, collapsing whitespace as a browser would.
// Separators are owed rather than written, so that the strongest one wins
// and none is left at the start or end of the text.
type markdownWriter struct {
	b            strings.Builder
	base         *url.URL
	openLists    []int // 0 when unordered, else the next item number
	newlinesOwed int   // 1 for a new line, 2 for a new paragraph
	isSpaceOwed  bool
	isInsideLink bool
}

func (w *markdownWriter) children(n *html.Node) {
	for c := range n.ChildNodes() {
		w.node(c)
	}
}

func (w *markdownWriter) node(n *html.Node) {
	switch n.Type {
	case html.TextNode:
		w.text(n.Data)
		return
	case html.ElementNode:
	default:
		return
	}
	if skippedElements[n.DataAtom] || isHidden(n) {
		return
	}
	if level, ok := headingLevels[n.DataAtom]; ok {
		w.oweNewlines(2)
		w.write(strings.Repeat("#", level) + " ")
		w.children(n)
		w.oweNewlines(2)
		return
	}
	switch n.DataAtom {
	case atom.Br:
		w.oweNewlines(1)
	case atom.Hr:
		w.oweNewlines(2)
		w.write("---")
		w.oweNewlines(2)
	case atom.Pre:
		w.oweNewlines(2)
		w.write("```\n" + strings.TrimRight(textContent(n), "\n") + "\n```")
		w.oweNewlines(2)
	case atom.Code, atom.Kbd, atom.Samp:
		if code := strings.Join(strings.Fields(textContent(n)), " "); code != "" {
			w.write("`" + code + "`")
		}
	case atom.A:
		w.link(n)
	case atom.Ul, atom.Ol:
		w.list(n)
	case atom.Li:
		w.item(n)
	case atom.Td, atom.Th:
		w.cell(n)
	default:
		w.element(n)
	}
}

func (w *markdownWriter) element(n *html.Node) {
	var newlines int
	switch {
	case paragraphElements[n.DataAtom]:
		newlines = 2
	case lineElements[n.DataAtom]:
		newlines = 1
	}
	w.oweNewlines(newlines)
	w.children(n)
	w.oweNewlines(newlines)
}

func (w *markdownWriter) link(n *html.Node) {
	target := w.resolve(attr(n, "href"))
	isLabeled := hasText(n)
	if target == "" || !isLabeled || w.isInsideLink {
		w.children(n)
		return
	}
	w.write("[")
	w.isSpaceOwed = false
	w.isInsideLink = true
	w.children(n)
	w.isInsideLink = false
	w.b.WriteString("](")
	w.b.WriteString(target)
	w.b.WriteString(")")
}

// resolve returns href as an absolute http(s) URL, or "" for links a reader
// cannot follow (fragments, scripts, mail).
func (w *markdownWriter) resolve(href string) string {
	href = strings.TrimSpace(href)
	if href == "" || strings.HasPrefix(href, "#") {
		return ""
	}
	u, err := url.Parse(href)
	if err != nil {
		return ""
	}
	if w.base != nil {
		u = w.base.ResolveReference(u)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return ""
	}
	return u.String()
}

func (w *markdownWriter) list(n *html.Node) {
	var next int
	if n.DataAtom == atom.Ol {
		next = 1
		if start, err := strconv.Atoi(attr(n, "start")); err == nil {
			next = start
		}
	}
	w.oweNewlines(1 + boolInt(len(w.openLists) == 0))
	w.openLists = append(w.openLists, next)
	w.children(n)
	w.openLists = w.openLists[:len(w.openLists)-1]
	w.oweNewlines(1 + boolInt(len(w.openLists) == 0))
}

func (w *markdownWriter) item(n *html.Node) {
	marker := "- "
	depth := len(w.openLists)
	if depth > 0 && w.openLists[depth-1] > 0 {
		marker = strconv.Itoa(w.openLists[depth-1]) + ". "
		w.openLists[depth-1]++
	}
	w.oweNewlines(1)
	w.write(strings.Repeat("  ", max(depth-1, 0)) + marker)
	w.isSpaceOwed = false
	w.children(n)
	w.oweNewlines(1)
}

func (w *markdownWriter) cell(n *html.Node) {
	if hasCellBefore(n) {
		w.isSpaceOwed = true
		w.write("|")
		w.isSpaceOwed = true
	}
	w.children(n)
}

func hasCellBefore(n *html.Node) bool {
	for s := n.PrevSibling; s != nil; s = s.PrevSibling {
		isCell := s.DataAtom == atom.Td || s.DataAtom == atom.Th
		if s.Type == html.ElementNode && isCell {
			return true
		}
	}
	return false
}

// oweNewlines owes at least n newlines before the next text.
func (w *markdownWriter) oweNewlines(n int) {
	if n == 0 {
		return
	}
	w.newlinesOwed = max(w.newlinesOwed, n)
	w.isSpaceOwed = false
}

// text writes s with its whitespace collapsed to single spaces. The words
// go straight to the builder: joining them first allocated twice per text
// node, most of what converting a page allocated.
func (w *markdownWriter) text(s string) {
	first, _ := utf8.DecodeRuneInString(s)
	last, _ := utf8.DecodeLastRuneInString(s)
	var hasWords bool
	for word := range strings.FieldsSeq(s) {
		if hasWords {
			w.b.WriteByte(' ')
			w.b.WriteString(word)
			continue
		}
		hasWords = true
		w.isSpaceOwed = w.isSpaceOwed || unicode.IsSpace(first)
		w.write(word)
	}
	if !hasWords {
		w.isSpaceOwed = w.isSpaceOwed || s != ""
		return
	}
	w.isSpaceOwed = unicode.IsSpace(last)
}

// write writes s after the separators owed, dropping those owed at the
// start of the text.
func (w *markdownWriter) write(s string) {
	if w.b.Len() > 0 {
		switch {
		case w.newlinesOwed > 0:
			w.b.WriteString("\n\n"[:w.newlinesOwed])
		case w.isSpaceOwed:
			w.b.WriteByte(' ')
		}
	}
	w.newlinesOwed, w.isSpaceOwed = 0, false
	w.b.WriteString(s)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func isHidden(n *html.Node) bool {
	for _, a := range n.Attr {
		isHiddenAttr := a.Key == "hidden" || (a.Key == "aria-hidden" && a.Val == "true")
		if isHiddenAttr {
			return true
		}
	}
	return false
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func hasClass(n *html.Node, class string) bool {
	for c := range strings.FieldsSeq(attr(n, "class")) {
		if c == class {
			return true
		}
	}
	return false
}

func firstElement(n *html.Node, a atom.Atom) *html.Node {
	for d := range n.Descendants() {
		if d.Type == html.ElementNode && d.DataAtom == a {
			return d
		}
	}
	return nil
}

// hasText reports whether the text of n and its descendants is more than
// whitespace, without joining it as textContent does. A rune split across
// text nodes by invalid UTF-8 can only be read in the joined text.
func hasText(n *html.Node) bool {
	for d := range n.Descendants() {
		switch {
		case d.Type != html.TextNode:
		case !utf8.ValidString(d.Data):
			return strings.TrimSpace(textContent(n)) != ""
		case strings.TrimSpace(d.Data) != "":
			return true
		}
	}
	return false
}

// textContent returns the text of n and its descendants, as is.
func textContent(n *html.Node) string {
	var b strings.Builder
	for d := range n.Descendants() {
		if d.Type == html.TextNode {
			b.WriteString(d.Data)
		}
	}
	return b.String()
}
