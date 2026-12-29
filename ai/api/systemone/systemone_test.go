package systemone_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/api/systemone"
)

const testProvider = "typesafe"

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
	choiceAnswerJSON = `"category":{"type":"choice","choice":"success",` +
		`"probabilities":{"success":0.9,"failure":0.1},"confidence":0.8}`
	scoreAnswerJSON = `"satisfaction":{"type":"score","score":1.8,"confidence":0.7,` +
		`"legend":{"0":"low","1":"neutral","2":"high"},"probabilities":{"0":0.05,"1":0.1,"2":0.85}}`
	noulAnswerJSON = `"approved":{"type":"noul","noul":0.95}`
)

const usageJSON = `{"input_tokens":164,"output_tokens":2}`

func reply(answers ...string) string {
	return `{"model":"jev-1.14.0","answers":{` + strings.Join(answers, ",") + `},"usage":` + usageJSON + `}`
}

func isNear(a, b float64) bool { return math.Abs(a-b) < 1e-12 }

// exchange is what the server saw of the last request.
type exchange struct {
	sent   atomic.Int32
	header http.Header
	body   map[string]any
}

// serve answers every request to /systemone with status and body.
func serve(t *testing.T, status int, body string) (*httptest.Server, *exchange) {
	t.Helper()
	var x exchange
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		x.sent.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/systemone" {
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			return
		}
		b, _ := io.ReadAll(r.Body)
		x.header, x.body = r.Header.Clone(), nil
		_ = json.Unmarshal(b, &x.body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &x
}

func newModel(baseURL string) *systemone.Model {
	return &systemone.Model{
		Provider: testProvider, BaseURL: baseURL + "/v1", APIKey: "k", ID: "jev-latest",
		Pricing: ai.Pricing{Input: 0.042},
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
	m := newModel("http://localhost")
	want := ai.ModelInfo{
		Provider: testProvider,
		ID:       "jev-latest",
		Type:     ai.ModelTypeClassifier,
		Pricing:  ai.Pricing{Input: 0.042},
	}
	if info := m.Info(); info != want {
		t.Errorf("Info() = %+v, want %+v", info, want)
	}
	m.ImageInput = systemone.ImageInputAssets
	if !m.Info().Images {
		t.Error("Info().Images = false with assets")
	}
}

func TestModel_Classify(t *testing.T) {
	srv, x := serve(t, http.StatusOK, reply(noulAnswerJSON, scoreAnswerJSON, choiceAnswerJSON))
	m := newModel(srv.URL)
	m.Header = http.Header{"Typesafe-Danger-Zone-Long-Context": {"true"}}
	req := ai.ClassifierRequest{
		State:       json.RawMessage(`{ "text": "The deployment succeeded, thank you." }`),
		Questions:   questions,
		Temperature: 1.5,
	}

	res, err := m.Classify(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}

	if x.sent.Load() != 1 {
		t.Errorf("sent %d requests, want 1", x.sent.Load())
	}
	for k, want := range map[string]string{
		"Authorization":                     "Bearer k",
		"Content-Type":                      "application/json",
		"Typesafe-Danger-Zone-Long-Context": "true",
		"Typesafe-Danger-Zone-Images":       "",
	} {
		if got := x.header.Get(k); got != want {
			t.Errorf("header %s = %q, want %q", k, got, want)
		}
	}
	wantBody := asJSON(t, `{
		"model": "jev-latest",
		"state": {"text": "The deployment succeeded, thank you."},
		"questions": {
			"category": {"type": "choice", "instructions": "Classify the message",
			             "criteria": {"success": "Successful", "failure": ""}},
			"satisfaction": {"type": "score", "instructions": "Score satisfaction",
			                 "criteria": ["low", "neutral", "high"]},
			"approved": {"type": "noul", "instructions": "Does the user approve?",
			             "criteria": {"true": "Approval", "false": "No approval"}}
		}
	}`)
	if !reflect.DeepEqual(x.body, wantBody) {
		t.Errorf("body = %v\nwant %v", x.body, wantBody)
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
	if u := res.Usage; u.Input != 164 || u.Output != 2 || !isNear(u.CostUSD, 164*0.042/1e6) {
		t.Errorf("usage = %+v", u)
	}
	if res.Provider != testProvider || res.Model != "jev-1.14.0" {
		t.Errorf("answered by %s/%s, want %s/jev-1.14.0", res.Provider, res.Model, testProvider)
	}
}

func TestModel_Classify_withoutKeyOrState(t *testing.T) {
	srv, x := serve(t, http.StatusOK, reply(noulAnswerJSON))
	m := &systemone.Model{Provider: "llama.cpp", BaseURL: srv.URL + "/v1/", ID: "laya"}

	_, err := m.Classify(t.Context(), ai.ClassifierRequest{
		Questions: map[string]ai.ClassifierQuestion{"approved": questions["approved"]},
	})
	if err != nil {
		t.Fatal(err)
	}

	if got := x.header.Get("Authorization"); got != "" {
		t.Errorf("Authorization = %q, want none", got)
	}
	if got := x.body["state"]; !reflect.DeepEqual(got, map[string]any{}) {
		t.Errorf("state = %v, want {}", got)
	}
}

func TestModel_Classify_scoreProbabilities(t *testing.T) {
	tests := []struct {
		name   string
		answer string
		want   []float64
	}{
		{
			name:   "none reported",
			answer: `"satisfaction":{"type":"score","score":2,"confidence":1}`,
			want:   nil,
		},
		{
			name: "keys that are not levels skipped",
			answer: `"satisfaction":{"type":"score","score":1,"confidence":0.5,` +
				`"probabilities":{"0":0.25,"2":0.75,"3":0.5,"high":1}}`,
			want: []float64{0.25, 0, 0.75},
		},
		{
			name:   "no key is a level",
			answer: `"satisfaction":{"type":"score","score":1,"confidence":0.5,"probabilities":{"x":1}}`,
			want:   nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := serve(t, http.StatusOK, reply(tt.answer))

			res, err := newModel(srv.URL).Classify(t.Context(), ai.ClassifierRequest{
				Questions: map[string]ai.ClassifierQuestion{"satisfaction": questions["satisfaction"]},
			})
			if err != nil {
				t.Fatal(err)
			}

			got := res.Answers["satisfaction"].(ai.ScoreAnswer).Probabilities
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("probabilities = %v, want %v", got, tt.want)
			}
		})
	}
}

