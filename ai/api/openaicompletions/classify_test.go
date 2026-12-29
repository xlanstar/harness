package openaicompletions

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/xlanstar/harness/ai"
)

// completion is a non-streamed reply whose first token has the given
// probabilities, the most probable one sampled.
func completion(probs map[string]float64) string {
	type alt struct {
		Token   string  `json:"token"`
		Logprob float64 `json:"logprob"`
	}
	var (
		top     []alt
		sampled alt
	)
	for token, p := range probs {
		a := alt{Token: token, Logprob: math.Log(p)}
		top = append(top, a)
		if sampled.Token == "" || a.Logprob > sampled.Logprob {
			sampled = a
		}
	}
	first := map[string]any{"token": sampled.Token, "logprob": sampled.Logprob, "top_logprobs": top}
	reply := map[string]any{
		"model": "gpt-x-2025",
		"choices": []any{map[string]any{
			"index": 0, "finish_reason": "length",
			"message":  map[string]any{"role": "assistant", "content": sampled.Token},
			"logprobs": map[string]any{"content": []any{first}},
		}},
		"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 1},
	}
	b, _ := json.Marshal(reply)
	return string(b)
}

// classifierServer answers each request with the reply of the first key
// found in its body, and records the bodies in order.
func classifierServer(t *testing.T, replies map[string]string) (*httptest.Server, func() []string) {
	t.Helper()
	var (
		mu     sync.Mutex
		bodies []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		for key, reply := range replies {
			if strings.Contains(string(b), key) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, reply)
				return
			}
		}
		http.Error(w, "unexpected request", http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return bodies
	}
}

