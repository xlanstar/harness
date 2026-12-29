package openaiimages

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xlanstar/harness/ai"
)

const testProvider = "openai"

// reply returns an Images API reply with one image per payload.
func reply(format string, inputText, inputImages, output int, payloads ...string) string {
	data := make([]map[string]string, len(payloads))
	for i, p := range payloads {
		data[i] = map[string]string{"b64_json": base64.StdEncoding.EncodeToString([]byte(p))}
	}
	b, _ := json.Marshal(map[string]any{
		"created": 1, "data": data, "output_format": format,
		"usage": map[string]any{
			"input_tokens":         inputText + inputImages,
			"input_tokens_details": map[string]int{"text_tokens": inputText, "image_tokens": inputImages},
			"output_tokens":        output,
			"total_tokens":         inputText + inputImages + output,
		},
	})
	return string(b)
}

func isNear(a, b float64) bool { return math.Abs(a-b) < 1e-12 }

func TestModel_Generate(t *testing.T) {
	var (
		path string
		body map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply("webp", 10, 0, 1000, "one", "two"))
	}))
	defer srv.Close()
	m := &Model{
		Provider: testProvider, APIKey: "k", BaseURL: srv.URL, ID: "gpt-image-x",
		Quality: "high", Background: "transparent", OutputFormat: "webp",
		Pricing: ai.Pricing{Input: 5, Output: 40},
	}
	req := ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat"), ai.TextPart("watercolor")}, Count: 2, Size: "1024x1536"}

	res, err := m.Generate(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}

	if path != "/images/generations" {
		t.Errorf("path = %s", path)
	}
	want := map[string]any{
		"prompt": "a cat\n\nwatercolor", "model": "gpt-image-x", "n": 2.0, "size": "1024x1536",
		"quality": "high", "background": "transparent", "output_format": "webp",
	}
	for k, v := range want {
		if body[k] != v {
			t.Errorf("body[%q] = %v, want %v", k, body[k], v)
		}
	}
	if len(res.Output) != 2 || string(res.Output[1].Data) != "two" || res.Output[0].MediaType != "image/webp" {
		t.Errorf("output = %+v", res.Output)
	}
	if res.Usage.Input != 10 || res.Usage.Output != 1000 || !isNear(res.Usage.CostUSD, (10*5+1000*40)/1e6) {
		t.Errorf("usage = %+v", res.Usage)
	}
	if res.Provider != testProvider || res.Model != "gpt-image-x" {
		t.Errorf("provider, model = %q, %q", res.Provider, res.Model)
	}
}

func TestModel_Generate_oneImageSendsNoCount(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply("", 1, 0, 1, "png"))
	}))
	defer srv.Close()
	m := &Model{Provider: testProvider, BaseURL: srv.URL, ID: "gpt-image-x"}

	res, err := m.Generate(t.Context(), ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}})
	if err != nil {
		t.Fatal(err)
	}

	for _, k := range []string{"n", "size", "quality", "background", "output_format"} {
		if _, ok := body[k]; ok {
			t.Errorf("%s sent without being set: %v", k, body)
		}
	}
	if res.Output[0].MediaType != "image/png" {
		t.Errorf("media type = %q, want the API's default png", res.Output[0].MediaType)
	}
}

func TestModel_Generate_edit(t *testing.T) {
	var (
		path, prompt, model string
		files               []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		prompt, model = r.FormValue("prompt"), r.FormValue("model")
		for _, headers := range r.MultipartForm.File {
			for _, h := range headers {
				f, _ := h.Open()
				b, _ := io.ReadAll(f)
				_ = f.Close()
				files = append(files, h.Header.Get("Content-Type")+":"+string(b))
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply("png", 10, 200, 1000, "edited"))
	}))
	defer srv.Close()
	m := &Model{
		Provider: testProvider, BaseURL: srv.URL, ID: "gpt-image-x",
		Pricing: ai.Pricing{Input: 5, Output: 40}, ImageInputPrice: 10,
	}
	req := ai.ImageRequest{Input: []ai.Part{
		{Type: ai.PartImage, MediaType: "image/png", Data: []byte("first")},
		{Type: ai.PartImage, MediaType: "image/jpeg", Data: []byte("second")},
		ai.TextPart("put them side by side"),
	}}

	res, err := m.Generate(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}

	if path != "/images/edits" || prompt != "put them side by side" || model != "gpt-image-x" {
		t.Errorf("path, prompt, model = %q, %q, %q", path, prompt, model)
	}
	if strings.Join(files, ",") != "image/png:first,image/jpeg:second" {
		t.Errorf("files = %v", files)
	}
	if string(res.Output[0].Data) != "edited" || !isNear(res.Usage.CostUSD, (10*5+200*10+1000*40)/1e6) {
		t.Errorf("result = %+v", res)
	}
}

