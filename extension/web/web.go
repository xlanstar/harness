// Package web gives an agent the web: web_search finds pages and web_fetch
// reads them as Markdown.
//
// It follows the approach of pi-web-access, simplified:
//
//   - Search providers are pluggable. A [Searcher] is one method; [Brave],
//     [Parallel], [Tavily], [Exa], [Serper], [Perplexity], [Jina],
//     [SearXNG] and the keyless [DuckDuckGo] are provided, and [Fallback]
//     tries several in order, so a rate-limited or failing provider is
//     backed up by the next one.
//   - Pages are read by a [Fetcher]. The default, [HTTP], converts HTML to
//     Markdown (keeping headings, lists, links and code), asks for
//     Markdown first, and connects only to public addresses ([PublicClient]).
//     [Parallel] reads pages through its Extract API instead, including
//     pages built by scripts and PDFs.
//   - Long pages are not cut off. web_fetch returns the page in parts:
//     the model reads on with offset, or asks for the passages around some
//     text with find.
//
// # Where long pages are kept
//
// pi-web-access keeps fetched pages in a cache for an hour. Here a fetched
// page is kept in the Detail of its web_fetch result, which is recorded on
// the Path: reading on reuses the page the model already saw instead of
// fetching it again, the page follows branches, and it survives crashes
// and compaction (see session.State.ToolResults). The cost is storage, so
// HTTP reads at most MaxBodyBytes of a response. Pages fetched by nested
// calls (for example from a codemode script) are not on the Path; reading
// on fetches them again.
//
//	sess, err := session.Open(ctx, store, head,
//		web.Tools{Search: web.Fallback{
//			web.Brave{APIKey: os.Getenv("BRAVE_API_KEY")},
//			web.DuckDuckGo{},
//		}},
//		...)
package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/agent/tool"
	"github.com/xlanstar/harness/session"
)

// Tool names.
const (
	SearchToolName = "web_search"
	FetchToolName  = "web_fetch"
)

// Search limits: how many hits web_search returns by default and at most.
const (
	DefaultSearchLimit = 5
	MaxSearchLimit     = 20
)

// DefaultMaxBytes is how much page text one web_fetch result holds by
// default.
const DefaultMaxBytes = 20 << 10

// Most passages a find returns, and how much text they show on each side of
// the match.
const (
	maxFindPassages  = 10
	findContextBytes = 300
)

// Tools is an extension that adds web_fetch, and web_search when Search is
// set. Both are read-only and safe to replay after a crash.
type Tools struct {
	// Search finds pages. Nil leaves web_search out.
	Search Searcher
	// Fetch reads pages. Nil uses HTTP{}.
	Fetch Fetcher
	// MaxBytes caps the page text in one web_fetch result; longer pages
	// are read in parts. Zero means DefaultMaxBytes.
	MaxBytes int
}

var _ session.Extension = Tools{}

// Name implements the optional extension name.
func (Tools) Name() string { return "web" }

// Install implements session.Extension.
func (t Tools) Install(b *session.Builder) error {
	annotations := agent.Annotations{ReadOnly: true, Idempotent: true, OpenWorld: true}
	if t.Search != nil {
		b.AddTool(tool.MustNew(agent.ToolSpec{
			Name: SearchToolName,
			Description: "Search the web. Returns the title, URL and a snippet of each result; " +
				"read the pages that matter with " + FetchToolName + ".",
			Annotations: annotations,
			Replay:      agent.ReplaySafe,
		}, t.search))
	}
	b.AddTool(tool.MustNew(agent.ToolSpec{
		Name: FetchToolName,
		Description: "Read a web page (http or https) as Markdown, or a text file such as JSON. " +
			"A long page comes in parts: call again with offset to read on, or with find to get " +
			"the passages that mention some text. Both reuse the page already fetched instead of fetching it again.",
		Annotations: annotations,
		Replay:      agent.ReplaySafe,
	}, t.fetch))
	return nil
}

type searchArgs struct {
	Query string `json:"query" jsonschema:"What to search for"`
	Limit int    `json:"limit,omitempty" jsonschema:"Number of results, 1 to 20 (default 5)"`
}