func isNear(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// The final question of each type ends with its own instruction.
const (
	choiceInstruction = "Answer with one letter."
	scoreInstruction  = "Answer with one level number."
	boolInstruction   = "Answer Yes or No."
)

// sentBody is the part of a request body the tests inspect.
type sentBody struct {
	Logprobs            bool            `json:"logprobs"`
	TopLogprobs         int             `json:"top_logprobs"`
	MaxCompletionTokens int             `json:"max_completion_tokens"`
	Stream              *bool           `json:"stream"`
	StreamOptions       json.RawMessage `json:"stream_options"`
	Messages            []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
}

func decodeBody(t *testing.T, body string) sentBody {
	t.Helper()
	var b sentBody
	if err := json.Unmarshal([]byte(body), &b); err != nil {
		t.Fatal(err)
	}
	return b
}

func feedbackRequest() ai.ClassifierRequest {
	return ai.ClassifierRequest{
		State: json.RawMessage(`{"message":"love it"}`),
		Questions: map[string]ai.ClassifierQuestion{
			"mood": ai.ChoiceQuestion{Instructions: "mood?", Criteria: map[string]string{
				"positive": "happy", "negative": "unhappy", "neutral": "neither",
			}},
			"urgency": ai.ScoreQuestion{Instructions: "urgency?", Levels: []string{"none", "this week", "today"}},
			"spam":    ai.BoolQuestion{Instructions: "spam?", True: "spam", False: "not spam"},
		},
	}
}

func TestClassifier_Info(t *testing.T) {
	c := &Classifier{Model: &Model{Provider: testProvider, ID: "gpt-x", Reasoning: true, MaxOutput: 100}}
	info := c.Info()
	if info.Type != ai.ModelTypeClassifier || info.Tools || info.Thinking || info.MaxOutput != 0 || !info.Images {
		t.Fatalf("Info() = %+v", info)
	}
}

func TestClassifier_Classify(t *testing.T) {
	srv, bodies := classifierServer(t, map[string]string{
		// Labels in key order: A negative, B neutral, C positive. " C"
		// counts for C; "Hmm" is no label.
		choiceInstruction: completion(map[string]float64{
			"C": 0.6, " C": 0.1, //nolint:gocritic // " C" is a token of its own
			"A": 0.2, "B": 0.05, "Hmm": 0.05,
		}),
		scoreInstruction: completion(map[string]float64{"0": 0.25, "1": 0.5, "2": 0.25}),
		boolInstruction:  completion(map[string]float64{"Yes": 0.8, "No": 0.2}),
	})
	m := &Model{
		Provider: testProvider,
		APIKey:   "k",
		BaseURL:  srv.URL,
		ID:       "gpt-x",
		Pricing:  ai.Pricing{Input: 1, Output: 2},
	}

	res, err := (&Classifier{Model: m}).Classify(t.Context(), feedbackRequest())
	if err != nil {
		t.Fatal(err)
	}

	mood, ok := res.Answers["mood"].(ai.ChoiceAnswer)
	wantConfidence := (3*0.7/0.95 - 1) / 2
	if !ok || mood.Label != "positive" || !isNear(mood.Probabilities["positive"], 0.7/0.95) ||
		!isNear(mood.Probabilities["negative"], 0.2/0.95) || !isNear(mood.Confidence, wantConfidence) {
		t.Errorf("mood = %+v", res.Answers["mood"])
	}
	urgency, ok := res.Answers["urgency"].(ai.ScoreAnswer)
	if !ok || !isNear(urgency.Score, 1) || !isNear(urgency.Confidence, 0.25) {
		t.Errorf("urgency = %+v", res.Answers["urgency"])
	}
	if spam, ok := res.Answers["spam"].(ai.BoolAnswer); !ok || !isNear(spam.Probability, 0.8) {
		t.Errorf("spam = %+v", res.Answers["spam"])
	}
	if res.Usage.Input != 300 || res.Usage.Output != 3 || !isNear(res.Usage.CostUSD, (300*1+3*2)/1e6) {
		t.Errorf("usage = %+v", res.Usage)
	}
	if res.Provider != testProvider || res.Model != "gpt-x-2025" {
		t.Errorf("provider, model = %q, %q", res.Provider, res.Model)
	}

	sent := bodies()
	if len(sent) != 3 {
		t.Fatalf("sent %d requests, want one per question", len(sent))
	}
	// Questions go one after another, in ID order: mood, spam, urgency.
	order := []string{choiceInstruction, boolInstruction, scoreInstruction}
	for i, body := range sent {
		if !strings.Contains(body, order[i]) {
			t.Errorf("request %d is not the %q question", i, order[i])
		}
	}
	b := decodeBody(t, sent[1])
	isLogprobRequest := b.Logprobs && b.TopLogprobs == topLogprobs && b.MaxCompletionTokens == 1
	if !isLogprobRequest || b.Stream != nil || b.StreamOptions != nil {
		t.Errorf("request = %s", sent[1])
	}
	var system, user string
	_ = json.Unmarshal(b.Messages[0].Content, &system)
	_ = json.Unmarshal(b.Messages[1].Content, &user)
	state := "State:\n{\n \"message\": \"love it\"\n}"
	wantUser := state + "\n\n" +
		"Task: answer each of the following questions about the state.\n\n" +
		"Question: mood?\n\nOptions:\n- negative: unhappy\n- neutral: neither\n- positive: happy\n\n" +
		"Question: spam?\n\nYes means: spam\nNo means: not spam\n\n" +
		"Question: urgency?\n\nLevels:\n0. none\n1. this week\n2. today\n\n" +
		state + "\n\n" +
		"Question: spam?\n\nYes means: spam\nNo means: not spam\n\nAnswer Yes or No."
	if b.Messages[0].Role != "system" || system != classifierPrompt || user != wantUser {
		t.Errorf("messages:\nsystem %q\nuser   %q\nwant   %q", system, user, wantUser)
	}
}

func TestClassifier_Classify_labels(t *testing.T) {
	srv, bodies := classifierServer(t, map[string]string{choiceInstruction: completion(map[string]float64{"B": 1})})
	m := &Model{Provider: testProvider, BaseURL: srv.URL, ID: "gpt-x"}
	req := ai.ClassifierRequest{Questions: map[string]ai.ClassifierQuestion{
		"q": ai.ChoiceQuestion{Instructions: "pick", Criteria: map[string]string{"b": "second", "a": "first"}},
	}}

	res, err := (&Classifier{Model: m}).Classify(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}

	if a := res.Answers["q"].(ai.ChoiceAnswer); a.Label != "b" {
		t.Errorf("label = %q, want b (option B)", a.Label)
	}
	var user string
	_ = json.Unmarshal(decodeBody(t, bodies()[0]).Messages[1].Content, &user)
	if !strings.HasPrefix(user, "State:\n{}\n\nTask: answer the following question") ||
		!strings.HasSuffix(user, "A. a: first\nB. b: second\n\nAnswer with one letter.") {
		t.Errorf("user = %q", user)
	}
}

func TestClassifier_Classify_images(t *testing.T) {
	srv, bodies := classifierServer(t, map[string]string{boolInstruction: completion(map[string]float64{"No": 1})})
	m := &Model{Provider: testProvider, BaseURL: srv.URL, ID: "gpt-x"}
	req := ai.ClassifierRequest{
		State:  json.RawMessage(`{"task":"settings page"}`),
		Images: []ai.Part{{Type: ai.PartImage, MediaType: "image/png", Data: []byte("png")}},
		Questions: map[string]ai.ClassifierQuestion{
			"broken": ai.BoolQuestion{Instructions: "broken?", True: "yes", False: "no"},
		},
	}

	if _, err := (&Classifier{Model: m}).Classify(t.Context(), req); err != nil {
		t.Fatal(err)
	}

	var parts []struct {
		Text     string `json:"text"`
		ImageURL struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	if err := json.Unmarshal(decodeBody(t, bodies()[0]).Messages[1].Content, &parts); err != nil {
		t.Fatal(err)
	}
	isImageAfterState := len(parts) == 3 && parts[0].Text == "State:\n{\n \"task\": \"settings page\"\n}" &&
		parts[1].ImageURL.URL == "data:image/png;base64,cG5n"
	if !isImageAfterState || !strings.HasSuffix(parts[2].Text, boolInstruction) {
		t.Errorf("content = %+v", parts)
	}
}

func TestClassifier_Classify_probabilities(t *testing.T) {
	choice := map[string]ai.ClassifierQuestion{
		"q": ai.ChoiceQuestion{Instructions: "?", Criteria: map[string]string{"a": "", "b": "", "c": ""}},
	}
	yesNo := map[string]ai.ClassifierQuestion{"q": ai.BoolQuestion{Instructions: "?", True: "t", False: "f"}}
	tests := []struct {
		name        string
		questions   map[string]ai.ClassifierQuestion
		temperature float64
		reply       map[string]float64
		check       func(ai.ClassifierAnswer) bool
	}{
		{
			name:      "labels outside the top tokens count as zero",
			questions: choice,
			reply:     map[string]float64{"A": 0.9, "Hmm": 0.1},
			check: func(a ai.ClassifierAnswer) bool {
				c := a.(ai.ChoiceAnswer)
				return c.Label == "a" && isNear(c.Probabilities["a"], 1) && c.Probabilities["c"] == 0 && isNear(c.Confidence, 1)
			},
		},
		{
			name:        "temperature above 1 softens",
			questions:   yesNo,
			temperature: 2,
			reply:       map[string]float64{"Yes": 0.8, "No": 0.2},
			check:       func(a ai.ClassifierAnswer) bool { return isNear(a.(ai.BoolAnswer).Probability, 2.0/3) },
		},
		{
			name:      "ties keep the first label",
			questions: choice,
			reply:     map[string]float64{"B": 0.5, "C": 0.5},
			check:     func(a ai.ClassifierAnswer) bool { return a.(ai.ChoiceAnswer).Label == "b" },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv, _ := classifierServer(t, map[string]string{"Answer": completion(tt.reply)})
			m := &Model{Provider: testProvider, BaseURL: srv.URL, ID: "gpt-x"}

			req := ai.ClassifierRequest{Questions: tt.questions, Temperature: tt.temperature}

			res, err := (&Classifier{Model: m}).Classify(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}

			if !tt.check(res.Answers["q"]) {
				t.Errorf("answer = %+v", res.Answers["q"])
			}
		})
	}
}

func TestClassifier_Classify_errors(t *testing.T) {
	question := map[string]ai.ClassifierQuestion{
		"q": ai.BoolQuestion{Instructions: "spam?", True: "spam", False: "not spam"},
	}
	manyCriteria := map[string]string{}
	for i := range len(choiceLabels) + 1 {
		manyCriteria["option"+strconv.Itoa(i)] = ""
	}
	manyLevels := make([]string, len(scoreLabels)+1)
	for i := range manyLevels {
		manyLevels[i] = strconv.Itoa(i)
	}
	tests := []struct {
		name       string
		reply      string
		isTextOnly bool
		req        ai.ClassifierRequest
		wantSent   int
		wantError  string
	}{
		{
			name:      "no answer label",
			reply:     completion(map[string]float64{"Sorry": 0.9, "I": 0.1}),
			req:       ai.ClassifierRequest{Questions: question},
			wantSent:  1,
			wantError: "no probability to any answer label",
		},
		{
			name: "no logprobs",
			reply: `{"model":"o9","choices":[{"index":0,"finish_reason":"length",` +
				`"message":{"role":"assistant","content":"A"}}]}`,
			req:       ai.ClassifierRequest{Questions: question},
			wantSent:  1,
			wantError: "no logprobs",
		},
		{
			name:       "images to a text-only model",
			isTextOnly: true,
			req: ai.ClassifierRequest{
				Images:    []ai.Part{{Type: ai.PartImage, URL: "https://x/a.png"}},
				Questions: question,
			},
			wantError: "does not take images",
		},
		{
			name: "too many choice options",
			req: ai.ClassifierRequest{Questions: map[string]ai.ClassifierQuestion{
				"q": ai.ChoiceQuestion{Instructions: "?", Criteria: manyCriteria},
			}},
			wantError: "at most 62 options",
		},
		{
			name: "too many score levels",
			req: ai.ClassifierRequest{Questions: map[string]ai.ClassifierQuestion{
				"q": ai.ScoreQuestion{Instructions: "?", Levels: manyLevels},
			}},
			wantError: "at most 10 levels",
		},
		{
			name:      "invalid request",
			req:       ai.ClassifierRequest{},
			wantError: "no classifier questions",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var sent atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				sent.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tt.reply)
			}))
			defer srv.Close()
			m := &Model{Provider: testProvider, BaseURL: srv.URL, ID: "gpt-x", TextOnly: tt.isTextOnly}

			_, err := (&Classifier{Model: m}).Classify(t.Context(), tt.req)

			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Errorf("err = %v, want it to contain %q", err, tt.wantError)
			}
			if int(sent.Load()) != tt.wantSent {
				t.Errorf("sent %d requests, want %d", sent.Load(), tt.wantSent)
			}
		})
	}
}