func TestModel_Generate_errors(t *testing.T) {
	edit := ai.ImageRequest{Input: []ai.Part{
		{Type: ai.PartImage, MediaType: "image/png", Data: []byte("png")}, ai.TextPart("make it blue"),
	}}
	tests := []struct {
		name      string
		status    int
		reply     string
		req       ai.ImageRequest
		wantSent  int
		wantError string
	}{
		{
			name:      "no text",
			req:       ai.ImageRequest{},
			wantError: "no text",
		},
		{
			name: "reference image by url",
			req: ai.ImageRequest{Input: []ai.Part{
				{Type: ai.PartImage, URL: "https://example.com/a.png"}, ai.TextPart("make it blue"),
			}},
			wantError: "not inline data",
		},
		{
			name:      "edit rejected",
			status:    http.StatusBadRequest,
			reply:     `{"error":{"message":"unsupported image"}}`,
			req:       edit,
			wantSent:  1,
			wantError: "unsupported image",
		},
		{
			name:      "generation rejected",
			status:    http.StatusBadRequest,
			reply:     `{"error":{"message":"safety system"}}`,
			req:       ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}},
			wantSent:  1,
			wantError: "safety system",
		},
		{
			name:      "no images in the reply",
			reply:     `{"created":1,"data":[]}`,
			req:       ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}},
			wantSent:  1,
			wantError: "no images",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var sent atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				sent.Add(1)
				w.Header().Set("Content-Type", "application/json")
				if tt.status != 0 {
					w.WriteHeader(tt.status)
				}
				_, _ = io.WriteString(w, tt.reply)
			}))
			defer srv.Close()
			m := &Model{Provider: testProvider, BaseURL: srv.URL, ID: "gpt-image-x"}

			_, err := m.Generate(t.Context(), tt.req)

			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Errorf("err = %v, want it to contain %q", err, tt.wantError)
			}
			if int(sent.Load()) != tt.wantSent {
				t.Errorf("sent %d requests, want %d", sent.Load(), tt.wantSent)
			}
		})
	}
}

func TestModel_Generate_transient(t *testing.T) {
	var sent atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sent.Add(1)
		http.Error(w, `{"error":{"message":"overloaded"}}`, http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	m := &Model{Provider: testProvider, BaseURL: srv.URL, ID: "gpt-image-x"}

	_, err := m.Generate(t.Context(), ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}})

	if !errors.Is(err, ai.ErrTransient) || sent.Load() != 1 {
		t.Fatalf("err = %v after %d requests, want ai.ErrTransient after 1", err, sent.Load())
	}
}

// An error reply is an ai.APIError, with the wait the server asked for.
func TestModel_Generate_apiError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(rateLimited))
	defer srv.Close()
	m := &Model{Provider: testProvider, BaseURL: srv.URL, ID: "gpt-image-x"}

	_, err := m.Generate(t.Context(), ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}})

	checkRateLimited(t, err)
}

func rateLimited(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After-Ms", "1500")
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = io.WriteString(w, `{"error":{"message":"slow down","code":"rate_limit_exceeded"}}`)
}

// checkRateLimited fails t unless err is the transient ai.APIError of
// rateLimited.
func checkRateLimited(t *testing.T, err error) {
	t.Helper()
	apiErr, ok := errors.AsType[*ai.APIError](err)
	if !ok || !errors.Is(err, ai.ErrTransient) {
		t.Fatalf("err = %v, want a transient ai.APIError", err)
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
	if apiErr.Err == nil || got != want {
		t.Errorf("APIError = %+v, want %+v and the SDK's error", *apiErr, want)
	}
}

func TestModel_Generate_refused(t *testing.T) {
	tests := []struct {
		name      string
		reply     string
		isRefusal bool
	}{
		{
			name: "moderation blocked",
			reply: `{"error":{"code":"moderation_blocked",` +
				`"message":"Your request was rejected by the safety system.","type":"image_generation_user_error"}}`,
			isRefusal: true,
		},
		{
			name: "content policy violation",
			reply: `{"error":{"code":"content_policy_violation",` +
				`"message":"Your request was rejected as a result of our safety system.","type":"invalid_request_error"}}`,
			isRefusal: true,
		},
		{
			name:  "other bad request",
			reply: `{"error":{"code":"invalid_size","message":"Invalid size.","type":"invalid_request_error"}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, tt.reply)
			}))
			defer srv.Close()
			m := &Model{Provider: testProvider, BaseURL: srv.URL, ID: "gpt-image-x"}

			_, err := m.Generate(t.Context(), ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}})

			if err == nil || errors.Is(err, ai.ErrRefused) != tt.isRefusal || errors.Is(err, ai.ErrTransient) {
				t.Errorf("err = %v, want refused %t and not transient", err, tt.isRefusal)
			}
		})
	}
}

func TestModel_Generate_invalidSize(t *testing.T) {
	var sent atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sent.Add(1) }))
	defer srv.Close()
	m := &Model{Provider: testProvider, BaseURL: srv.URL, ID: "gpt-image-x"}

	_, err := m.Generate(t.Context(), ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}, Size: "big"})

	if err == nil || sent.Load() != 0 {
		t.Errorf("err = %v after %d requests, want an error before sending", err, sent.Load())
	}
}

func TestModel_Generate_missingProvider(t *testing.T) {
	m := &Model{BaseURL: "http://localhost", ID: "gpt-image-x"}
	if _, err := m.Generate(t.Context(), ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}}); err == nil {
		t.Fatal("no error without a provider name")
	}
}
