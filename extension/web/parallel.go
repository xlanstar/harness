package web

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
)

// Parallel searches and reads the web with the APIs of Parallel
// (https://docs.parallel.ai). It is a Searcher (the Search API) and a
// Fetcher (the Extract API), so one value can back both tools:
//
//	p := web.Parallel{APIKey: os.Getenv("PARALLEL_API_KEY")}
//	web.Tools{Search: p, Fetch: p}
//
// As a Fetcher it reads what HTTP cannot, such as pages built by scripts
// and PDFs, and always returns Markdown. Parallel reads the pages, not this
// host: the URLs the model asks for are sent to Parallel, and the address
// check of PublicClient does not apply.
type Parallel struct {
	APIKey string
	// Mode is the search mode: "turbo", "fast", "basic" or "advanced"
	// (https://docs.parallel.ai/search/modes). Empty means "fast", which
	// Parallel recommends for agents; the API itself defaults to the
	// slower "advanced".
	Mode string
	// MaxBodyBytes caps the page text Fetch returns, as in HTTP. Zero means
	// DefaultMaxBodyBytes.
	MaxBodyBytes int64
	// BaseURL defaults to https://api.parallel.ai. The EU endpoint,
	// https://eu.parallel.ai, only supports the "basic" mode.
	BaseURL string
	Client  *http.Client // nil: a default client with a 30-second timeout
}

type parallelSearchRequest struct {
	SearchQueries    []string                `json:"search_queries"`
	Mode             string                  `json:"mode"`
	AdvancedSettings *parallelSearchSettings `json:"advanced_settings,omitempty"`
}

type parallelSearchSettings struct {
	MaxResults int `json:"max_results"`
}

// Search implements Searcher. The snippets are the excerpts Parallel picks
// from each page for the query.
func (p Parallel) Search(ctx context.Context, q Query) ([]Hit, error) {
	if p.APIKey == "" {
		return nil, errors.New("parallel: no api key")
	}
	// The query is the only search query, with no objective: Parallel
	// warns against sending the same text as both.
	body := parallelSearchRequest{SearchQueries: []string{q.Text}, Mode: cmp.Or(p.Mode, "fast")}
	if limit := apiLimit(q.Limit); limit > 0 {
		body.AdvancedSettings = &parallelSearchSettings{MaxResults: limit}
	}
	req, err := p.newRequest(ctx, "/v1/search", body)
	if err != nil {
		return nil, fmt.Errorf("parallel: %w", err)
	}
	var out struct {
		Results []struct {
			Title    string   `json:"title"`
			URL      string   `json:"url"`
			Excerpts []string `json:"excerpts"`
		} `json:"results"`
	}
	if err := doJSON(p.Client, req, DefaultMaxBodyBytes, &out); err != nil {
		return nil, fmt.Errorf("parallel: %w", err)
	}
	hits := make([]Hit, 0, len(out.Results))
	for _, r := range out.Results {
		hits = appendHit(hits, Hit{Title: r.Title, URL: r.URL, Snippet: joinExcerpts(r.Excerpts)})
	}
	return limitHits(hits, q.Limit), nil
}

type parallelExtractRequest struct {
	URLs             []string                `json:"urls"`
	AdvancedSettings parallelExtractSettings `json:"advanced_settings"`
}

type parallelExtractSettings struct {
	FullContent parallelFullContent `json:"full_content"`
}

type parallelFullContent struct {
	MaxCharsPerResult int64 `json:"max_chars_per_result"`
}

type parallelExtractError struct {
	ErrorType      string `json:"error_type"`
	HTTPStatusCode int    `json:"http_status_code"`
	Content        string `json:"content"`
}

// Fetch implements Fetcher. A page that Parallel could not read because
// its site answered with an error status is a StatusError.
func (p Parallel) Fetch(ctx context.Context, rawURL string) (Page, error) {
	if p.APIKey == "" {
		return Page{}, errors.New("parallel: no api key")
	}
	u, err := parseWebURL(rawURL)
	if err != nil {
		return Page{}, err
	}
	maxBodyBytes := p.MaxBodyBytes
	if maxBodyBytes <= 0 {
		maxBodyBytes = DefaultMaxBodyBytes
	}
	// A character is at least one byte, so asking for maxBodyBytes
	// characters returns all the text that is kept.
	body := parallelExtractRequest{
		URLs: []string{u.String()},
		AdvancedSettings: parallelExtractSettings{
			FullContent: parallelFullContent{MaxCharsPerResult: maxBodyBytes},
		},
	}
	req, err := p.newRequest(ctx, "/v1/extract", body)
	if err != nil {
		return Page{}, fmt.Errorf("parallel: %w", err)
	}
	var out struct {
		Results []struct {
			URL         string   `json:"url"`
			Title       string   `json:"title"`
			FullContent string   `json:"full_content"`
			Excerpts    []string `json:"excerpts"`
		} `json:"results"`
		Errors []parallelExtractError `json:"errors"`
	}
	// JSON can escape a character in 12 bytes (a surrogate pair), and the
	// response also carries excerpts.
	maxResponseBytes := min(maxBodyBytes, math.MaxInt64/16) * 16
	if err := doJSON(p.Client, req, maxResponseBytes, &out); err != nil {
		return Page{}, fmt.Errorf("parallel: %s: %w", rawURL, err)
	}
	if len(out.Results) == 0 {
		return Page{}, fmt.Errorf("parallel: %s: %w", rawURL, extractError(out.Errors))
	}
	r := out.Results[0]
	text := cmp.Or(r.FullContent, strings.Join(r.Excerpts, "\n\n"))
	if int64(len(text)) > maxBodyBytes {
		text = text[:runeStart(text, int(maxBodyBytes))]
	}
	return Page{URL: cmp.Or(r.URL, u.String()), Title: r.Title, Text: text}, nil
}

func extractError(errs []parallelExtractError) error {
	if len(errs) == 0 {
		return errors.New("no content")
	}
	e := errs[0]
	if e.HTTPStatusCode == 0 {
		return errors.New(cmp.Or(e.ErrorType, "unknown error"))
	}
	status := strconv.Itoa(e.HTTPStatusCode) + " " + http.StatusText(e.HTTPStatusCode)
	return &StatusError{Code: e.HTTPStatusCode, Status: strings.TrimSpace(status), Body: errorBody(e.Content)}
}

func (p Parallel) newRequest(ctx context.Context, path string, body any) (*http.Request, error) {
	baseURL := strings.TrimSuffix(cmp.Or(p.BaseURL, "https://api.parallel.ai"), "/")
	req, err := newJSONRequest(ctx, baseURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Api-Key", p.APIKey)
	return req, nil
}
