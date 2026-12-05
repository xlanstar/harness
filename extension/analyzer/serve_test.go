package analyzer_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/xlanstar/harness/extension/analyzer"
)

func TestServe(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:0", "localhost:0"} {
		t.Run(addr, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			hello := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello") })
			url, wait, err := analyzer.Serve(ctx, addr, hello)
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(url, ":0") || strings.HasSuffix(url, "/") {
				t.Fatalf("url = %q, want the chosen port without a trailing slash", url)
			}
			if body, err := get(t.Context(), url+"/"); err != nil || body != "hello" {
				t.Fatalf("GET = %q, %v", body, err)
			}
			cancel()
			if err := wait(); err != nil {
				t.Fatalf("wait = %v", err)
			}
			if _, err := get(t.Context(), url+"/"); err == nil {
				t.Fatal("served after ctx was done")
			}
		})
	}
}

func TestServe_notLoopback(t *testing.T) {
	for _, addr := range []string{":0", "0.0.0.0:0"} {
		t.Run(addr, func(t *testing.T) {
			_, _, err := analyzer.Serve(t.Context(), addr, http.NotFoundHandler())
			if err == nil || !strings.Contains(err.Error(), "loopback") {
				t.Fatalf("err = %v, want a loopback error", err)
			}
		})
	}
}

// TestServe_finishesRequests checks that the shutdown lets a request in
// progress finish, and that wait waits for it.
func TestServe_finishesRequests(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	slow := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(w, "done")
	})
	url, wait, err := analyzer.Serve(ctx, "127.0.0.1:0", slow)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		body string
		err  error
	}
	got := make(chan result, 1)
	go func() {
		body, err := get(t.Context(), url+"/")
		got <- result{body: body, err: err}
	}()
	<-started
	cancel()
	waited := make(chan error, 1)
	go func() { waited <- wait() }()
	select {
	case err := <-waited:
		t.Fatalf("wait returned during a request: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-waited; err != nil {
		t.Fatalf("wait = %v", err)
	}
	if r := <-got; r.err != nil || r.body != "done" {
		t.Fatalf("GET = %q, %v", r.body, r.err)
	}
}

func get(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	return string(body), err
}
