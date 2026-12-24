package web

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
)

const (
	headerAuthorization = "Authorization"
	mediaTypeJSON       = "application/json"
)

// Query is a web search.
type Query struct {
	Text string
	// Limit is the most hits wanted; a Searcher may return fewer.
	Limit int
}

// Hit is one search result.
type Hit struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet,omitempty"`
}

// Searcher searches the web for the web_search tool. It must honor ctx;
// errors are reported to the model. No hits is not an error.
type Searcher interface {
	Search(ctx context.Context, q Query) ([]Hit, error)
}

// SearcherFunc adapts a function to a Searcher.
type SearcherFunc func(ctx context.Context, q Query) ([]Hit, error)

// Search implements Searcher.
func (f SearcherFunc) Search(ctx context.Context, q Query) ([]Hit, error) { return f(ctx, q) }

// Fallback is a Searcher that asks its searchers in order and returns the
// hits of the first that does not fail, so that a keyless or rate-limited
// provider can back up another one. It fails with every error when they all
// fail, and stops early when ctx is done.
type Fallback []Searcher

// Search implements Searcher.
func (f Fallback) Search(ctx context.Context, q Query) ([]Hit, error) {
	var errs []error
	for _, s := range f {
		hits, err := s.Search(ctx, q)
		if err == nil {
			return hits, nil
		}
		errs = append(errs, err)
		if ctx.Err() != nil {
			break
		}
	}
	if len(errs) == 0 {
		return nil, errors.New("no search provider")
	}
	return nil, errors.Join(errs...)
}

// defaultSearchClient sends search requests when a searcher has no Client.
// Search APIs are public services, or a SearXNG the application chose, so
// the address check of PublicClient does not apply.
var defaultSearchClient = &http.Client{Timeout: 30 * time.Second}

// Brave searches with the Brave Search API (https://brave.com/search/api/).
type Brave struct {
	APIKey string
	// Endpoint defaults to the Brave web search endpoint.
	Endpoint string
	Client   *http.Client // nil: a default client with a 30-second timeout
}

// Search implements Searcher.
func (b Brave) Search(ctx context.Context, q Query) ([]Hit, error) {
	if b.APIKey == "" {
		return nil, errors.New("brave: no api key")
	}
	params := url.Values{"q": {q.Text}}
	if limit := apiLimit(q.Limit); limit > 0 {
		params.Set("count", strconv.Itoa(limit))
	}
	endpoint := cmp.Or(b.Endpoint, "https://api.search.brave.com/res/v1/web/search")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+params.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("brave: %w", err)
	}
	req.Header.Set("Accept", mediaTypeJSON)
	req.Header.Set("X-Subscription-Token", b.APIKey)
	var out struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := doJSON(b.Client, req, DefaultMaxBodyBytes, &out); err != nil {
		return nil, fmt.Errorf("brave: %w", err)
	}
	hits := make([]Hit, 0, len(out.Web.Results))
	for _, r := range out.Web.Results {
		// Brave marks the query terms with <strong>.
		hits = appendHit(hits, Hit{Title: plainText(r.Title), URL: r.URL, Snippet: plainText(r.Description)})
	}
	return limitHits(hits, q.Limit), nil
}

// SearXNG searches with a SearXNG instance (https://docs.searxng.org), for
// example a self-hosted one. The instance must allow the JSON format
// (search.formats in its settings).
type SearXNG struct {
	URL    string       // base URL of the instance
	Client *http.Client // nil: a default client with a 30-second timeout
}

// Search implements Searcher.
func (s SearXNG) Search(ctx context.Context, q Query) ([]Hit, error) {
	if s.URL == "" {
		return nil, errors.New("searxng: no url")
	}
	params := url.Values{"q": {q.Text}, "format": {"json"}}
	endpoint := strings.TrimSuffix(s.URL, "/") + "/search?" + params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("searxng: %w", err)
	}
	req.Header.Set("Accept", mediaTypeJSON)
	var out struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := doJSON(s.Client, req, DefaultMaxBodyBytes, &out); err != nil {
		if statusErr, ok := errors.AsType[*StatusError](err); ok && statusErr.Code == http.StatusForbidden {
			err = fmt.Errorf("%w (is the json format enabled in search.formats?)", err)
		}
		return nil, fmt.Errorf("searxng: %w", err)
	}
	hits := make([]Hit, 0, len(out.Results))
	for _, r := range out.Results {
		hits = appendHit(hits, Hit{Title: r.Title, URL: r.URL, Snippet: r.Content})
	}
	return limitHits(hits, q.Limit), nil
}

