package web_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/xlanstar/harness/extension/web"
)

func TestParallel_Search(t *testing.T) {
	const response = `{"search_id": "s", "session_id": "x", "results": [
		{"url": "https://go.dev", "title": "Go", "publish_date": null, "excerpts": ["# Go\nBuild.", "Ship."]},
		{"url": "https://pkg.go.dev", "title": null, "excerpts": []},
		{"url": "https://more.example", "title": "More", "excerpts": []}
	]}`
	tests := []struct {
		name            string
		parallel        web.Parallel
		query           web.Query
		expectedRequest string
		expected        []web.Hit
	}{
		{
			name:            "fast by default",
			parallel:        web.Parallel{APIKey: "key"},
			query:           web.Query{Text: "go lang", Limit: 2},
			expectedRequest: `{"search_queries":["go lang"],"mode":"fast","advanced_settings":{"max_results":2}}`,
			expected: []web.Hit{
				{Title: "Go", URL: "https://go.dev", Snippet: "# Go\nBuild.\n…\nShip."},
				{Title: "https://pkg.go.dev", URL: "https://pkg.go.dev"},
			},
		},
		{
			name:            "mode without limit",
			parallel:        web.Parallel{APIKey: "key", Mode: "turbo"},
			query:           web.Query{Text: "go lang"},
			expectedRequest: `{"search_queries":["go lang"],"mode":"turbo"}`,
			expected: []web.Hit{
				{Title: "Go", URL: "https://go.dev", Snippet: "# Go\nBuild.\n…\nShip."},
				{Title: "https://pkg.go.dev", URL: "https://pkg.go.dev"},
				{Title: "More", URL: "https://more.example"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := serveSearch(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				isValid := r.Method == http.MethodPost && r.URL.Path == "/v1/search" &&
					r.Header.Get("X-Api-Key") == "key" && string(body) == tt.expectedRequest
				if !isValid {
					http.Error(w, "unexpected request "+string(body), http.StatusUnprocessableEntity)
					return
				}
				_, _ = fmt.Fprint(w, response)
			})
			p := tt.parallel
			p.BaseURL = srv.URL + "/"

			hits, err := p.Search(t.Context(), tt.query)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(hits, tt.expected) {
				t.Errorf("hits = %+v", hits)
			}
		})
	}
}

func TestParallel_Search_errors(t *testing.T) {
	srv := serveSearch(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"type":"error","error":{"message":"Insufficient credit"}}`, http.StatusPaymentRequired)
	})

	_, err := web.Parallel{APIKey: "key", BaseURL: srv.URL}.Search(t.Context(), web.Query{Text: "go"})
	if statusErr, ok := errors.AsType[*web.StatusError](err); !ok || statusErr.Code != http.StatusPaymentRequired ||
		!strings.HasPrefix(err.Error(), "parallel: http 402 Payment Required: ") {
		t.Errorf("error status: %v", err)
	}
	_, err = web.Parallel{BaseURL: srv.URL}.Search(t.Context(), web.Query{Text: "go"})
	if err == nil || err.Error() != "parallel: no api key" {
		t.Errorf("no api key: %v", err)
	}
}

func TestParallel_Fetch(t *testing.T) {
	tests := []struct {
		name             string
		maxBodyBytes     int64
		url              string
		response         string
		expectedMaxChars int64
		expected         web.Page
		expectedError    string
		expectedStatus   int
	}{
		{
			name: "full content",
			url:  "https://go.dev/doc",
			response: `{"results": [{"url": "https://go.dev/doc/", "title": "Docs",
				"excerpts": ["Docs"], "full_content": "# Docs\n\nRead them."}], "errors": []}`,
			expectedMaxChars: web.DefaultMaxBodyBytes,
			expected:         web.Page{URL: "https://go.dev/doc/", Title: "Docs", Text: "# Docs\n\nRead them."},
		},
		{
			name:             "excerpts without full content",
			url:              "https://go.dev/doc",
			response:         `{"results": [{"url": "", "title": null, "excerpts": ["One", "Two"], "full_content": null}]}`,
			expectedMaxChars: web.DefaultMaxBodyBytes,
			expected:         web.Page{URL: "https://go.dev/doc", Text: "One\n\nTwo"},
		},
		{
			name:             "cut at max body bytes",
			maxBodyBytes:     5,
			url:              "https://go.dev/doc",
			response:         `{"results": [{"url": "https://go.dev/doc", "full_content": "héllo"}]}`,
			expectedMaxChars: 5,
			expected:         web.Page{URL: "https://go.dev/doc", Text: "héll"},
		},
		{
			name: "site error status",
			url:  "https://go.dev/private",
			response: `{"results": [], "errors": [{"url": "https://go.dev/private", "error_type": "fetch_error",
				"http_status_code": 403, "content": " Access\n denied "}]}`,
			expectedMaxChars: web.DefaultMaxBodyBytes,
			expectedError:    "parallel: https://go.dev/private: http 403 Forbidden: Access denied",
			expectedStatus:   http.StatusForbidden,
		},
		{
			name: "error without status",
			url:  "https://go.dev/video",
			response: `{"results": [], "errors": [{"url": "https://go.dev/video", "error_type": "unsupported_content",
				"http_status_code": null, "content": null}]}`,
			expectedMaxChars: web.DefaultMaxBodyBytes,
			expectedError:    "parallel: https://go.dev/video: unsupported_content",
		},
		{
			name:             "nothing returned",
			url:              "https://go.dev/empty",
			response:         `{"results": [], "errors": []}`,
			expectedMaxChars: web.DefaultMaxBodyBytes,
			expectedError:    "parallel: https://go.dev/empty: no content",
		},
		{
			name:          "not a web url",
			url:           "file:///etc/passwd",
			expectedError: `"file:///etc/passwd" is not an http or https url`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := serveSearch(t, func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					URLs             []string `json:"urls"`
					AdvancedSettings struct {
						FullContent struct {
							MaxCharsPerResult int64 `json:"max_chars_per_result"`
						} `json:"full_content"`
					} `json:"advanced_settings"`
				}
				err := json.NewDecoder(r.Body).Decode(&req)
				isValid := err == nil && r.URL.Path == "/v1/extract" && r.Header.Get("X-Api-Key") == "key" &&
					slices.Equal(req.URLs, []string{tt.url}) &&
					req.AdvancedSettings.FullContent.MaxCharsPerResult == tt.expectedMaxChars
				if !isValid {
					http.Error(w, fmt.Sprintf("unexpected request %+v", req), http.StatusUnprocessableEntity)
					return
				}
				_, _ = fmt.Fprint(w, tt.response)
			})
			p := web.Parallel{APIKey: "key", BaseURL: srv.URL, MaxBodyBytes: tt.maxBodyBytes}

			page, err := p.Fetch(t.Context(), tt.url)
			if tt.expectedError != "" {
				if err == nil || err.Error() != tt.expectedError {
					t.Fatalf("error = %v, want %q", err, tt.expectedError)
				}
				statusErr, isStatus := errors.AsType[*web.StatusError](err)
				if isStatus != (tt.expectedStatus != 0) || isStatus && statusErr.Code != tt.expectedStatus {
					t.Errorf("status error = %v, want code %d", statusErr, tt.expectedStatus)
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

func TestParallel_Fetch_noAPIKey(t *testing.T) {
	_, err := web.Parallel{}.Fetch(t.Context(), "https://go.dev")
	if err == nil || err.Error() != "parallel: no api key" {
		t.Errorf("error = %v", err)
	}
}
