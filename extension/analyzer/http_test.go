package analyzer_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/analyzer"
)

func TestRecorder_Handler(t *testing.T) {
	rec := &analyzer.Recorder{}
	m := auxModel(t, rec, "x", &Model{Responses: []Response{Reply("1"), Reply("2")}, ByCall: true})
	hello := ai.ChatRequest{Messages: []ai.Message{ai.UserText("hello")}, Tools: []ai.ToolDecl{decl("a", "A")}}
	for range 2 {
		drain(m.Stream(t.Context(), hello))
	}
	srv := httptest.NewServer(http.StripPrefix("/analyzer", rec.Handler()))
	defer srv.Close()
	fetch := func(path string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	get := func(path string, v any) string {
		t.Helper()
		res := fetch(path)
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %s", path, res.Status)
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(res.Body)
		if v != nil {
			if err := json.Unmarshal(buf.Bytes(), v); err != nil {
				t.Fatal(err)
			}
		}
		return buf.String()
	}
	if page := get("/analyzer/", nil); !strings.Contains(page, "<title>LLM call analyzer</title>") {
		t.Fatal("no page")
	}
	var list []analyzer.Record
	get("/analyzer/api/records?after=1", &list)
	if len(list) != 1 || list[0].Seq != 2 || list[0].Messages != nil || list[0].Analysis.MessageCount != 1 {
		t.Fatalf("list = %+v", list)
	}
	var d analyzer.Detail
	get("/analyzer/api/records/2", &d)
	if len(d.Messages) != 1 || d.Messages[0].Parts[0].Text != "hello" ||
		d.Tools[0].Name != "a" || d.Response.Parts[0].Text != "2" {
		t.Fatalf("detail = %+v", d)
	}
	res := fetch("/analyzer/api/records/9")
	_ = res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("missing record: %s", res.Status)
	}
}

func TestRecorder_Handler_recordsAfter(t *testing.T) {
	rec := &analyzer.Recorder{}
	m := auxModel(t, rec, "x", &Model{Responses: []Response{Reply("1"), Reply("2")}, ByCall: true})
	for range 2 {
		drain(m.Stream(t.Context(), ai.ChatRequest{Messages: []ai.Message{ai.UserText("hello")}}))
	}
	handler := rec.Handler()

	tests := []struct {
		name         string
		after        string
		expectedCode int
		expectedSeqs []int64
	}{
		{name: "no after lists all", after: "", expectedCode: http.StatusOK, expectedSeqs: []int64{1, 2}},
		{name: "negative lists all", after: "-5", expectedCode: http.StatusOK, expectedSeqs: []int64{1, 2}},
		{name: "after the first", after: "1", expectedCode: http.StatusOK, expectedSeqs: []int64{2}},
		{name: "after the last", after: "2", expectedCode: http.StatusOK, expectedSeqs: []int64{}},
		{
			name:         "after max int64",
			after:        strconv.FormatInt(math.MaxInt64, 10),
			expectedCode: http.StatusOK,
			expectedSeqs: []int64{},
		},
		{name: "not a number", after: "x", expectedCode: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			url := "http://localhost/api/records?after=" + tt.after
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
			res := httptest.NewRecorder()

			handler.ServeHTTP(res, req)

			if res.Code != tt.expectedCode {
				t.Fatalf("status %d, want %d: %s", res.Code, tt.expectedCode, res.Body)
			}
			if tt.expectedCode != http.StatusOK {
				return
			}
			var list []analyzer.Record
			if err := json.Unmarshal(res.Body.Bytes(), &list); err != nil {
				t.Fatal(err)
			}
			seqs := []int64{}
			for _, r := range list {
				seqs = append(seqs, r.Seq)
			}
			if !slices.Equal(seqs, tt.expectedSeqs) {
				t.Errorf("seqs %v, want %v", seqs, tt.expectedSeqs)
			}
		})
	}
}

