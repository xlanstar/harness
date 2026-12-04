package proxy_test

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/proxy"
)

func TestWriteError(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	proxy.WriteError(rec, http.StatusTooManyRequests, proxy.CodeQuotaExceeded, "used up")

	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("status = %d, want 429", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	var f proxy.Frame
	if err := json.Unmarshal(rec.Body.Bytes(), &f); err != nil {
		t.Fatal(err)
	}
	if want := (&proxy.Error{Code: proxy.CodeQuotaExceeded, Message: "used up"}); !reflect.DeepEqual(f.Error, want) {
		t.Errorf("frame error = %+v, want %+v", f.Error, want)
	}
}

func TestWriteFailure(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	failure := &proxy.Error{
		Code:     proxy.CodeRefused,
		Message:  "refused",
		Usage:    &ai.Usage{Input: 40, Output: 1},
		Provider: "openai",
		Model:    "gpt-x",
	}
	proxy.WriteFailure(rec, http.StatusBadGateway, failure)

	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	var f proxy.Frame
	if err := json.Unmarshal(rec.Body.Bytes(), &f); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.Error, failure) {
		t.Errorf("frame error = %+v, want %+v", f.Error, failure)
	}
}

func TestWriteFailure_retryAfter(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	failure := &proxy.Error{Code: proxy.CodeTransient, RetryAfter: 1500 * time.Millisecond}
	proxy.WriteFailure(rec, http.StatusServiceUnavailable, failure)

	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After = %q, want 2 (rounded up)", got)
	}
	var f proxy.Frame
	if err := json.Unmarshal(rec.Body.Bytes(), &f); err != nil {
		t.Fatal(err)
	}
	if f.Error == nil || f.Error.RetryAfter != 1500*time.Millisecond {
		t.Errorf("frame error = %+v, want RetryAfter 1.5s", f.Error)
	}
}

func TestWriteResult(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	result := ai.ImageResult{
		Output: []ai.Part{{Type: ai.PartImage, MediaType: "image/png", Data: []byte("png")}},
		Model:  "m",
	}
	if err := proxy.WriteResult(rec, result); err != nil {
		t.Fatal(err)
	}

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	var got ai.ImageResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, result) {
		t.Errorf("body = %+v, want %+v", got, result)
	}
}

// TestWriteResult_unencodable checks that a result JSON cannot carry is
// reported as the model's failure, not sent as a broken 200 reply.
func TestWriteResult_unencodable(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	result := ai.ClassifierResult{Answers: map[string]ai.ClassifierAnswer{"done": ai.BoolAnswer{Probability: math.NaN()}}}
	if err := proxy.WriteResult(rec, result); err == nil {
		t.Error("no error")
	}

	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
	var f proxy.Frame
	if err := json.Unmarshal(rec.Body.Bytes(), &f); err != nil {
		t.Fatal(err)
	}
	if f.Error == nil || f.Error.Code != proxy.CodeUpstream {
		t.Errorf("frame = %+v, want an %s error", f, proxy.CodeUpstream)
	}
}

func TestStreamWriter(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	s := proxy.NewStreamWriter(rec)
	if !rec.Flushed {
		t.Error("headers are not flushed when the stream starts")
	}
	chunk := ai.Chunk{Index: 0, Type: ai.PartText, Text: "hi"}
	if err := s.Send(chunk); err != nil {
		t.Fatal(err)
	}
	if err := s.SendError(proxy.CodeUpstream, "boom"); err != nil {
		t.Fatal(err)
	}

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/x-ndjson" {
		t.Errorf("Content-Type = %q", ct)
	}
	lines := strings.Split(strings.TrimSuffix(rec.Body.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want one frame per line:\n%s", len(lines), rec.Body)
	}
	var first, second proxy.Frame
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatal(err)
	}
	if first.Chunk == nil || !reflect.DeepEqual(*first.Chunk, chunk) || first.Error != nil {
		t.Errorf("first frame = %+v, want the chunk", first)
	}
	if second.Error == nil || second.Error.Code != proxy.CodeUpstream || second.Chunk != nil {
		t.Errorf("second frame = %+v, want the error", second)
	}
}
