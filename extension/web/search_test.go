package web_test

import (
	"context"
	"errors"
	"fmt"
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
		!strings.Contains(err.Error(), "brave: HTTP 400 Bad Request: bad request") {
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