func TestRecorder_Handler_recordsScope(t *testing.T) {
	var log strings.Builder
	for seq, scope := range []string{"a", "b", "", "a"} {
		line := fmt.Sprintf(
			`{"record":{"seq":%d,"scope":%q,"label":"agent",`+
				`"start":"2025-01-01T00:00:00Z","durationMs":1,"analysis":{"prefix":{"status":"first"}}}}`,
			seq+1,
			scope,
		)
		log.WriteString(line + "\n")
	}
	rec := &analyzer.Recorder{}
	if err := rec.Load(strings.NewReader(log.String())); err != nil {
		t.Fatal(err)
	}
	handler := rec.Handler()

	tests := []struct {
		name         string
		query        string
		expectedSeqs []int64
	}{
		{name: "no scope lists all", query: "", expectedSeqs: []int64{1, 2, 3, 4}},
		{name: "one scope", query: "?scope=a", expectedSeqs: []int64{1, 4}},
		{name: "empty scope lists those without one", query: "?scope=", expectedSeqs: []int64{3}},
		{name: "unknown scope", query: "?scope=c", expectedSeqs: []int64{}},
		{name: "scope and after", query: "?scope=a&after=1", expectedSeqs: []int64{4}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost/api/records"+tt.query, nil)
			res := httptest.NewRecorder()

			handler.ServeHTTP(res, req)

			if res.Code != http.StatusOK {
				t.Fatalf("status %d: %s", res.Code, res.Body)
			}
			var list []analyzer.Record
			if err := json.Unmarshal(res.Body.Bytes(), &list); err != nil {
				t.Fatal(err)
			}
			seqs := []int64{}
			for _, r := range list {
				seqs = append(seqs, r.Seq)
			}
			if !slices.Equal(seqs, tt.expectedSeqs) {
				t.Errorf("seqs %v, want %v", seqs, tt.expectedSeqs)
			}
		})
	}
}

func TestRecorder_Handler_host(t *testing.T) {
	rec := &analyzer.Recorder{AllowedHosts: []string{"Analyzer.Example.com", "[2001:db8::1]:8080"}}
	handler := http.StripPrefix("/analyzer", rec.Handler())

	tests := []struct {
		name         string
		host         string
		expectedCode int
	}{
		{name: "localhost", host: "localhost", expectedCode: http.StatusOK},
		{name: "localhost with port", host: "localhost:9000", expectedCode: http.StatusOK},
		{name: "localhost upper case with dot", host: "LOCALHOST.:9000", expectedCode: http.StatusOK},
		{name: "subdomain of localhost", host: "app.localhost:9000", expectedCode: http.StatusOK},
		{name: "ipv4 loopback", host: "127.0.0.1:9000", expectedCode: http.StatusOK},
		{name: "other ipv4 loopback", host: "127.1.2.3", expectedCode: http.StatusOK},
		{name: "ipv6 loopback", host: "[::1]:9000", expectedCode: http.StatusOK},
		{name: "ipv6 loopback without port", host: "[::1]", expectedCode: http.StatusOK},
		{name: "allowed host", host: "analyzer.example.com:443", expectedCode: http.StatusOK},
		{name: "allowed ipv6 host on another port", host: "[2001:db8::1]", expectedCode: http.StatusOK},
		{name: "rebinding host", host: "attacker.example:9000", expectedCode: http.StatusForbidden},
		{name: "loopback address as subdomain", host: "127.0.0.1.attacker.example", expectedCode: http.StatusForbidden},
		{name: "localhost as subdomain", host: "localhost.attacker.example", expectedCode: http.StatusForbidden},
		{name: "unspecified address", host: "0.0.0.0:9000", expectedCode: http.StatusForbidden},
		{name: "lan address", host: "192.168.1.2:9000", expectedCode: http.StatusForbidden},
		{name: "no host", host: "", expectedCode: http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for _, path := range []string{"/analyzer/", "/analyzer/api/records"} {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
				req.Host = tt.host
				res := httptest.NewRecorder()

				handler.ServeHTTP(res, req)

				if res.Code != tt.expectedCode {
					t.Errorf("GET %s for %q: status %d, want %d", path, tt.host, res.Code, tt.expectedCode)
				}
			}
		})
	}
}

func TestRecorder_Handler_hostDefault(t *testing.T) {
	handler := (&analyzer.Recorder{}).Handler()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://analyzer.example.com/api/records", nil)
	res := httptest.NewRecorder()

	handler.ServeHTTP(res, req)

	if res.Code != http.StatusForbidden {
		t.Fatalf("status %d, want %d: other hosts need AllowedHosts", res.Code, http.StatusForbidden)
	}
}
