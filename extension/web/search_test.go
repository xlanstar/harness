package web_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/xlanstar/harness/extension/web"
)

func serveSearch(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func TestFallback_Search(t *testing.T) {
	okHits := []web.Hit{{Title: "ok", URL: "https://ok.example"}}
	fail := func(msg string) web.Searcher {
		return web.SearcherFunc(func(context.Context, web.Query) ([]web.Hit, error) { return nil, errors.New(msg) })
	}
	succeed := web.SearcherFunc(func(context.Context, web.Query) ([]web.Hit, error) { return okHits, nil })
	tests := []struct {
		name          string
		fallback      web.Fallback
		expected      []web.Hit
		expectedError string
	}{
		{name: "first that succeeds", fallback: web.Fallback{fail("down"), succeed, fail("unused")}, expected: okHits},
		{name: "every error", fallback: web.Fallback{fail("down"), fail("quota")}, expectedError: "down\nquota"},
		{name: "empty", fallback: web.Fallback{}, expectedError: "no search provider"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			hits, err := tt.fallback.Search(t.Context(), web.Query{Text: "q"})
			if tt.expectedError != "" {
				if err == nil || err.Error() != tt.expectedError {
					t.Fatalf("error = %v, want %q", err, tt.expectedError)
				}
				return
			}
			if err != nil || !slices.Equal(hits, tt.expected) {
				t.Errorf("hits = %v, %v", hits, err)
			}
		})
	}
}

func TestBrave_Search(t *testing.T) {
	srv := serveSearch(t, func(w http.ResponseWriter, r *http.Request) {
		isValid := r.Header.Get("X-Subscription-Token") == "key" &&
			r.URL.Query().Get("q") == "go lang" && r.URL.Query().Get("count") == "2"
		if !isValid {
			http.Error(w, "bad request "+r.URL.RawQuery, http.StatusBadRequest)
			return
		}
		_, _ = fmt.Fprint(w, `{"web": {"results": [
			{"title": "The <strong>Go</strong> site", "url": "https://go.dev",
				"description": "Build &amp; <strong>ship</strong>"},
			{"title": "", "url": "ftp://files.example"},
			{"title": "", "url": "https://pkg.go.dev"},
			{"title": "More", "url": "https://more.example"}
		]}}`)
	})
	brave := web.Brave{APIKey: "key", Endpoint: srv.URL}

	hits, err := brave.Search(t.Context(), web.Query{Text: "go lang", Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	expected := []web.Hit{
		{Title: "The Go site", URL: "https://go.dev", Snippet: "Build & ship"},
		{Title: "https://pkg.go.dev", URL: "https://pkg.go.dev"},
	}
	if !slices.Equal(hits, expected) {
		t.Errorf("hits = %+v", hits)
	}

	if _, err := brave.Search(t.Context(), web.Query{Text: "other", Limit: 2}); err == nil ||
		!strings.Contains(err.Error(), "brave: http 400 Bad Request: bad request") {
		t.Errorf("error status: %v", err)
	}
	if _, err := (web.Brave{Endpoint: srv.URL}).Search(t.Context(), web.Query{Text: "go"}); err == nil {
		t.Error("no api key: no error")
	}
}

func TestSearXNG_Search(t *testing.T) {
	srv := serveSearch(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("format") != "json" {
			http.Error(w, "", http.StatusForbidden)
			return
		}
		if r.URL.Path != "/searx/search" || r.URL.Query().Get("q") != "gophers" {
			http.Error(w, "", http.StatusBadRequest)
			return
		}
		_, _ = fmt.Fprint(w, `{"results": [{"title": "Gophers", "url": "https://gophers.example", "content": " Cute. "}]}`)
	})

	hits, err := web.SearXNG{URL: srv.URL + "/searx/"}.Search(t.Context(), web.Query{Text: "gophers", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	expected := []web.Hit{{Title: "Gophers", URL: "https://gophers.example", Snippet: "Cute."}}
	if !slices.Equal(hits, expected) {
		t.Errorf("hits = %+v", hits)
	}

	forbidden := serveSearch(t, func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "", http.StatusForbidden) })
	_, err = web.SearXNG{URL: forbidden.URL}.Search(t.Context(), web.Query{Text: "gophers"})
	if err == nil || !strings.Contains(err.Error(), "is the json format enabled") {
		t.Errorf("forbidden: %v", err)
	}
}

func TestDuckDuckGo_Search(t *testing.T) {
	const results = `<html><body>
		<div class="result results_links result--ad"><a class="result__a" href="https://ads.example">Ad</a></div>
		<div class="result results_links">
			<h2>
				<a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fgo.dev%2Fdoc%3Fa%3D1&amp;rut=x">The  Go docs</a>
			</h2>
			<a class="result__snippet" href="#">Read <b>the</b> docs.</a>
		</div>
		<div class="result"><a class="result__a" href="https://direct.example/">Direct</a></div>
		<div class="result"><a class="result__a" href="https://third.example/">Third</a></div>
	</body></html>`
	tests := []struct {
		name          string
		status        int
		page          string
		expected      []web.Hit
		expectedError string
	}{
		{
			name: "results",
			page: results,
			expected: []web.Hit{
				{Title: "The Go docs", URL: "https://go.dev/doc?a=1", Snippet: "Read the docs."},
				{Title: "Direct", URL: "https://direct.example/"},
			},
		},
		{name: "no results", page: `<div class="no-results">No results.</div>`, expected: nil},
		{name: "bot check page", page: `<form id="challenge-form"></form>`, expectedError: "bot check"},
		{name: "bot check status", status: http.StatusAccepted, page: "", expectedError: "bot check"},
		{name: "unknown layout", page: `<p>new design</p>`, expectedError: "layout may have changed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := serveSearch(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("q") != "go docs" {
					http.Error(w, "", http.StatusBadRequest)
					return
				}
				w.WriteHeader(max(tt.status, http.StatusOK))
				_, _ = fmt.Fprint(w, tt.page)
			})

			hits, err := web.DuckDuckGo{Endpoint: srv.URL}.Search(t.Context(), web.Query{Text: "go docs", Limit: 2})
			if tt.expectedError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.expectedError) {
					t.Fatalf("error = %v, want %q", err, tt.expectedError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(hits, tt.expected) {
				t.Errorf("hits = %+v", hits)
			}
		})
	}
}

