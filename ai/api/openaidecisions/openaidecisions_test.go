package openaidecisions

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/openai/openai-go/v3"

	"github.com/xlanstar/harness/ai"
)

const testProvider = "openai"

// questions asks one question of each type.
var questions = map[string]ai.ClassifierQuestion{
	"category": ai.ChoiceQuestion{
		Instructions: "Classify the message",
		Criteria:     map[string]string{"success": "Successful", "failure": ""},
	},
	"satisfaction": ai.ScoreQuestion{Instructions: "Score satisfaction", Levels: []string{"low", "neutral", "high"}},
	"approved":     ai.BoolQuestion{Instructions: "Does the user approve?", True: "Approval", False: "No approval"},
}

// Answers to questions, as the API returns them.
const (
	choiceAnswerJSON = `{"type":"choice","name":"category","choice":"success",` +
		`"probabilities":[{"value":"success","probability":0.9},{"value":"failure","probability":0.1}],"confidence":0.8}`
	scoreAnswerJSON = `{"type":"score","name":"satisfaction","score":1.8,"probabilities":[` +
		`{"value":0,"label":"low","probability":0.05},{"value":1,"label":"neutral","probability":0.1},` +
		`{"value":2,"label":"high","probability":0.85}],"confidence":0.7}`
	predicateAnswerJSON = `{"type":"predicate","name":"approved","probability":0.95}`
)

// usageJSON has 30 cached and 4 written of its 164 input tokens, and 1
// reasoning token of its 2 output tokens.
const usageJSON = `{"input_tokens":164,"input_tokens_details":{"cached_tokens":30,"cache_write_tokens":4},` +
	`"output_tokens":2,"output_tokens_details":{"reasoning_tokens":1},"total_tokens":166}`

func reply(answers ...string) string {
	return `{"model":"gpt-6-luna-2026","answers":[` + strings.Join(answers, ",") + `],"usage":` + usageJSON + `}`
}

func isNear(a, b float64) bool { return math.Abs(a-b) < 1e-12 }