var (
	pngImage = ai.Part{Type: ai.PartImage, MediaType: "image/png", Data: []byte("png")}
	urlImage = ai.Part{Type: ai.PartImage, URL: "https://example.com/a.jpg"}
)

func TestModel_Classify_assets(t *testing.T) {
	srv, x := serve(t, http.StatusOK, reply(noulAnswerJSON))
	m := newModel(srv.URL)
	m.ImageInput = systemone.ImageInputAssets
	jpeg := ai.Part{Type: ai.PartImage, MediaType: "image/jpeg", Data: []byte("jpg")}

	_, err := m.Classify(t.Context(), ai.ClassifierRequest{
		State:     json.RawMessage(`{"a":1}`),
		Images:    []ai.Part{pngImage, jpeg},
		Questions: map[string]ai.ClassifierQuestion{"approved": questions["approved"]},
	})
	if err != nil {
		t.Fatal(err)
	}

	if got := x.header.Get("Typesafe-Danger-Zone-Images"); got != "true" {
		t.Errorf("opt-in header = %q, want true", got)
	}
	state, ok := x.body["state"].([]any)
	if !ok || len(state) != 3 || !reflect.DeepEqual(state[2], map[string]any{"a": 1.0}) {
		t.Fatalf("state = %v, want two placeholders and the state", x.body["state"])
	}
	assets, _ := x.body["assets"].(map[string]any)
	for i, want := range []map[string]any{
		{"type": "image", "format": "png", "data_base64": "cG5n"},
		{"type": "image", "format": "jpeg", "data_base64": "anBn"},
	} {
		name, _ := state[i].(string)
		if !reflect.DeepEqual(assets[name], want) {
			t.Errorf("asset %q = %v, want %v", name, assets[name], want)
		}
	}
	if len(assets) != 2 || state[0] == state[1] {
		t.Errorf("assets = %v, want one per placeholder", assets)
	}
}