func TestAPISearchers(t *testing.T) {
	tests := []struct {
		name            string
		newSearcher     func(endpoint, apiKey string) web.Searcher
		authHeader      string
		authValue       string
		expectedRequest string // the JSON body, or the query of a GET
		response        string
		expected        []web.Hit
	}{
		{
			name:            "tavily",
			newSearcher:     func(endpoint, key string) web.Searcher { return web.Tavily{APIKey: key, Endpoint: endpoint} },
			authHeader:      "Authorization",
			authValue:       "Bearer key",
			expectedRequest: `{"query":"go lang","max_results":2}`,
			response: `{"results": [
				{"title": "Go", "url": "https://go.dev", "content": " Build. "},
				{"title": "FTP", "url": "ftp://files.example"},
				{"title": "", "url": "https://pkg.go.dev"},
				{"title": "More", "url": "https://more.example"}
			]}`,
			expected: []web.Hit{
				{Title: "Go", URL: "https://go.dev", Snippet: "Build."},
				{Title: "https://pkg.go.dev", URL: "https://pkg.go.dev"},
			},
		},
		{
			name:            "exa",
			newSearcher:     func(endpoint, key string) web.Searcher { return web.Exa{APIKey: key, Endpoint: endpoint} },
			authHeader:      "X-Api-Key",
			authValue:       "key",
			expectedRequest: `{"query":"go lang","numResults":2,"contents":{"highlights":true}}`,
			response: `{"results": [
				{"title": "Go", "url": "https://go.dev", "highlights": ["Build.", " ", "Ship."]},
				{"title": "Packages", "url": "https://pkg.go.dev", "highlights": []},
				{"title": "More", "url": "https://more.example"}
			]}`,
			expected: []web.Hit{
				{Title: "Go", URL: "https://go.dev", Snippet: "Build.\n…\nShip."},
				{Title: "Packages", URL: "https://pkg.go.dev"},
			},
		},
		{
			name:            "serper",
			newSearcher:     func(endpoint, key string) web.Searcher { return web.Serper{APIKey: key, Endpoint: endpoint} },
			authHeader:      "X-Api-Key",
			authValue:       "key",
			expectedRequest: `{"q":"go lang","num":2}`,
			response: `{"knowledgeGraph": {"title": "Go"}, "organic": [
				{"title": "Go", "link": "https://go.dev", "snippet": "Build.", "position": 1},
				{"title": "Packages", "link": "https://pkg.go.dev", "position": 2},
				{"title": "More", "link": "https://more.example", "position": 3}
			]}`,
			expected: []web.Hit{
				{Title: "Go", URL: "https://go.dev", Snippet: "Build."},
				{Title: "Packages", URL: "https://pkg.go.dev"},
			},
		},
		{
			name:            "perplexity",
			newSearcher:     func(endpoint, key string) web.Searcher { return web.Perplexity{APIKey: key, Endpoint: endpoint} },
			authHeader:      "Authorization",
			authValue:       "Bearer key",
			expectedRequest: `{"query":"go lang","max_results":2}`,
			response: `{"id": "1", "results": [
				{"title": "Go", "url": "https://go.dev", "snippet": "Build.\n\nShip.", "date": "2026-01-02"},
				{"title": "Packages", "url": "https://pkg.go.dev", "snippet": ""}
			]}`,
			expected: []web.Hit{
				{Title: "Go", URL: "https://go.dev", Snippet: "Build.\n\nShip."},
				{Title: "Packages", URL: "https://pkg.go.dev"},
			},
		},
		{
			name:            "jina",
			newSearcher:     func(endpoint, key string) web.Searcher { return web.Jina{APIKey: key, Endpoint: endpoint} },
			authHeader:      "Authorization",
			authValue:       "Bearer key",
			expectedRequest: "num=2&q=go+lang",
			response: `{"code": 200, "data": [
				{"title": "Go", "url": "https://go.dev", "description": "Build."},
				{"title": "Packages", "url": "https://pkg.go.dev"},
				{"title": "More", "url": "https://more.example"}
			]}`,
			expected: []web.Hit{
				{Title: "Go", URL: "https://go.dev", Snippet: "Build."},
				{Title: "Packages", URL: "https://pkg.go.dev"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			failRequest := strings.NewReplacer("go lang", "fail", "go+lang", "fail").Replace(tt.expectedRequest)
			srv := serveSearch(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get(tt.authHeader) != tt.authValue || r.Header.Get("Accept") != "application/json" {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				request := r.URL.RawQuery
				if r.Method == http.MethodPost && r.Header.Get("Content-Type") == "application/json" {
					body, _ := io.ReadAll(r.Body)
					request = string(body)
				}
				switch request {
				case tt.expectedRequest:
					_, _ = fmt.Fprint(w, tt.response)
				case failRequest:
					http.Error(w, " slow\n down ", http.StatusTooManyRequests)
				default:
					http.Error(w, "unexpected request "+request, http.StatusBadRequest)
				}
			})
			endpoint := srv.URL + "/search"

			hits, err := tt.newSearcher(endpoint, "key").Search(t.Context(), web.Query{Text: "go lang", Limit: 2})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(hits, tt.expected) {
				t.Errorf("hits = %+v", hits)
			}

			_, err = tt.newSearcher(endpoint, "key").Search(t.Context(), web.Query{Text: "fail", Limit: 2})
			if statusErr, ok := errors.AsType[*web.StatusError](err); !ok || statusErr.Code != http.StatusTooManyRequests ||
				err.Error() != tt.name+": http 429 Too Many Requests: slow down" {
				t.Errorf("error status: %v", err)
			}
			_, err = tt.newSearcher(endpoint, "").Search(t.Context(), web.Query{Text: "go lang"})
			if err == nil || err.Error() != tt.name+": no api key" {
				t.Errorf("no api key: %v", err)
			}
		})
	}
}