// DuckDuckGo searches by reading DuckDuckGo's HTML results page. It needs
// no key, but it is not an API: DuckDuckGo may answer with a bot check
// (reported as an error) or change the page, so put it after a keyed
// provider in a Fallback when one is available.
type DuckDuckGo struct {
	// Endpoint defaults to DuckDuckGo's HTML results page.
	Endpoint string
	Client   *http.Client // nil: a default client with a 30-second timeout
}

// Search implements Searcher.
func (d DuckDuckGo) Search(ctx context.Context, q Query) ([]Hit, error) {
	endpoint, err := url.Parse(cmp.Or(d.Endpoint, "https://html.duckduckgo.com/html/"))
	if err != nil {
		return nil, fmt.Errorf("duckduckgo: %w", err)
	}
	endpoint.RawQuery = url.Values{"q": {q.Text}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("duckduckgo: %w", err)
	}
	req.Header.Set("Accept", "text/html")
	req.Header.Set("User-Agent", defaultUserAgent)
	resp, err := cmp.Or(d.Client, defaultSearchClient).Do(req)
	if err != nil {
		return nil, fmt.Errorf("duckduckgo: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkStatus(resp); err != nil {
		return nil, fmt.Errorf("duckduckgo: %w", err)
	}
	// The bot check answers 202 with a challenge page.
	if resp.StatusCode == http.StatusAccepted {
		return nil, errors.New("duckduckgo: blocked by a bot check; try again later")
	}
	doc, err := html.Parse(io.LimitReader(resp.Body, DefaultMaxBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("duckduckgo: %w", err)
	}
	return duckDuckGoHits(doc, endpoint, q.Limit)
}

func duckDuckGoHits(doc *html.Node, endpoint *url.URL, limit int) ([]Hit, error) {
	var (
		hits               []Hit
		hasNoResultsNotice bool
	)
	for n := range doc.Descendants() {
		switch {
		case n.Type != html.ElementNode:
		case hasClass(n, "anomaly-modal__box") || attr(n, "id") == "challenge-form":
			return nil, errors.New("duckduckgo: blocked by a bot check; try again later")
		case hasClass(n, "no-results"):
			hasNoResultsNotice = true
		case hasClass(n, "result") && !hasClass(n, "result--ad"):
			hits = appendHit(hits, duckDuckGoHit(n, endpoint))
		}
	}
	if len(hits) == 0 && !hasNoResultsNotice {
		return nil, errors.New("duckduckgo: no results found in the page; its layout may have changed")
	}
	return limitHits(hits, limit), nil
}

func duckDuckGoHit(result *html.Node, endpoint *url.URL) Hit {
	var hit Hit
	for n := range result.Descendants() {
		switch {
		case n.Type != html.ElementNode:
		case hasClass(n, "result__a"):
			hit.Title = strings.Join(strings.Fields(textContent(n)), " ")
			hit.URL = duckDuckGoTarget(attr(n, "href"), endpoint)
		case hasClass(n, "result__snippet"):
			hit.Snippet = strings.Join(strings.Fields(textContent(n)), " ")
		}
	}
	return hit
}

// duckDuckGoTarget returns the page a result links to: DuckDuckGo links to
// a redirect with the target in the uddg parameter.
func duckDuckGoTarget(href string, endpoint *url.URL) string {
	link, err := endpoint.Parse(href)
	if err != nil {
		return ""
	}
	if target := link.Query().Get("uddg"); target != "" {
		return target
	}
	return link.String()
}

// Tavily searches with the Tavily Search API (https://docs.tavily.com).
type Tavily struct {
	APIKey string
	// Endpoint defaults to the Tavily search endpoint.
	Endpoint string
	Client   *http.Client // nil: a default client with a 30-second timeout
}

// Search implements Searcher.
func (t Tavily) Search(ctx context.Context, q Query) ([]Hit, error) {
	if t.APIKey == "" {
		return nil, errors.New("tavily: no api key")
	}
	body := struct {
		Query      string `json:"query"`
		MaxResults int    `json:"max_results,omitempty"`
	}{Query: q.Text, MaxResults: apiLimit(q.Limit)}
	req, err := newJSONRequest(ctx, cmp.Or(t.Endpoint, "https://api.tavily.com/search"), body)
	if err != nil {
		return nil, fmt.Errorf("tavily: %w", err)
	}
	req.Header.Set(headerAuthorization, "Bearer "+t.APIKey)
	var out struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := doJSON(t.Client, req, DefaultMaxBodyBytes, &out); err != nil {
		return nil, fmt.Errorf("tavily: %w", err)
	}
	hits := make([]Hit, 0, len(out.Results))
	for _, r := range out.Results {
		hits = appendHit(hits, Hit{Title: r.Title, URL: r.URL, Snippet: r.Content})
	}
	return limitHits(hits, q.Limit), nil
}

// Exa searches with the Exa Search API (https://exa.ai/docs). The snippets
// are the highlights Exa picks from each page for the query.
type Exa struct {
	APIKey string
	// Endpoint defaults to the Exa search endpoint.
	Endpoint string
	Client   *http.Client // nil: a default client with a 30-second timeout
}

// Search implements Searcher.
func (e Exa) Search(ctx context.Context, q Query) ([]Hit, error) {
	if e.APIKey == "" {
		return nil, errors.New("exa: no api key")
	}
	type contents struct {
		Highlights bool `json:"highlights"`
	}
	body := struct {
		Query      string   `json:"query"`
		NumResults int      `json:"numResults,omitempty"`
		Contents   contents `json:"contents"`
	}{Query: q.Text, NumResults: apiLimit(q.Limit), Contents: contents{Highlights: true}}
	req, err := newJSONRequest(ctx, cmp.Or(e.Endpoint, "https://api.exa.ai/search"), body)
	if err != nil {
		return nil, fmt.Errorf("exa: %w", err)
	}
	req.Header.Set("X-Api-Key", e.APIKey)
	var out struct {
		Results []struct {
			Title      string   `json:"title"`
			URL        string   `json:"url"`
			Highlights []string `json:"highlights"`
		} `json:"results"`
	}
	if err := doJSON(e.Client, req, DefaultMaxBodyBytes, &out); err != nil {
		return nil, fmt.Errorf("exa: %w", err)
	}
	hits := make([]Hit, 0, len(out.Results))
	for _, r := range out.Results {
		hits = appendHit(hits, Hit{Title: r.Title, URL: r.URL, Snippet: joinExcerpts(r.Highlights)})
	}
	return limitHits(hits, q.Limit), nil
}

// Serper searches Google through the Serper API (https://serper.dev).
type Serper struct {
	APIKey string
	// Endpoint defaults to the Serper web search endpoint.
	Endpoint string
	Client   *http.Client // nil: a default client with a 30-second timeout
}

// Search implements Searcher.
func (s Serper) Search(ctx context.Context, q Query) ([]Hit, error) {
	if s.APIKey == "" {
		return nil, errors.New("serper: no api key")
	}
	body := struct {
		Q   string `json:"q"`
		Num int    `json:"num,omitempty"`
	}{Q: q.Text, Num: apiLimit(q.Limit)}
	req, err := newJSONRequest(ctx, cmp.Or(s.Endpoint, "https://google.serper.dev/search"), body)
	if err != nil {
		return nil, fmt.Errorf("serper: %w", err)
	}
	req.Header.Set("X-Api-Key", s.APIKey)
	var out struct {
		Organic []struct {
			Title   string `json:"title"`
			Link    string `json:"link"`
			Snippet string `json:"snippet"`
		} `json:"organic"`
	}
	if err := doJSON(s.Client, req, DefaultMaxBodyBytes, &out); err != nil {
		return nil, fmt.Errorf("serper: %w", err)
	}
	hits := make([]Hit, 0, len(out.Organic))
	for _, r := range out.Organic {
		hits = appendHit(hits, Hit{Title: r.Title, URL: r.Link, Snippet: r.Snippet})
	}
	return limitHits(hits, q.Limit), nil
}

// Perplexity searches with the Perplexity Search API
// (https://docs.perplexity.ai), which returns ranked pages, not an answer.
type Perplexity struct {
	APIKey string
	// Endpoint defaults to the Perplexity search endpoint.
	Endpoint string
	Client   *http.Client // nil: a default client with a 30-second timeout
}

// Search implements Searcher.
func (p Perplexity) Search(ctx context.Context, q Query) ([]Hit, error) {
	if p.APIKey == "" {
		return nil, errors.New("perplexity: no api key")
	}
	body := struct {
		Query      string `json:"query"`
		MaxResults int    `json:"max_results,omitempty"`
	}{Query: q.Text, MaxResults: apiLimit(q.Limit)}
	req, err := newJSONRequest(ctx, cmp.Or(p.Endpoint, "https://api.perplexity.ai/search"), body)
	if err != nil {
		return nil, fmt.Errorf("perplexity: %w", err)
	}
	req.Header.Set(headerAuthorization, "Bearer "+p.APIKey)
	var out struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Snippet string `json:"snippet"`
		} `json:"results"`
	}
	if err := doJSON(p.Client, req, DefaultMaxBodyBytes, &out); err != nil {
		return nil, fmt.Errorf("perplexity: %w", err)
	}
	hits := make([]Hit, 0, len(out.Results))
	for _, r := range out.Results {
		hits = appendHit(hits, Hit{Title: r.Title, URL: r.URL, Snippet: r.Snippet})
	}
	return limitHits(hits, q.Limit), nil
}

