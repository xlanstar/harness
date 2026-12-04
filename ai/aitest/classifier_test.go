package aitest_test

import (
	"context"
	"errors"
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/aitest"
)

var classifierReq = ai.ClassifierRequest{Questions: map[string]ai.ClassifierQuestion{
	"spam": ai.BoolQuestion{Instructions: "spam?", True: "spam", False: "not spam"},
}}

func TestClassifierModel_Classify(t *testing.T) {
	m := aitest.ScriptClassifier(
		aitest.ClassifierReply(map[string]ai.ClassifierAnswer{"spam": ai.BoolAnswer{Probability: 0.9}}),
		aitest.ClassifierReply(map[string]ai.ClassifierAnswer{"spam": ai.BoolAnswer{Probability: 0.1}}),
	)
	m.Usage = ai.Usage{Input: 5}

	first, err := m.Classify(t.Context(), classifierReq)
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.Classify(t.Context(), classifierReq)
	if err != nil {
		t.Fatal(err)
	}

	// Calls get the responses in order.
	if a, ok := first.Answers["spam"].(ai.BoolAnswer); !ok || a.Probability != 0.9 {
		t.Errorf("first answers = %+v", first.Answers)
	}
	if a, ok := second.Answers["spam"].(ai.BoolAnswer); !ok || a.Probability != 0.1 {
		t.Errorf("second answers = %+v", second.Answers)
	}
	if first.Provider != "fake" || first.Model != "fake-classifier-1" || first.Usage.Input != 5 {
		t.Errorf("result = %+v", first)
	}
	if info := m.Info(); info.Type != ai.ModelTypeClassifier {
		t.Errorf("Info().Type = %q", info.Type)
	}
	if got := m.Requests(); len(got) != 2 || len(got[1].Questions) != 1 {
		t.Errorf("requests = %+v", got)
	}
}

func TestClassifierModel_Classify_billedFailure(t *testing.T) {
	refused := errors.New("refused")
	billed := ai.ClassifierResult{Usage: ai.Usage{Input: 7}, Provider: "p", Model: "m"}
	m := aitest.ScriptClassifier(func(ai.ClassifierRequest) (ai.ClassifierResult, error) { return billed, refused })

	got, err := m.Classify(t.Context(), classifierReq)

	if !errors.Is(err, refused) || got.Usage.Input != 7 || got.Provider != "p" {
		t.Errorf("result, err = %+v, %v; want the billed result with the error", got, err)
	}
}

func TestClassifierModel_Classify_errors(t *testing.T) {
	boom := errors.New("boom")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name string
		m    *aitest.ClassifierModel
		ctx  context.Context
		req  ai.ClassifierRequest
		want error // nil: any error
	}{
		{name: "scripted failure", m: aitest.ScriptClassifier(aitest.ClassifierFail(boom)), req: classifierReq, want: boom},
		{name: "no script left", m: aitest.ScriptClassifier(), req: classifierReq},
		{name: "invalid request", m: aitest.ScriptClassifier(aitest.ClassifierFail(boom)), req: ai.ClassifierRequest{}},
		{
			name: "cancelled",
			m:    aitest.ScriptClassifier(aitest.ClassifierFail(boom)),
			ctx:  cancelled,
			req:  classifierReq,
			want: context.Canceled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := tt.ctx
			if ctx == nil {
				ctx = t.Context()
			}
			_, err := tt.m.Classify(ctx, tt.req)
			if err == nil || errors.Is(err, boom) != errors.Is(tt.want, boom) || tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("err = %v, want %v", err, tt.want)
			}
			if got := len(tt.m.Requests()); got != 1 {
				t.Errorf("%d requests recorded, want 1", got)
			}
		})
	}
}
