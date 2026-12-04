// Package openaidecisions implements OpenAI's Decisions API, which serves
// classifier models such as gpt-6-luna, as an ai.ClassifierModel on the
// official SDK.
//
// It is the wire format only: the provider, endpoint and key are inputs
// (filled in by package openai), and nothing is read from the environment.
// Only API keys work: the API rejects ChatGPT sign-in tokens.
package openaidecisions

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"

	sdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/param"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/internal/openaiwire"
)

// maxImages is the most image parts the API takes in one request.
const maxImages = 128

var _ ai.ClassifierModel = (*Model)(nil)

// Model is a classifier model served by the Decisions API.
type Model struct {
	// Provider is the reported provider name (required).
	Provider string
	// BaseURL is the API's base URL (required), e.g.
	// "https://api.openai.com/v1".
	BaseURL string
	// APIKey is sent as a bearer token; empty sends none.
	APIKey string
	ID     string // e.g. "gpt-6-luna"
	// Pricing prices the input, cache and output tokens the API reports.
	Pricing    ai.Pricing
	HTTPClient *http.Client
	// MaxRetries is how many times the SDK retries a failed request
	// (connection errors, 408, 409, 429, 5xx except 504); nil keeps the
	// SDK's default of 2.
	MaxRetries *int
	// Options are extra SDK request options, applied after the fields
	// above.
	Options []option.RequestOption
}

// Info implements ai.ClassifierModel.
func (m *Model) Info() ai.ModelInfo {
	return ai.ModelInfo{
		Provider: m.Provider,
		ID:       m.ID,
		Type:     ai.ModelTypeClassifier,
		Images:   true,
		Pricing:  m.Pricing,
	}
}

// Classify implements ai.ClassifierModel with one request for all the
// questions. req.Temperature is ignored: the API reports the probabilities
// itself and takes no temperature.
func (m *Model) Classify(ctx context.Context, req ai.ClassifierRequest) (ai.ClassifierResult, error) {
	if err := req.Validate(); err != nil {
		return ai.ClassifierResult{}, err
	}
	ids := slices.Sorted(maps.Keys(req.Questions))
	params, err := m.params(req, ids)
	if err != nil {
		return ai.ClassifierResult{}, err
	}
	svc, err := m.service()
	if err != nil {
		return ai.ClassifierResult{}, err
	}
	res, err := svc.New(ctx, params)
	if err != nil {
		return ai.ClassifierResult{}, m.wrapError(err)
	}
	if res == nil { // a body of null
		return ai.ClassifierResult{}, fmt.Errorf("%s: empty reply", m.Provider)
	}
	// The request was billed even when its answers are unusable, so the
	// usage goes with the error.
	out := ai.ClassifierResult{Usage: m.usage(res.Usage), Provider: m.Provider, Model: cmp.Or(res.Model, m.ID)}
	answers, err := m.answers(req.Questions, ids, res.Answers)
	if err != nil {
		return out, err
	}
	out.Answers = answers
	return out, nil
}

func (m *Model) service() (sdk.DecisionService, error) {
	opts, err := openaiwire.Conn{
		API: "openai-decisions", Provider: m.Provider, APIKey: m.APIKey, BaseURL: m.BaseURL, HTTPClient: m.HTTPClient,
		MaxRetries: m.MaxRetries,
		Options:    append([]option.RequestOption{option.WithMiddleware(noGatewayTimeoutRetry)}, m.Options...),
	}.RequestOptions()
	if err != nil {
		return sdk.DecisionService{}, err
	}
	return sdk.NewDecisionService(opts...), nil
}

// noGatewayTimeoutRetry stops the SDK from retrying a 504: the gateway in
// front of the API cuts requests at its time limit, which very large
// inputs (above roughly 600k tokens) hit again on every try.
func noGatewayTimeoutRetry(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	res, err := next(req)
	if res != nil && res.StatusCode == http.StatusGatewayTimeout {
		res.Header.Set("X-Should-Retry", "false")
	}
	return res, err
}

// wrapError explains a 504 instead of returning the gateway's HTML page,
// and leaves it unmarked as transient so that retry policies do not repeat
// it either.
func (m *Model) wrapError(err error) error {
	if apiErr, ok := errors.AsType[*sdk.Error](err); ok && apiErr.StatusCode == http.StatusGatewayTimeout {
		const msg = "the request timed out at the gateway; " +
			"very large inputs (above roughly 600k tokens) exceed its time limit"
		return &ai.APIError{
			Provider: m.Provider, Status: http.StatusGatewayTimeout, Message: msg,
			Err: errors.New("504 Gateway Timeout: " + msg),
		}
	}
	return openaiwire.WrapError(m.Provider, err)
}