func TestClassifier_Classify_failureKeepsBilledUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), boolInstruction) {
			http.Error(w, `{"error":{"message":"bad request"}}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, completion(map[string]float64{"A": 1}))
	}))
	defer srv.Close()
	m := &Model{Provider: testProvider, BaseURL: srv.URL, ID: "gpt-x"}
	req := feedbackRequest() // mood is asked before spam, which fails

	res, err := (&Classifier{Model: m}).Classify(t.Context(), req)

	if err == nil || res.Usage.Input != 100 || res.Answers != nil {
		t.Fatalf("result, err = %+v, %v; want the first question's usage and no answers", res, err)
	}
}

func TestClassifier_Classify_transient(t *testing.T) {
	var sent atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sent.Add(1)
		http.Error(w, `{"error":{"message":"overloaded"}}`, http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	m := &Model{Provider: testProvider, BaseURL: srv.URL, ID: "gpt-x"}
	req := ai.ClassifierRequest{Questions: map[string]ai.ClassifierQuestion{
		"q": ai.BoolQuestion{Instructions: "spam?", True: "spam", False: "not spam"},
	}}

	_, err := (&Classifier{Model: m}).Classify(t.Context(), req)

	if !errors.Is(err, ai.ErrTransient) || sent.Load() != 1 {
		t.Fatalf("err = %v after %d requests, want ai.ErrTransient after 1", err, sent.Load())
	}
}