// Jina searches with the Jina Search API (https://jina.ai), without the page
// contents it can add: web_fetch reads the pages that matter.
type Jina struct {
	APIKey string
	// Endpoint defaults to the Jina search endpoint.
	Endpoint string
	Client   *http.Client // nil: a default client with a 30-second timeout
}

// Search implements Searcher.
func (j Jina) Search(ctx context.Context, q Query) ([]Hit, error) {
	if j.APIKey == "" {
		return nil, errors.New("jina: no api key")
	}
	params := url.Values{"q": {q.Text}}
	if limit := apiLimit(q.Limit); limit > 0 {
		params.Set("num", strconv.Itoa(limit))
	}
	endpoint := cmp.Or(j.Endpoint, "https://s.jina.ai/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+params.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("jina: %w", err)
	}
	req.Header.Set("Accept", mediaTypeJSON)
	req.Header.Set(headerAuthorization, "Bearer "+j.APIKey)
	req.Header.Set("X-Respond-With", "no-content")
	var out struct {
		Data []struct {
			Title       string `json:"title"`
			URL         string `json:"url"`
			Description string `json:"description"`
		} `json:"data"`
	}
	if err := doJSON(j.Client, req, DefaultMaxBodyBytes, &out); err != nil {
		return nil, fmt.Errorf("jina: %w", err)
	}
	hits := make([]Hit, 0, len(out.Data))
	for _, r := range out.Data {
		hits = appendHit(hits, Hit{Title: r.Title, URL: r.URL, Snippet: r.Description})
	}
	return limitHits(hits, q.Limit), nil
}

