package openaiembeddings

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xlanstar/harness/ai"
)

const testProvider = "openai"

// reply returns an Embeddings API reply with the vectors at the indexes.
func reply(model string, promptTokens int, vectors map[int][]float64) string {
	data := []map[string]any{}
	for i, v := range vectors {
		data = append(data, map[string]any{"object": "embedding", "index": i, "embedding": v})
	}
	b, _ := json.Marshal(map[string]any{
		"object": "list", "data": data, "model": model,
		"usage": map[string]int{"prompt_tokens": promptTokens, "total_tokens": promptTokens},
	})
	return string(b)
}

// serve answers every request with status and body, and records the paths
// of the requests and the body of the last one.
func serve(t *testing.T, status int, body string) (*Model, *[]string, *map[string]any) {
	t.Helper()
	var (
		paths []string
		sent  map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &sent)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After-Ms", "1500")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	m := &Model{Provider: testProvider, APIKey: "k", BaseURL: srv.URL, ID: "text-embedding-x"}
	return m, &paths, &sent
}

func TestModel_Info(t *testing.T) {
	m := &Model{Provider: testProvider, ID: "text-embedding-x", ContextWindow: 8191, Pricing: ai.Pricing{Input: 0.02}}
	want := ai.ModelInfo{
		Provider: testProvider, ID: "text-embedding-x", Type: ai.ModelTypeEmbedding, ContextWindow: 8191,
		Pricing: ai.Pricing{Input: 0.02},
	}
	if got := m.Info(); got != want {
		t.Errorf("Info() = %+v, want %+v", got, want)
	}
}

func TestModel_Embed(t *testing.T) {
	// The reply lists the vectors out of order: they are placed by index.
	vectors := map[int][]float64{1: {0, 1}, 0: {0.5, -0.25}}
	m, paths, sent := serve(t, http.StatusOK, reply("text-embedding-x-2026", 4, vectors))
	m.Pricing = ai.Pricing{Input: 0.02}
	req := ai.EmbeddingRequest{Model: "ignored", Input: []string{"a cat", "a dog"}, Dimensions: 2}

	res, err := m.Embed(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(*paths, []string{"/embeddings"}) {
		t.Errorf("paths = %q", *paths)
	}
	want := map[string]any{"model": "text-embedding-x", "dimensions": 2.0, "encoding_format": "float"}
	for k, v := range want {
		if (*sent)[k] != v {
			t.Errorf("body[%q] = %v, want %v", k, (*sent)[k], v)
		}
	}
	if input, _ := json.Marshal((*sent)["input"]); string(input) != `["a cat","a dog"]` {
		t.Errorf("input = %s", input)
	}
	if len(res.Vectors) != 2 || res.Vectors[0][0] != 0.5 || res.Vectors[0][1] != -0.25 || res.Vectors[1][1] != 1 {
		t.Errorf("vectors = %v", res.Vectors)
	}
	if res.Provider != testProvider || res.Model != "text-embedding-x-2026" || res.Usage.Input != 4 ||
		math.Abs(res.Usage.CostUSD-4*0.02/1e6) > 1e-15 {
		t.Errorf("result = %+v", res)
	}
}

func TestModel_Embed_sendsNoDimensions(t *testing.T) {
	m, _, sent := serve(t, http.StatusOK, reply("", 1, map[int][]float64{0: {1}}))

	res, err := m.Embed(t.Context(), ai.EmbeddingRequest{Input: []string{"a"}})
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := (*sent)["dimensions"]; ok {
		t.Errorf("dimensions sent: %v", *sent)
	}
	// A reply without the model reports the requested one.
	if res.Model != "text-embedding-x" {
		t.Errorf("model = %q", res.Model)
	}
}

func TestModel_Embed_errors(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		body        string
		req         ai.EmbeddingRequest
		isTransient bool
		isBilled    bool
		wantError   string
	}{
		{name: "invalid request", req: ai.EmbeddingRequest{}, wantError: "no text"},
		{
			name: "missing vector", status: http.StatusOK, body: reply("m", 3, map[int][]float64{0: {1}}),
			req: ai.EmbeddingRequest{Input: []string{"a", "b"}}, isBilled: true, wantError: "no embedding for input 1",
		},
		{
			name: "index out of range", status: http.StatusOK, body: reply("m", 3, map[int][]float64{0: {1}, 5: {1}}),
			req: ai.EmbeddingRequest{Input: []string{"a", "b"}}, isBilled: true, wantError: "input 5 of 2",
		},
		{
			name: "rate limited", status: http.StatusTooManyRequests,
			body: `{"error":{"message":"slow down","type":"requests","code":"rate_limit_exceeded"}}`,
			req:  ai.EmbeddingRequest{Input: []string{"a"}}, isTransient: true, wantError: "slow down",
		},
		{
			name: "input too long", status: http.StatusBadRequest,
			body: `{"error":{"message":"maximum context length is 8192 tokens","type":"invalid_request_error"}}`,
			req:  ai.EmbeddingRequest{Input: []string{"a"}}, wantError: "8192",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, paths, _ := serve(t, tt.status, tt.body)

			res, err := m.Embed(t.Context(), tt.req)

			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("err = %v, want %q", err, tt.wantError)
			}
			if errors.Is(err, ai.ErrTransient) != tt.isTransient {
				t.Errorf("transient = %v, want %v", errors.Is(err, ai.ErrTransient), tt.isTransient)
			}
			if isBilled := res.Usage.Input > 0; isBilled != tt.isBilled {
				t.Errorf("usage = %+v, want billed %v", res.Usage, tt.isBilled)
			}
			wantSent := 1
			if tt.status == 0 {
				wantSent = 0 // an invalid request
			}
			if len(*paths) != wantSent {
				t.Errorf("sent %d requests, want %d", len(*paths), wantSent)
			}
		})
	}
}

// An error reply is an ai.APIError, with the wait the server asked for.
func TestModel_Embed_apiError(t *testing.T) {
	m, _, _ := serve(t, http.StatusTooManyRequests,
		`{"error":{"message":"slow down","type":"requests","code":"rate_limit_exceeded"}}`)

	_, err := m.Embed(t.Context(), ai.EmbeddingRequest{Input: []string{"a"}})

	apiErr, ok := errors.AsType[*ai.APIError](err)
	if !ok {
		t.Fatalf("err = %v, want an ai.APIError", err)
	}
	want := ai.APIError{
		Provider:   testProvider,
		Status:     429,
		Code:       "rate_limit_exceeded",
		Message:    "slow down",
		RetryAfter: 1500 * time.Millisecond,
	}
	got := *apiErr
	got.Err = nil
	if got != want {
		t.Errorf("APIError = %+v, want %+v", got, want)
	}
}

func TestModel_Embed_missingProvider(t *testing.T) {
	m := &Model{BaseURL: "http://localhost", ID: "x"}
	if _, err := m.Embed(t.Context(), ai.EmbeddingRequest{Input: []string{"a"}}); err == nil {
		t.Error("no error without a provider name")
	}
}