func TestModel_Classify_stateImageURLs(t *testing.T) {
	srv, x := serve(t, http.StatusOK, reply(noulAnswerJSON))
	m := newModel(srv.URL)
	m.ImageInput = systemone.ImageInputStateURLs

	_, err := m.Classify(t.Context(), ai.ClassifierRequest{
		State:     json.RawMessage(`{"a":1}`),
		Images:    []ai.Part{pngImage, urlImage},
		Questions: map[string]ai.ClassifierQuestion{"approved": questions["approved"]},
	})
	if err != nil {
		t.Fatal(err)
	}

	if got := x.header.Get("Typesafe-Danger-Zone-Images"); got != "" {
		t.Errorf("opt-in header = %q, want none", got)
	}
	wantState := asJSON(t, `[
		{"type": "image_url", "image_url": {"url": "data:image/png;base64,cG5n"}},
		{"type": "image_url", "image_url": {"url": "https://example.com/a.jpg"}},
		{"a": 1}
	]`)
	if !reflect.DeepEqual(x.body["state"], wantState) {
		t.Errorf("state = %v\nwant %v", x.body["state"], wantState)
	}
	if _, ok := x.body["assets"]; ok {
		t.Errorf("assets = %v, want none", x.body["assets"])
	}
}

func TestModel_Classify_rejectsBeforeSending(t *testing.T) {
	gif := ai.Part{Type: ai.PartImage, MediaType: "image/gif", Data: []byte("gif")}
	tests := []struct {
		name       string
		imageInput systemone.ImageInput
		req        ai.ClassifierRequest
		wantError  string
	}{
		{
			name:      "invalid request",
			req:       ai.ClassifierRequest{},
			wantError: "no classifier questions",
		},
		{
			name:      "images to a text-only model",
			req:       ai.ClassifierRequest{Images: []ai.Part{pngImage}, Questions: questions},
			wantError: "takes no images",
		},
		{
			name:       "url asset",
			imageInput: systemone.ImageInputAssets,
			req:        ai.ClassifierRequest{Images: []ai.Part{urlImage}, Questions: questions},
			wantError:  "inline images only",
		},
		{
			name:       "gif asset",
			imageInput: systemone.ImageInputAssets,
			req:        ai.ClassifierRequest{Images: []ai.Part{gif}, Questions: questions},
			wantError:  "png and jpeg only",
		},
		{
			name:       "text part as an image",
			imageInput: systemone.ImageInputStateURLs,
			req:        ai.ClassifierRequest{Images: []ai.Part{{Type: ai.PartText, Text: "x"}}, Questions: questions},
			wantError:  "is a text part",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, x := serve(t, http.StatusOK, reply(noulAnswerJSON))
			m := newModel(srv.URL)
			m.ImageInput = tt.imageInput

			_, err := m.Classify(t.Context(), tt.req)

			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Errorf("err = %v, want one about %q", err, tt.wantError)
			}
			if x.sent.Load() != 0 {
				t.Errorf("sent %d requests, want none", x.sent.Load())
			}
		})
	}
}

func TestModel_Classify_unusableAnswers(t *testing.T) {
	tests := []struct {
		name      string
		reply     string
		wantError string
	}{
		{
			name:      "answer missing",
			reply:     reply(noulAnswerJSON, scoreAnswerJSON),
			wantError: `no answer to question "category"`,
		},
		{
			name:      "wrong type",
			reply:     reply(noulAnswerJSON, scoreAnswerJSON, `"category":{"type":"noul","noul":0.5}`),
			wantError: `got a "noul" answer, want a choice`,
		},
		{
			name: "choice not a label",
			reply: reply(noulAnswerJSON, scoreAnswerJSON,
				`"category":{"type":"choice","choice":"maybe","probabilities":{},"confidence":1}`),
			wantError: `choice "maybe" is not a label`,
		},
		{
			name: "choice without confidence",
			reply: reply(noulAnswerJSON, scoreAnswerJSON,
				`"category":{"type":"choice","choice":"success","probabilities":{"success":1}}`),
			wantError: "no choice, confidence or probabilities",
		},
		{
			name:      "score without score",
			reply:     reply(noulAnswerJSON, choiceAnswerJSON, `"satisfaction":{"type":"score","confidence":1}`),
			wantError: "no score or confidence",
		},
		{
			name:      "noul without probability",
			reply:     reply(choiceAnswerJSON, scoreAnswerJSON, `"approved":{"type":"noul"}`),
			wantError: "no probability",
		},
		{
			name:      "answers not an object",
			reply:     `{"model":"jev-1.14.0","answers":[],"usage":` + usageJSON + `}`,
			wantError: "read the answers",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := serve(t, http.StatusOK, tt.reply)

			res, err := newModel(srv.URL).Classify(t.Context(), ai.ClassifierRequest{Questions: questions})

			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("err = %v, want one about %q", err, tt.wantError)
			}
			if errors.Is(err, ai.ErrTransient) {
				t.Errorf("err = %v, want it not transient", err)
			}
			// The request was billed: the usage goes with the error.
			if res.Usage.Input != 164 || res.Provider != testProvider || res.Model != "jev-1.14.0" || res.Answers != nil {
				t.Errorf("result = %+v, want the billed usage only", res)
			}
		})
	}
}