// apiLimit is the number of results to ask a search API for; zero leaves
// it to the API.
func apiLimit(limit int) int {
	return max(0, min(limit, MaxSearchLimit))
}

// joinExcerpts joins the passages an API picked from one page into a
// snippet; the ellipsis marks the text left out between them.
func joinExcerpts(excerpts []string) string {
	kept := make([]string, 0, len(excerpts))
	for _, e := range excerpts {
		if e = strings.TrimSpace(e); e != "" {
			kept = append(kept, e)
		}
	}
	return strings.Join(kept, "\n…\n")
}

// appendHit appends hit when it links to a web page.
func appendHit(hits []Hit, hit Hit) []Hit {
	u, err := url.Parse(hit.URL)
	isWebURL := err == nil && (u.Scheme == "http" || u.Scheme == "https")
	if !isWebURL {
		return hits
	}
	hit.Title = cmp.Or(strings.TrimSpace(hit.Title), hit.URL)
	hit.Snippet = strings.TrimSpace(hit.Snippet)
	return append(hits, hit)
}

func limitHits(hits []Hit, limit int) []Hit {
	if limit > 0 && len(hits) > limit {
		return hits[:limit]
	}
	return hits
}

// plainText returns the text of an HTML fragment.
func plainText(s string) string {
	var b strings.Builder
	z := html.NewTokenizer(strings.NewReader(s))
	for tt := z.Next(); tt != html.ErrorToken; tt = z.Next() {
		if tt == html.TextToken {
			b.Write(z.Text())
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// newJSONRequest returns a POST request that sends body as JSON.
func newJSONRequest(ctx context.Context, endpoint string, body any) (*http.Request, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", mediaTypeJSON)
	req.Header.Set("Content-Type", mediaTypeJSON)
	return req, nil
}

// doJSON sends req and decodes the JSON response into v. A response longer
// than maxBytes is cut, and so fails to decode.
func doJSON(client *http.Client, req *http.Request, maxBytes int64, v any) error {
	resp, err := cmp.Or(client, defaultSearchClient).Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkStatus(resp); err != nil {
		return err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("invalid json response: %w", err)
	}
	return nil
}

func checkStatus(resp *http.Response) error {
	if resp.StatusCode/100 == 2 {
		return nil
	}
	bodyStart, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	return &StatusError{Code: resp.StatusCode, Status: resp.Status, Body: errorBody(string(bodyStart))}
}

// maxErrorBodyBytes is how much of an error body a StatusError shows.
const maxErrorBodyBytes = 200

// errorBody returns the start of an error body on one line.
func errorBody(body string) string {
	body = body[:runeStart(body, min(len(body), maxErrorBodyBytes))]
	return strings.Join(strings.Fields(strings.ToValidUTF8(body, "\uFFFD")), " ")
}
