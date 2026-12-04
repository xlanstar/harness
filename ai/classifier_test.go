package ai_test

import (
	"encoding/json"
	"math"
	"reflect"
	"testing"

	"github.com/xlanstar/harness/ai"
)

func TestClassifierRequest_Validate(t *testing.T) {
	choice := ai.ChoiceQuestion{Instructions: "mood?", Criteria: map[string]string{"happy": "glad", "sad": "unhappy"}}
	tests := []struct {
		name    string
		req     ai.ClassifierRequest
		isValid bool
	}{
		{
			name:    "all question types",
			isValid: true,
			req: ai.ClassifierRequest{
				State: json.RawMessage(`{"message":"hi"}`),
				Questions: map[string]ai.ClassifierQuestion{
					"mood":    choice,
					"urgency": ai.ScoreQuestion{Instructions: "how urgent?", Levels: []string{"low", "high"}},
					"spam":    ai.BoolQuestion{Instructions: "spam?", True: "spam", False: "not spam"},
				},
			},
		},
		{
			name:    "empty state",
			isValid: true,
			req:     ai.ClassifierRequest{Questions: map[string]ai.ClassifierQuestion{"mood": choice}},
		},
		{
			name: "state is not json",
			req:  ai.ClassifierRequest{State: json.RawMessage(`{`), Questions: map[string]ai.ClassifierQuestion{"mood": choice}},
		},
		{
			name: "no questions",
			req:  ai.ClassifierRequest{State: json.RawMessage(`{}`)},
		},
		{
			name: "choice with one label",
			req: ai.ClassifierRequest{Questions: map[string]ai.ClassifierQuestion{
				"q": ai.ChoiceQuestion{Instructions: "?", Criteria: map[string]string{"only": "one"}},
			}},
		},
		{
			name: "score with one level",
			req: ai.ClassifierRequest{Questions: map[string]ai.ClassifierQuestion{
				"q": ai.ScoreQuestion{Instructions: "?", Levels: []string{"one"}},
			}},
		},
		{
			name: "bool without false criterion",
			req: ai.ClassifierRequest{Questions: map[string]ai.ClassifierQuestion{
				"q": ai.BoolQuestion{Instructions: "?", True: "yes"},
			}},
		},
		{
			name: "no instructions",
			req: ai.ClassifierRequest{Questions: map[string]ai.ClassifierQuestion{
				"q": ai.ChoiceQuestion{Criteria: choice.Criteria},
			}},
		},
		{
			name:    "temperature",
			isValid: true,
			req:     ai.ClassifierRequest{Questions: map[string]ai.ClassifierQuestion{"mood": choice}, Temperature: 1.5},
		},
		{
			name: "negative temperature",
			req:  ai.ClassifierRequest{Questions: map[string]ai.ClassifierQuestion{"mood": choice}, Temperature: -1},
		},
		{
			name: "nil question",
			req:  ai.ClassifierRequest{Questions: map[string]ai.ClassifierQuestion{"q": nil}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.req.Validate()
			if isValid := err == nil; isValid != tt.isValid {
				t.Fatalf("Validate() = %v, want valid %v", err, tt.isValid)
			}
		})
	}
}

func TestClassifierRequest_json(t *testing.T) {
	req := ai.ClassifierRequest{
		Model:  "luna",
		State:  json.RawMessage(`{"message":"hi"}`),
		Images: []ai.Part{{Type: ai.PartImage, MediaType: "image/png", Data: []byte("png")}},
		Questions: map[string]ai.ClassifierQuestion{
			"mood":    ai.ChoiceQuestion{Instructions: "mood?", Criteria: map[string]string{"happy": "glad", "sad": "unhappy"}},
			"urgency": ai.ScoreQuestion{Instructions: "how urgent?", Levels: []string{"low", "high"}},
			"spam":    ai.BoolQuestion{Instructions: "spam?", True: "spam", False: "not spam"},
		},
		Temperature: 2,
	}
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Questions map[string]struct {
			Type string `json:"type"`
		} `json:"questions"`
	}
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Questions["mood"].Type != "choice" ||
		wire.Questions["urgency"].Type != "score" ||
		wire.Questions["spam"].Type != "bool" {
		t.Errorf("question types on the wire = %s", b)
	}

	var got ai.ClassifierRequest
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(got, req) {
		t.Errorf("round trip:\ngot  %+v\nwant %+v", got, req)
	}
}

func TestClassifierResult_json(t *testing.T) {
	res := ai.ClassifierResult{
		Answers: map[string]ai.ClassifierAnswer{
			"mood": ai.ChoiceAnswer{
				Label:         "happy",
				Probabilities: map[string]float64{"happy": 0.75, "sad": 0.25},
				Confidence:    0.5,
			},
			"urgency": ai.ScoreAnswer{Score: 0.5, Probabilities: []float64{0.5, 0.5}},
			"spam":    ai.BoolAnswer{Probability: 0.125},
		},
		Usage:    ai.Usage{Input: 10, Output: 1, CostUSD: 0.5},
		Provider: "openai",
		Model:    "luna",
	}
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}

	var got ai.ClassifierResult
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(got, res) {
		t.Errorf("round trip:\ngot  %+v\nwant %+v", got, res)
	}
}

func TestClassifierResult_json_unknownType(t *testing.T) {
	var got ai.ClassifierResult
	err := json.Unmarshal([]byte(`{"answers":{"q":{"type":"vote"}}}`), &got)
	if err == nil {
		t.Fatal("no error for an unknown answer type")
	}
}

func TestPeakConfidence(t *testing.T) {
	tests := []struct {
		name          string
		probabilities []float64
		expected      float64
	}{
		{name: "uniform", probabilities: []float64{0.25, 0.25, 0.25, 0.25}, expected: 0},
		{name: "certain", probabilities: []float64{0, 1, 0}, expected: 1},
		{name: "between", probabilities: []float64{0.75, 0.25}, expected: 0.5},
		{name: "one option", probabilities: []float64{1}, expected: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := ai.PeakConfidence(tt.probabilities); math.Abs(got-tt.expected) > 1e-12 {
				t.Errorf("PeakConfidence(%v) = %v, want %v", tt.probabilities, got, tt.expected)
			}
		})
	}
}