// serve answers every request with status and body, counting the requests
// and recording the last one's body.
func serve(t *testing.T, status int, body string) (*httptest.Server, *atomic.Int32, *map[string]any) {
	t.Helper()
	var (
		sent atomic.Int32
		got  map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent.Add(1)
		if r.URL.Path != "/decisions" || r.Header.Get("Authorization") != "Bearer k" {
			http.Error(w, "unexpected "+r.URL.Path+" "+r.Header.Get("Authorization"), http.StatusNotFound)
			return
		}
		b, _ := io.ReadAll(r.Body)
		got = nil
		_ = json.Unmarshal(b, &got)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &sent, &got
}

func newModel(baseURL string) *Model {
	return &Model{
		Provider: testProvider, BaseURL: baseURL, APIKey: "k", ID: "gpt-6-luna",
		Pricing: ai.Pricing{Input: 0.1, Output: 1, CacheRead: 0.01, CacheWrite: 0.2},
	}
}

func asJSON(t *testing.T, s string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestModel_Info(t *testing.T) {
	info := newModel("http://localhost").Info()
	want := ai.ModelInfo{
		Provider: testProvider, ID: "gpt-6-luna", Type: ai.ModelTypeClassifier, Images: true,
		Pricing: ai.Pricing{Input: 0.1, Output: 1, CacheRead: 0.01, CacheWrite: 0.2},
	}
	if info != want {
		t.Errorf("Info() = %+v, want %+v", info, want)
	}
}

func TestModel_Classify(t *testing.T) {
	// Answers out of question order: they are matched by name.
	srv, sent, body := serve(t, http.StatusOK, reply(predicateAnswerJSON, scoreAnswerJSON, choiceAnswerJSON))
	m := newModel(srv.URL)
	req := ai.ClassifierRequest{
		State:       json.RawMessage(`{ "text": "The deployment succeeded, thank you." }`),
		Questions:   questions,
		Temperature: 1.5,
	}

	res, err := m.Classify(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}

	if sent.Load() != 1 {
		t.Errorf("sent %d requests, want 1", sent.Load())
	}
	wantBody := asJSON(t, `{
		"model": "gpt-6-luna",
		"input": "{\"text\":\"The deployment succeeded, thank you.\"}",
		"questions": [
			{"type": "predicate", "name": "approved",
			 "instructions": "Does the user approve?\n\nTrue means: Approval\nFalse means: No approval"},
			{"type": "choice", "name": "category", "instructions": "Classify the message",
			 "choices": [{"value": "failure"}, {"value": "success", "description": "Successful"}]},
			{"type": "score", "name": "satisfaction", "instructions": "Score satisfaction",
			 "levels": [{"label": "low"}, {"label": "neutral"}, {"label": "high"}]}
		]
	}`)
	if !reflect.DeepEqual(*body, wantBody) {
		t.Errorf("body = %v\nwant %v", *body, wantBody)
	}
	wantAnswers := map[string]ai.ClassifierAnswer{
		"category": ai.ChoiceAnswer{
			Label: "success", Probabilities: map[string]float64{"success": 0.9, "failure": 0.1}, Confidence: 0.8,
		},
		"satisfaction": ai.ScoreAnswer{Score: 1.8, Probabilities: []float64{0.05, 0.1, 0.85}, Confidence: 0.7},
		"approved":     ai.BoolAnswer{Probability: 0.95},
	}
	if !reflect.DeepEqual(res.Answers, wantAnswers) {
		t.Errorf("answers = %+v\nwant %+v", res.Answers, wantAnswers)
	}
	wantCost := (130*0.1 + 2*1 + 30*0.01 + 4*0.2) / 1e6
	u := res.Usage
	if u.Input != 130 || u.CacheRead != 30 || u.CacheWrite != 4 ||
		u.Output != 2 || u.Reasoning != 1 || !isNear(u.CostUSD, wantCost) {
		t.Errorf("usage = %+v, want cost %v", u, wantCost)
	}
	if res.Provider != testProvider || res.Model != "gpt-6-luna-2026" {
		t.Errorf("provider, model = %q, %q", res.Provider, res.Model)
	}
}

func TestModel_Classify_input(t *testing.T) {
	approvedOnly := map[string]ai.ClassifierQuestion{"approved": questions["approved"]}
	tests := []struct {
		name string
		req  ai.ClassifierRequest
		want string
	}{
		{
			name: "no state",
			req:  ai.ClassifierRequest{Questions: approvedOnly},
			want: `"{}"`,
		},
		{
			name: "images after the state in one user message",
			req: ai.ClassifierRequest{
				State: json.RawMessage(`{"a": 1}`),
				Images: []ai.Part{
					{Type: ai.PartImage, MediaType: "image/png", Data: []byte("image")},
					{Type: ai.PartImage, URL: "https://example.com/a.jpg"},
				},
				Questions: approvedOnly,
			},
			want: `[{"role": "user", "content": [
				{"type": "input_text", "text": "{\"a\":1}"},
				{"type": "input_image", "image_url": "data:image/png;base64,aW1hZ2U="},
				{"type": "input_image", "image_url": "https://example.com/a.jpg"}
			]}]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv, _, body := serve(t, http.StatusOK, reply(predicateAnswerJSON))

			if _, err := newModel(srv.URL).Classify(t.Context(), tt.req); err != nil {
				t.Fatal(err)
			}

			if got, want := (*body)["input"], asJSON(t, tt.want); !reflect.DeepEqual(got, want) {
				t.Errorf("input = %v, want %v", got, want)
			}
		})
	}
}

// Unusable answers fail the call, but the request was billed: the result
// still reports its usage.
func TestModel_Classify_unusableAnswers(t *testing.T) {
	tests := []struct {
		name      string
		approved  string
		wantError string
		isRefusal bool
	}{
		{
			name:      "refusal",
			approved:  `{"type":"refusal","name":"approved"}`,
			wantError: `question "approved": ai: refused: the model refused to answer`,
			isRefusal: true,
		},
		{
			name:      "missing",
			approved:  `{"type":"predicate","name":"other","probability":0.5}`,
			wantError: `no answer to question "approved"`,
		},
		{
			name:      "wrong type",
			approved:  `{"type":"score","name":"approved","score":1,"confidence":1,"probabilities":[]}`,
			wantError: `question "approved": got a "score" answer, want a predicate`,
		},
		{
			name:      "no probability",
			approved:  `{"type":"predicate","name":"approved"}`,
			wantError: "no probability",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv, _, _ := serve(t, http.StatusOK, reply(choiceAnswerJSON, scoreAnswerJSON, tt.approved))

			res, err := newModel(srv.URL).Classify(t.Context(), ai.ClassifierRequest{Questions: questions})

			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Errorf("err = %v, want it to contain %q", err, tt.wantError)
			}
			if errors.Is(err, ai.ErrRefused) != tt.isRefusal {
				t.Errorf("errors.Is(err, ai.ErrRefused) = %t, want %t", !tt.isRefusal, tt.isRefusal)
			}
			if res.Answers != nil || res.Usage.Input != 130 || res.Provider != testProvider || res.Model != "gpt-6-luna-2026" {
				t.Errorf("result = %+v, want the usage, provider and model without answers", res)
			}
		})
	}
}

func TestModel_Classify_invalidChoiceAnswers(t *testing.T) {
	choice := map[string]ai.ClassifierQuestion{"category": questions["category"]}
	tests := []struct {
		name      string
		answer    string
		wantError string
	}{
		{
			name:      "choice not a label",
			answer:    `{"type":"choice","name":"category","choice":true,"probabilities":[],"confidence":1}`,
			wantError: "not a label",
		},
		{
			name:      "no confidence",
			answer:    `{"type":"choice","name":"category","choice":"success","probabilities":[]}`,
			wantError: "no confidence",
		},
		{
			name: "probability without value",
			answer: `{"type":"choice","name":"category","choice":"success",` +
				`"probabilities":[{"probability":1}],"confidence":1}`,
			wantError: "invalid probability",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv, _, _ := serve(t, http.StatusOK, reply(tt.answer))

			_, err := newModel(srv.URL).Classify(t.Context(), ai.ClassifierRequest{Questions: choice})

			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Errorf("err = %v, want it to contain %q", err, tt.wantError)
			}
		})
	}
}

func TestLevelProbabilities(t *testing.T) {
	levels := []string{"low", "mid", "mid", "high"}
	tests := []struct {
		name string
		wire string
		want []float64
	}{
		{
			name: "by label",
			wire: `[{"value":9,"label":"high","probability":0.75},{"value":9,"label":"low","probability":0.25}]`,
			want: []float64{0.25, 0, 0, 0.75},
		},
		{
			name: "duplicate labels by value",
			wire: `[{"value":1,"label":"mid","probability":0.5},{"value":2,"label":"mid","probability":0.5}]`,
			want: []float64{0, 0.5, 0.5, 0},
		},
		{
			name: "unknown label by value",
			wire: `[{"value":3,"label":"HIGH","probability":1}]`,
			want: []float64{0, 0, 0, 1},
		},
		{
			name: "no level matches",
			wire: `[{"value":7,"label":"other","probability":1},{"label":"none","probability":0}]`,
			want: nil,
		},
		{
			name: "none reported",
			wire: `[]`,
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var wire []sdk.DecisionAnswerScoreProbability
			if err := json.Unmarshal([]byte(tt.wire), &wire); err != nil {
				t.Fatal(err)
			}

			if got := levelProbabilities(wire, levels); !slices.Equal(got, tt.want) || (got == nil) != (tt.want == nil) {
				t.Errorf("levelProbabilities = %v, want %v", got, tt.want)
			}
		})
	}
}

// The gateway's 504 recurs for the same input: it is neither retried nor
// marked transient, and its HTML page is not the message.
func TestModel_Classify_gatewayTimeout(t *testing.T) {
	srv, sent, _ := serve(t, http.StatusGatewayTimeout, "<!DOCTYPE html><html>Gateway time-out</html>")
	m := newModel(srv.URL) // the SDK's default retries

	_, err := m.Classify(t.Context(), ai.ClassifierRequest{Questions: questions})

	if err == nil || errors.Is(err, ai.ErrTransient) {
		t.Fatalf("err = %v, want a permanent error", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "timed out at the gateway") || strings.Contains(msg, "<html>") {
		t.Errorf("err = %q", msg)
	}
	if apiErr, ok := errors.AsType[*ai.APIError](err); !ok || apiErr.Status != http.StatusGatewayTimeout {
		t.Errorf("err = %v, want an ai.APIError with status 504", err)
	}
	if sent.Load() != 1 {
		t.Errorf("sent %d requests, want 1", sent.Load())
	}
}

func TestModel_Classify_transient(t *testing.T) {
	srv, _, _ := serve(t, http.StatusServiceUnavailable, `{"error":{"message":"overloaded"}}`)
	var noRetries int
	m := newModel(srv.URL)
	m.MaxRetries = &noRetries

	_, err := m.Classify(t.Context(), ai.ClassifierRequest{Questions: questions})

	if !errors.Is(err, ai.ErrTransient) {
		t.Fatalf("err = %v, want ai.ErrTransient", err)
	}
}

// An error reply is an ai.APIError, with the wait the server asked for.
func TestModel_Classify_apiError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(rateLimited))
	defer srv.Close()
	var noRetries int
	m := newModel(srv.URL)
	m.MaxRetries = &noRetries

	_, err := m.Classify(t.Context(), ai.ClassifierRequest{Questions: questions})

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

func TestModel_Classify_rejectsBeforeSending(t *testing.T) {
	image := ai.Part{Type: ai.PartImage, MediaType: "image/png", Data: []byte("image")}
	tests := []struct {
		name            string
		isProviderUnset bool
		req             ai.ClassifierRequest
		wantError       string
	}{
		{
			name:      "too many images",
			req:       ai.ClassifierRequest{Images: slices.Repeat([]ai.Part{image}, 129), Questions: questions},
			wantError: "at most 128 images, got 129",
		},
		{
			name:      "not an image",
			req:       ai.ClassifierRequest{Images: []ai.Part{ai.TextPart("x")}, Questions: questions},
			wantError: "image 0 is a text part",
		},
		{
			name:      "no questions",
			req:       ai.ClassifierRequest{},
			wantError: "no classifier questions",
		},
		{
			name:      "invalid state",
			req:       ai.ClassifierRequest{State: json.RawMessage(`{`), Questions: questions},
			wantError: "not valid json",
		},
		{
			name: "one label",
			req: ai.ClassifierRequest{Questions: map[string]ai.ClassifierQuestion{
				"q": ai.ChoiceQuestion{Instructions: "pick", Criteria: map[string]string{"a": ""}},
			}},
			wantError: "at least two labels",
		},
		{
			name:            "no provider",
			isProviderUnset: true,
			req:             ai.ClassifierRequest{Questions: questions},
			wantError:       "provider name is not set",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv, sent, _ := serve(t, http.StatusOK, reply(choiceAnswerJSON, scoreAnswerJSON, predicateAnswerJSON))
			m := newModel(srv.URL)
			if tt.isProviderUnset {
				m.Provider = ""
			}

			_, err := m.Classify(t.Context(), tt.req)

			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Errorf("err = %v, want it to contain %q", err, tt.wantError)
			}
			if sent.Load() != 0 {
				t.Errorf("sent %d requests, want none", sent.Load())
			}
		})
	}
}