func TestModel_Classify_errorReplies(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		body        string
		wantError   string
		isTransient bool
	}{
		{
			name:      "typesafe detail",
			status:    http.StatusBadRequest,
			body:      `{"detail":"criteria: at most 10 levels"}`,
			wantError: "HTTP 400 Bad Request: criteria: at most 10 levels",
		},
		{
			name:      "validation detail",
			status:    http.StatusUnprocessableEntity,
			body:      `{"detail":[{"loc":["body","state"],"msg":"Field required"}]}`,
			wantError: `[{"loc":["body","state"],"msg":"Field required"}]`,
		},
		{
			name:      "openrouter error",
			status:    http.StatusUnauthorized,
			body:      `{"error":{"message":"No auth credentials found","code":401}}`,
			wantError: "HTTP 401 Unauthorized: No auth credentials found",
		},
		{
			name:        "rate limited",
			status:      http.StatusTooManyRequests,
			body:        `{"detail":"slow down"}`,
			wantError:   "HTTP 429",
			isTransient: true,
		},
		{
			name:        "gateway page",
			status:      http.StatusBadGateway,
			body:        "<html>bad gateway</html>",
			wantError:   "<html>bad gateway</html>",
			isTransient: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, x := serve(t, tt.status, tt.body)

			res, err := newModel(srv.URL).Classify(t.Context(), ai.ClassifierRequest{Questions: questions})

			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("err = %v, want one containing %q", err, tt.wantError)
			}
			if got := errors.Is(err, ai.ErrTransient); got != tt.isTransient {
				t.Errorf("transient = %v, want %v (err %v)", got, tt.isTransient, err)
			}
			if res.Usage != (ai.Usage{}) {
				t.Errorf("usage = %+v, want none", res.Usage)
			}
			if x.sent.Load() != 1 {
				t.Errorf("sent %d requests, want 1", x.sent.Load())
			}
		})
	}
}

// An error reply is an ai.APIError, with the wait the server asked for.
func TestModel_Classify_apiError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "4")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"detail":"slow down"}`)
	}))
	defer srv.Close()

	_, err := newModel(srv.URL).Classify(t.Context(), ai.ClassifierRequest{Questions: questions})

	apiErr, ok := errors.AsType[*ai.APIError](err)
	if !ok || !errors.Is(err, ai.ErrTransient) {
		t.Fatalf("err = %v, want a transient ai.APIError", err)
	}
	want := ai.APIError{
		Provider:   testProvider,
		Status:     http.StatusTooManyRequests,
		Message:    "slow down",
		RetryAfter: 4 * time.Second,
	}
	got := *apiErr
	got.Err = nil
	if apiErr.Err == nil || got != want {
		t.Errorf("APIError = %+v, want %+v and the reply's error", *apiErr, want)
	}
}

func TestModel_Classify_malformedReply(t *testing.T) {
	srv, _ := serve(t, http.StatusOK, `not json`)

	_, err := newModel(srv.URL).Classify(t.Context(), ai.ClassifierRequest{Questions: questions})

	if err == nil || !strings.Contains(err.Error(), "read the reply") || errors.Is(err, ai.ErrTransient) {
		t.Errorf("err = %v, want a permanent error reading the reply", err)
	}
}

func TestModel_Classify_droppedConnection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	t.Cleanup(srv.Close)

	_, err := newModel(srv.URL).Classify(t.Context(), ai.ClassifierRequest{Questions: questions})

	if !errors.Is(err, ai.ErrTransient) {
		t.Errorf("err = %v, want it transient", err)
	}
}

func TestModel_Classify_canceled(t *testing.T) {
	srv, _ := serve(t, http.StatusOK, reply(noulAnswerJSON))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := newModel(srv.URL).Classify(ctx, ai.ClassifierRequest{Questions: questions})

	if !errors.Is(err, context.Canceled) || errors.Is(err, ai.ErrTransient) {
		t.Errorf("err = %v, want the cancellation, not transient", err)
	}
}