func (m *Model) params(req ai.ClassifierRequest, ids []string) (sdk.DecisionNewParams, error) {
	input, err := m.input(req)
	if err != nil {
		return sdk.DecisionNewParams{}, err
	}
	questions := make([]sdk.DecisionNewParamsQuestionUnion, len(ids))
	for i, id := range ids {
		q, err := question(id, req.Questions[id])
		if err != nil {
			return sdk.DecisionNewParams{}, fmt.Errorf("%s: question %q: %w", m.Provider, id, err)
		}
		questions[i] = q
	}
	return sdk.DecisionNewParams{Model: m.ID, Input: input, Questions: questions}, nil
}

// input is the state as JSON text; with images, one user message holding
// the state and then the images.
func (m *Model) input(req ai.ClassifierRequest) (sdk.DecisionNewParamsInputUnion, error) {
	state := "{}"
	if len(req.State) > 0 {
		var b bytes.Buffer
		if err := json.Compact(&b, req.State); err != nil {
			return sdk.DecisionNewParamsInputUnion{}, fmt.Errorf("%s: state: %w", m.Provider, err)
		}
		state = b.String()
	}
	if len(req.Images) == 0 {
		return sdk.DecisionNewParamsInputUnion{OfString: param.NewOpt(state)}, nil
	}
	if len(req.Images) > maxImages {
		return sdk.DecisionNewParamsInputUnion{}, fmt.Errorf(
			"%s: the decisions api takes at most %d images, got %d",
			m.Provider,
			maxImages,
			len(req.Images),
		)
	}
	parts := make([]sdk.DecisionInputPartUnionParam, 0, 1+len(req.Images))
	parts = append(parts, sdk.DecisionInputPartParamOfInputText(state))
	for i, p := range req.Images {
		if p.Type != ai.PartImage {
			return sdk.DecisionNewParamsInputUnion{}, fmt.Errorf("%s: image %d is a %s part", m.Provider, i, p.Type)
		}
		parts = append(parts, sdk.DecisionInputPartParamOfInputImage(openaiwire.MediaURL(p)))
	}
	message := sdk.DecisionInputMessageParam{Content: sdk.DecisionInputMessageContentUnionParam{OfParts: parts}}
	return sdk.DecisionNewParamsInputUnion{OfDecisionInputMessageArray: []sdk.DecisionInputMessageParam{message}}, nil
}

func question(name string, q ai.ClassifierQuestion) (sdk.DecisionNewParamsQuestionUnion, error) {
	switch q := q.(type) {
	case ai.ChoiceQuestion:
		labels := slices.Sorted(maps.Keys(q.Criteria))
		choices := make([]sdk.DecisionNewParamsQuestionChoiceChoice, len(labels))
		for i, label := range labels {
			choices[i].Value.OfString = param.NewOpt(label)
			if description := q.Criteria[label]; description != "" {
				choices[i].Description = param.NewOpt(description)
			}
		}
		return sdk.DecisionNewParamsQuestionUnion{OfChoice: &sdk.DecisionNewParamsQuestionChoice{
			Name:         param.NewOpt(name),
			Instructions: sdk.DecisionNewParamsQuestionChoiceInstructionsUnion{OfString: param.NewOpt(q.Instructions)},
			Choices:      choices,
		}}, nil
	case ai.ScoreQuestion:
		levels := make([]sdk.DecisionNewParamsQuestionScoreLevel, len(q.Levels))
		for i, label := range q.Levels {
			levels[i].Label = label
		}
		return sdk.DecisionNewParamsQuestionUnion{OfScore: &sdk.DecisionNewParamsQuestionScore{
			Name:         param.NewOpt(name),
			Instructions: sdk.DecisionNewParamsQuestionScoreInstructionsUnion{OfString: param.NewOpt(q.Instructions)},
			Levels:       levels,
		}}, nil
	case ai.BoolQuestion:
		// A predicate has no criteria: their meanings go in the
		// instructions, as pi does.
		instructions := q.Instructions + "\n\nTrue means: " + q.True + "\nFalse means: " + q.False
		return sdk.DecisionNewParamsQuestionUnion{OfPredicate: &sdk.DecisionNewParamsQuestionPredicate{
			Name:         param.NewOpt(name),
			Instructions: sdk.DecisionNewParamsQuestionPredicateInstructionsUnion{OfString: param.NewOpt(instructions)},
		}}, nil
	}
	return sdk.DecisionNewParamsQuestionUnion{}, fmt.Errorf("unknown question type %T", q)
}

