package web_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/web"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

func open(t *testing.T, store session.Store, m *Model, tools web.Tools) *session.Session {
	t.Helper()
	base := ext(func(b *session.Builder) error { b.AddModel("m", m); return nil })
	sess, err := session.Open(t.Context(), store, "", base, tools)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func send(t *testing.T, sess *session.Session, text string) {
	t.Helper()
	if err := sess.Do(t.Context(), session.Send{ID: text, Msg: ai.UserText(text)}); err != nil {
		t.Fatal(err)
	}
	if _, err := Drain(t.Context(), sess); err != nil {
		t.Fatal(err)
	}
}

func toolResultTexts(st session.State) []string {
	var texts []string
	for _, msg := range st.Messages {
		if msg.Role == ai.RoleTool {
			texts = append(texts, msg.Text())
		}
	}
	return texts
}

// pageServer serves an HTML page at /page and counts the requests for it.
func pageServer(t *testing.T, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/page" {
			http.NotFound(w, r)
			return
		}
		requests.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

func TestTools_Install(t *testing.T) {
	noHits := web.SearcherFunc(func(context.Context, web.Query) ([]web.Hit, error) { return nil, nil })
	tests := []struct {
		name     string
		tools    web.Tools
		expected []string
	}{
		{name: "fetch only", tools: web.Tools{}, expected: []string{web.FetchToolName}},
		{
			name:     "search and fetch",
			tools:    web.Tools{Search: noHits},
			expected: []string{web.SearchToolName, web.FetchToolName},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := Script(Reply("hi"))
			send(t, open(t, memstore.New(), m, tt.tools), "hello")

			var names []string
			for _, decl := range m.Requests()[0].Tools {
				names = append(names, decl.Name)
			}
			if !slices.Equal(names, tt.expected) {
				t.Errorf("tools = %v, want %v", names, tt.expected)
			}
		})
	}
}

func TestTools_Search(t *testing.T) {
	var asked web.Query
	search := web.SearcherFunc(func(_ context.Context, q web.Query) ([]web.Hit, error) {
		asked = q
		if q.Text == "fail" {
			return nil, errors.New("quota exceeded")
		}
		hits := []web.Hit{
			{Title: "Go", URL: "https://go.dev", Snippet: "The Go language."},
			{Title: "Tour", URL: "https://go.dev/tour", Snippet: "Basics\n\n…  \nMethods\n"},
			{Title: "Extra", URL: "https://go.dev/extra"},
		}
		return hits, nil
	})
	m := Script(
		Calls("", Call("c1", web.SearchToolName, map[string]any{"query": " golang ", "limit": 2})),
		Calls("", Call("c2", web.SearchToolName, map[string]any{"query": "fail"})),
		Reply("done"),
	)
	sess := open(t, memstore.New(), m, web.Tools{Search: search})
	send(t, sess, "search")

	texts := toolResultTexts(sess.State())
	expected := []string{
		"1. Go\n   https://go.dev\n   The Go language.\n\n2. Tour\n   https://go.dev/tour\n   Basics\n\n   …\n   Methods",
		"quota exceeded",
	}
	if !slices.Equal(texts, expected) {
		t.Errorf("results = %q, want %q", texts, expected)
	}
	if asked != (web.Query{Text: "fail", Limit: web.DefaultSearchLimit}) {
		t.Errorf("last query = %+v", asked)
	}
}

func TestTools_Fetch(t *testing.T) {
	paragraphs := make([]string, 30)
	for i := range paragraphs {
		paragraphs[i] = fmt.Sprintf("<p>Paragraph %d about gophers.</p>", i)
	}
	srv, requests := pageServer(t, "<title>Gophers</title>"+strings.Join(paragraphs, "")+"<p>The END marker.</p>")
	url := srv.URL + "/page"
	tools := web.Tools{Fetch: web.HTTP{Client: srv.Client()}, MaxBytes: 200}
	m := Script(
		Calls("", Call("c1", web.FetchToolName, map[string]any{"url": url})),
		Calls("", Call("c2", web.FetchToolName, map[string]any{"url": url, "offset": 196})),
		Calls("", Call("c3", web.FetchToolName, map[string]any{"url": url, "find": "end marker"})),
		Calls("", Call("c4", web.FetchToolName, map[string]any{"url": srv.URL + "/missing"})),
		Reply("done"),
		Calls("", Call("c5", web.FetchToolName, map[string]any{"url": url, "offset": 400})),
		Reply("done"),
	)
	store := memstore.New()
	sess := open(t, store, m, tools)
	send(t, sess, "read")

	texts := toolResultTexts(sess.State())
	if len(texts) != 4 {
		t.Fatalf("results = %q", texts)
	}
	header := "URL: " + url + "\nTitle: Gophers\n\n"
	isFirstPart := strings.HasPrefix(texts[0], header+"Paragraph 0 about gophers.\n\n") &&
		strings.Contains(texts[0], "Call web_fetch with offset 196 to read on")
	if !isFirstPart {
		t.Errorf("first part = %q", texts[0])
	}
	if !strings.HasPrefix(texts[1], header+"Paragraph 7") || !strings.Contains(texts[1], "[bytes 196-") {
		t.Errorf("second part = %q", texts[1])
	}
	if !strings.Contains(texts[2], "1 match for \"end marker\":") || !strings.Contains(texts[2], "The END marker.") {
		t.Errorf("find = %q", texts[2])
	}
	if !strings.Contains(texts[3], "404 Not Found") {
		t.Errorf("missing page = %q", texts[3])
	}
	if requests.Load() != 1 {
		t.Errorf("page fetched %d times, want once: offset and find reuse it", requests.Load())
	}

	// The page is on the Path, so reading on after a restart does not fetch.
	sess = open(t, store, m, tools)
	send(t, sess, "read on")
	if requests.Load() != 1 {
		t.Errorf("page fetched again after reopening")
	}
	if got := toolResultTexts(sess.State()); !strings.Contains(got[len(got)-1], "[bytes 400-") {
		t.Errorf("part after reopening = %q", got[len(got)-1])
	}
}

func TestRecordedPage_matchesRedirectTarget(t *testing.T) {
	srv, _ := pageServer(t, "<p>moved</p>")
	mux := http.NewServeMux()
	mux.Handle("/old", http.RedirectHandler(srv.URL+"/page", http.StatusFound))
	old := httptest.NewServer(mux)
	t.Cleanup(old.Close)

	m := Script(Calls("", Call("c1", web.FetchToolName, map[string]any{"url": old.URL + "/old"})), Reply("done"))
	sess := open(t, memstore.New(), m, web.Tools{Fetch: web.HTTP{Client: http.DefaultClient}})
	send(t, sess, "read")

	for _, url := range []string{old.URL + "/old", srv.URL + "/page"} {
		page, ok := web.RecordedPage(sess.State(), url)
		if !ok || page.Text != "moved" || page.URL != srv.URL+"/page" {
			t.Errorf("RecordedPage(%s) = %+v, %v", url, page, ok)
		}
	}
	if _, ok := web.RecordedPage(sess.State(), "https://example.com"); ok {
		t.Error("a page that was not fetched is recorded")
	}
}
