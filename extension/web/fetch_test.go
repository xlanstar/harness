package web_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/xlanstar/harness/extension/web"
)

func TestHTTP_Fetch(t *testing.T) {
	mux := http.NewServeMux()
	serve := func(path, contentType, body string) {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", contentType)
			_, _ = w.Write([]byte(body))
		})
	}
	serve("/html", "text/html", `<title>T</title><h1>Hi</h1><a href="/x">x</a>`)
	serve("/md", "text/markdown; charset=utf-8", "# Already *markdown*")
	serve("/json", "application/vnd.api+json", `{"a": 1}`)
	serve("/latin1", "text/plain; charset=iso-8859-1", "caf\xe9")
	serve("/latin1-meta", "text/html", `<meta charset="iso-8859-1"><p>caf`+"\xe9"+`</p>`)
	serve("/untyped", "", "plain")
	serve("/png", "image/png", "\x89PNG\r\n\x1a\n\x00")
	serve("/binary", "", "\x00\x01")
	mux.Handle("/moved", http.RedirectHandler("/md", http.StatusMovedPermanently))
	mux.HandleFunc("/accept", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(r.Header.Get("Accept") + "|" + r.Header.Get("User-Agent")))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	tests := []struct {
		name          string
		url           string
		expected      web.Page
		expectedError string
	}{
		{
			name:     "html",
			url:      srv.URL + "/html",
			expected: web.Page{URL: srv.URL + "/html", Title: "T", Text: "# Hi\n\n[x](" + srv.URL + "/x)"},
		},
		{name: "markdown", url: srv.URL + "/md", expected: web.Page{URL: srv.URL + "/md", Text: "# Already *markdown*"}},
		{name: "json", url: srv.URL + "/json", expected: web.Page{URL: srv.URL + "/json", Text: `{"a": 1}`}},
		{name: "charset", url: srv.URL + "/latin1", expected: web.Page{URL: srv.URL + "/latin1", Text: "café"}},
		{
			name:     "charset in html",
			url:      srv.URL + "/latin1-meta",
			expected: web.Page{URL: srv.URL + "/latin1-meta", Text: "café"},
		},
		{name: "untyped text", url: srv.URL + "/untyped", expected: web.Page{URL: srv.URL + "/untyped", Text: "plain"}},
		{name: "redirect", url: srv.URL + "/moved", expected: web.Page{URL: srv.URL + "/md", Text: "# Already *markdown*"}},
		{
			name: "markdown preferred",
			url:  srv.URL + "/accept",
			expected: web.Page{
				URL:  srv.URL + "/accept",
				Text: "text/markdown, text/html;q=0.9, text/plain;q=0.8, application/json;q=0.8, */*;q=0.5|agent/2",
			},
		},
		{name: "image", url: srv.URL + "/png", expectedError: "image/png content, not text"},
		{name: "binary", url: srv.URL + "/binary", expectedError: "binary content, not text"},
		{name: "error status", url: srv.URL + "/none", expectedError: "HTTP 404 Not Found"},
		{name: "not a web url", url: "file:///etc/passwd", expectedError: "not an http or https URL"},
	}
	fetcher := web.HTTP{Client: srv.Client(), UserAgent: "agent/2"}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			page, err := fetcher.Fetch(t.Context(), tt.url)
			if tt.expectedError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.expectedError) {
					t.Fatalf("error = %v, want %q", err, tt.expectedError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if page != tt.expected {
				t.Errorf("page = %+v, want %+v", page, tt.expected)
			}
		})
	}
}

func TestHTTP_Fetch_StatusError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "go away", http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)

	_, err := web.HTTP{Client: srv.Client()}.Fetch(t.Context(), srv.URL)
	statusErr, ok := errors.AsType[*web.StatusError](err)
	if !ok || statusErr.Code != http.StatusForbidden || err.Error() != srv.URL+": HTTP 403 Forbidden" {
		t.Errorf("error = %v", err)
	}
}

func TestHTTP_Fetch_MaxBodyBytes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(strings.Repeat("a", 100)))
	}))
	t.Cleanup(srv.Close)

	page, err := web.HTTP{Client: srv.Client(), MaxBodyBytes: 10}.Fetch(t.Context(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if page.Text != strings.Repeat("a", 10) {
		t.Errorf("text = %q", page.Text)
	}
}

func TestPublicClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the loopback server was reached")
	}))
	t.Cleanup(srv.Close)

	for _, fetcher := range []web.HTTP{{}, {Client: web.PublicClient()}} {
		_, err := fetcher.Fetch(t.Context(), srv.URL)
		if err == nil || !strings.Contains(err.Error(), "refusing to connect to non-public address 127.0.0.1") {
			t.Errorf("error = %v", err)
		}
	}
}