func (m *Model) usage(u sdk.DecisionUsage) ai.Usage {
	cached, written := u.InputTokensDetails.CachedTokens, u.InputTokensDetails.CacheWriteTokens
	out := ai.Usage{
		Input:      int(max(u.InputTokens-cached-written, 0)),
		Output:     int(u.OutputTokens),
		CacheRead:  int(cached),
		CacheWrite: int(written),
		Reasoning:  int(u.OutputTokensDetails.ReasoningTokens),
	}
	out.CostUSD = m.Pricing.Cost(out)
	return out
}

// answers matches the answers to the questions by name.
func (m *Model) answers(
	questions map[string]ai.ClassifierQuestion,
	ids []string,
	wire []sdk.DecisionAnswerUnion,
) (map[string]ai.ClassifierAnswer, error) {
	byName := make(map[string]sdk.DecisionAnswerUnion, len(wire))
	for _, a := range wire {
		byName[a.Name] = a
	}
	out := make(map[string]ai.ClassifierAnswer, len(ids))
	for _, id := range ids {
		a, ok := byName[id]
		if !ok {
			return nil, fmt.Errorf("%s: no answer to question %q", m.Provider, id)
		}
		answer, err := answer(questions[id], a)
		if err != nil {
			return nil, fmt.Errorf("%s: question %q: %w", m.Provider, id, err)
		}
		out[id] = answer
	}
	return out, nil
}

func answer(q ai.ClassifierQuestion, a sdk.DecisionAnswerUnion) (ai.ClassifierAnswer, error) {
	want := "predicate"
	switch q.(type) {
	case ai.ChoiceQuestion:
		want = "choice"
	case ai.ScoreQuestion:
		want = "score"
	}
	switch {
	case a.Type == "refusal":
		return nil, fmt.Errorf("%w: the model refused to answer", ai.ErrRefused)
	case a.Type != want:
		return nil, fmt.Errorf("got a %q answer, want a %s", a.Type, want)
	}
	switch q := q.(type) {
	case ai.ChoiceQuestion:
		return choiceAnswer(a.AsChoice())
	case ai.ScoreQuestion:
		return scoreAnswer(a.AsScore(), q.Levels)
	}
	p := a.AsPredicate()
	if !p.JSON.Probability.Valid() {
		return nil, errors.New("the answer has no probability")
	}
	return ai.BoolAnswer{Probability: p.Probability}, nil
}

func choiceAnswer(c sdk.DecisionAnswerChoice) (ai.ClassifierAnswer, error) {
	var label string
	if err := json.Unmarshal([]byte(c.JSON.Choice.Raw()), &label); err != nil {
		return nil, errors.New("the answer's choice is not a label")
	}
	if !c.JSON.Confidence.Valid() || !c.JSON.Probabilities.Valid() {
		return nil, errors.New("the answer has no confidence or probabilities")
	}
	probabilities := make(map[string]float64, len(c.Probabilities))
	for _, p := range c.Probabilities {
		var value string
		if json.Unmarshal([]byte(p.JSON.Value.Raw()), &value) != nil || !p.JSON.Probability.Valid() {
			return nil, fmt.Errorf("invalid probability %s", p.RawJSON())
		}
		probabilities[value] = p.Probability
	}
	return ai.ChoiceAnswer{Label: label, Probabilities: probabilities, Confidence: c.Confidence}, nil
}

func scoreAnswer(s sdk.DecisionAnswerScore, levels []string) (ai.ClassifierAnswer, error) {
	if !s.JSON.Score.Valid() || !s.JSON.Confidence.Valid() {
		return nil, errors.New("the answer has no score or confidence")
	}
	return ai.ScoreAnswer{
		Score:         s.Score,
		Confidence:    s.Confidence,
		Probabilities: levelProbabilities(s.Probabilities, levels),
	}, nil
}

// levelProbabilities returns the probabilities by level, or nil when none
// names a level.
func levelProbabilities(wire []sdk.DecisionAnswerScoreProbability, levels []string) []float64 {
	var probabilities []float64
	for _, p := range wire {
		level := levelIndex(p, levels)
		if level < 0 {
			continue
		}
		if probabilities == nil {
			probabilities = make([]float64, len(levels))
		}
		probabilities[level] += p.Probability
	}
	return probabilities
}

// levelIndex matches p to a level by its label, which is what was sent;
// its value, the level's index, settles duplicate labels and labels the
// server rewrote.
func levelIndex(p sdk.DecisionAnswerScoreProbability, levels []string) int {
	isValueLevel := p.JSON.Value.Valid() && p.Value >= 0 && p.Value < int64(len(levels))
	if isValueLevel && levels[p.Value] == p.Label {
		return int(p.Value)
	}
	if i := slices.Index(levels, p.Label); i >= 0 {
		return i
	}
	if isValueLevel {
		return int(p.Value)
	}
	return -1
}