func (t Tools) search(ctx context.Context, in searchArgs) (agent.Result, error) {
	query := strings.TrimSpace(in.Query)
	if query == "" {
		return agent.Result{}, errors.New("empty query")
	}
	limit := DefaultSearchLimit
	if in.Limit > 0 {
		limit = min(in.Limit, MaxSearchLimit)
	}
	hits, err := t.Search.Search(ctx, Query{Text: query, Limit: limit})
	if err != nil {
		return agent.Result{}, err
	}
	hits = limitHits(hits, limit)
	data, err := json.Marshal(hits)
	if err != nil {
		return agent.Result{}, err
	}
	return agent.Result{Content: agent.Text(formatHits(query, hits)), Data: data}, nil
}

func formatHits(query string, hits []Hit) string {
	if len(hits) == 0 {
		return fmt.Sprintf("No results for %q.", query)
	}
	var b strings.Builder
	for i, h := range hits {
		if i > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "%d. %s\n   %s", i+1, h.Title, h.URL)
		// Indenting every line keeps a snippet of several lines (excerpts,
		// Markdown) inside its hit.
		for line := range strings.Lines(h.Snippet) {
			b.WriteByte('\n')
			if line = strings.TrimRight(line, " \t\r\n"); line != "" {
				b.WriteString("   ")
				b.WriteString(line)
			}
		}
	}
	return b.String()
}

type fetchArgs struct {
	URL    string `json:"url" jsonschema:"http or https URL of the page"`
	Offset int    `json:"offset,omitempty" jsonschema:"Byte offset in the page text to read from, to read on in a long page"`
	Find   string `json:"find,omitempty" jsonschema:"Text to look for in the page (case-insensitive); returns the passages around it instead of the page"`
}

// fetchDetail is the Detail of a web_fetch that read a page over the network.
type fetchDetail struct {
	RequestedURL string `json:"requested"` // as the model asked, before redirects
	Page
}

func (t Tools) fetch(ctx context.Context, in fetchArgs) (agent.Result, error) {
	if in.Offset < 0 {
		return agent.Result{}, errors.New("offset must not be negative")
	}
	var page Page
	var isRecorded bool
	if in.Offset > 0 || in.Find != "" {
		page, isRecorded = RecordedPage(session.StateFrom(ctx), in.URL)
	}
	if !isRecorded {
		fetcher := t.Fetch
		if fetcher == nil {
			fetcher = HTTP{}
		}
		var err error
		if page, err = fetcher.Fetch(ctx, in.URL); err != nil {
			return agent.Result{}, err
		}
	}
	maxBytes := t.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	var text string
	if in.Find != "" {
		text = findPassages(page, in.Find, maxBytes)
	} else {
		var err error
		if text, err = readPart(page, in.Offset, maxBytes); err != nil {
			return agent.Result{}, err
		}
	}
	data, err := json.Marshal(page)
	if err != nil {
		return agent.Result{}, err
	}
	var detail json.RawMessage
	if !isRecorded {
		if detail, err = fetchDetailJSON(in.URL, data); err != nil {
			return agent.Result{}, err
		}
	}
	return agent.Result{Content: agent.Text(text), Detail: detail, Data: data}, nil
}

// fetchDetailJSON returns the JSON of fetchDetail{requestedURL, page},
// given pageJSON, the JSON of page: the page text, up to MaxBodyBytes, is
// then escaped once for both Data and Detail. pageJSON is never "{}" (url
// is not omitempty), so the requested URL is followed by a comma.
func fetchDetailJSON(requestedURL string, pageJSON []byte) (json.RawMessage, error) {
	requestedJSON, err := json.Marshal(requestedURL)
	if err != nil {
		return nil, err
	}
	const prefix = `{"requested":`
	detail := make([]byte, 0, len(prefix)+len(requestedJSON)+len(pageJSON))
	detail = append(detail, prefix...)
	detail = append(detail, requestedJSON...)
	detail = append(detail, ',')
	return append(detail, pageJSON[1:]...), nil
}

// RecordedPage returns the latest page that web_fetch read from url (as
// asked for, or after redirects) on the Path of st.
func RecordedPage(st session.State, url string) (Page, bool) {
	for _, toolResult := range slices.Backward(st.ToolResults(FetchToolName)) {
		res := toolResult.Result
		if res.IsError || len(res.Detail) == 0 {
			continue
		}
		var detail fetchDetail
		if err := json.Unmarshal(res.Detail, &detail); err != nil {
			continue
		}
		if detail.RequestedURL == url || detail.URL == url {
			return detail.Page, true
		}
	}
	return Page{}, false
}

func pageHeader(page Page) string {
	header := "URL: " + page.URL + "\n"
	if page.Title != "" {
		header += "Title: " + page.Title + "\n"
	}
	return header + "\n"
}

// readPart returns the page text from offset, at most maxBytes of it,
// ending at a line break when one is near, and says how to read on.
func readPart(page Page, offset, maxBytes int) (string, error) {
	text := page.Text
	if offset > 0 && offset >= len(text) {
		return "", fmt.Errorf("offset %d is past the end of the page (%d bytes)", offset, len(text))
	}
	start := runeStart(text, offset)
	end := len(text)
	if start+maxBytes < len(text) {
		end = runeStart(text, start+maxBytes)
		if nl := strings.LastIndexByte(text[start:end], '\n'); nl > (end-start)/2 {
			end = start + nl + 1
		}
	}
	part := pageHeader(page) + text[start:end]
	switch {
	case end < len(text):
		part += fmt.Sprintf("\n\n[bytes %d-%d of %d. Call %s with offset %d to read on, or with find to look for something.]",
			start, end, len(text), FetchToolName, end)
	case start > 0:
		part += fmt.Sprintf("\n\n[bytes %d-%d of %d: the end of the page.]", start, end, len(text))
	}
	return part, nil
}

// findPassages returns the passages of the page around each match of query,
// in order, with their offsets so the model can read on from one.
func findPassages(page Page, query string, maxBytes int) string {
	text := page.Text
	var (
		b                strings.Builder
		matches, omitted int
		passages         int
		lastPassageEnd   int
	)
	for i := indexFold(text, query, 0); i >= 0; i = indexFold(text, query, i+len(query)) {
		matches++
		switch {
		case i+len(query) <= lastPassageEnd:
			continue
		case passages == maxFindPassages || b.Len() >= maxBytes:
			omitted++
			continue
		}
		start := runeStart(text, max(i-findContextBytes, lastPassageEnd))
		end := runeStart(text, min(i+len(query)+findContextBytes, len(text)))
		passages++
		lastPassageEnd = end
		fmt.Fprintf(&b, "\n\n[offset %d]\n", start)
		if start > 0 {
			b.WriteString("…")
		}
		b.WriteString(text[start:end])
		if end < len(text) {
			b.WriteString("…")
		}
	}
	header := pageHeader(page)
	if matches == 0 {
		return header + fmt.Sprintf("No match for %q in the page (%d bytes). "+
			"Try other words, or read it with offset.", query, len(text))
	}
	summary := "1 match for " + strconv.Quote(query) + ":"
	if matches > 1 {
		summary = fmt.Sprintf("%d matches for %q:", matches, query)
	}
	out := header + summary + b.String()
	if omitted > 0 {
		out += fmt.Sprintf("\n\n[%d more not shown. Narrow find, or read on from an offset.]", omitted)
	}
	return out
}

// indexFold returns the index of the first match of substr in s at or after
// from, ignoring case, or -1.
func indexFold(s, substr string, from int) int {
	switch {
	case substr == "":
		return -1
	case isASCII(substr):
		return indexFoldASCII(s, substr, from)
	}
	for i := from; i+len(substr) <= len(s); {
		if strings.EqualFold(s[i:i+len(substr)], substr) {
			return i
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	return -1
}

// indexFoldASCII is indexFold for an ASCII substr, about three times faster
// on a long page: it skips bytes that do not start substr without decoding
// runes. Only ASCII text can match: a rune that folds to an ASCII letter
// (K, ſ) has more bytes than it, which leaves the text too few runes.
func indexFoldASCII(s, substr string, from int) int {
	first := asciiLower(substr[0])
	for i := from; i+len(substr) <= len(s); i++ {
		if asciiLower(s[i]) == first && strings.EqualFold(s[i:i+len(substr)], substr) {
			return i
		}
	}
	return -1
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func asciiLower(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

// runeStart moves i back to the start of the rune it falls in.
func runeStart(s string, i int) int {
	for i > 0 && i < len(s) && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}
