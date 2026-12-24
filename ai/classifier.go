package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
)

// ClassifierModel answers typed questions about some state (pick a label,
// rate on a scale, yes or no) with probabilities instead of free text.
//
// Contract: answers are the model's probabilities over the options, not a
// sampled reply, and the result reports the provider and model that
// actually answered and the Usage. Failures are errors: transient ones
// wrap ErrTransient, refusals ErrRefused, and a failure the service
// reported is an *APIError, read with errors.As. A request that was billed
// although its answers failed returns its Usage with the error. A request
// that fails ClassifierRequest.Validate fails without being sent. A
// ClassifierModel must never panic.
type ClassifierModel interface {
	Info() ModelInfo
	Classify(ctx context.Context, req ClassifierRequest) (ClassifierResult, error)
}

// ClassifierRequest asks questions about a state.
type ClassifierRequest struct {
	// Model is the model asked for. Adapters send their own ID; it matters
	// to models that route by name, such as a proxy's.
	Model string `json:"model,omitempty"`
	// State is the data to classify, as JSON. It may be empty when the
	// images are all there is to judge.
	State json.RawMessage `json:"state,omitempty"`
	// Images are judged together with State. Only models whose Info reports
	// Images take them; others fail.
	Images []Part `json:"images,omitempty"`
	// Questions by ID. One call answers all of them.
	Questions map[string]ClassifierQuestion `json:"questions"`
	// Temperature divides the answer log-probabilities before they are
	// normalized: above 1 softens overconfident answers, below 1 sharpens
	// them. 0 means 1. Models that read no log-probabilities ignore it.
	Temperature float64 `json:"temperature,omitempty"`
}

// ClassifierQuestion is a ChoiceQuestion, a ScoreQuestion or a
// BoolQuestion. In JSON, its "type" is "choice", "score" or "bool".
type ClassifierQuestion interface{ isClassifierQuestion() }

// ChoiceQuestion asks to pick one label.
type ChoiceQuestion struct {
	Instructions string `json:"instructions"`
	// Criteria maps each label to what it means.
	Criteria map[string]string `json:"criteria"`
}

// ScoreQuestion asks to rate on an ordered scale.
type ScoreQuestion struct {
	Instructions string `json:"instructions"`
	// Levels describe each level, lowest first.
	Levels []string `json:"levels"`
}

// BoolQuestion asks yes or no.
type BoolQuestion struct {
	Instructions string `json:"instructions"`
	// True and False describe what each answer means.
	True  string `json:"true"`
	False string `json:"false"`
}

func (ChoiceQuestion) isClassifierQuestion() { /* seals ClassifierQuestion */ }
func (ScoreQuestion) isClassifierQuestion()  { /* seals ClassifierQuestion */ }
func (BoolQuestion) isClassifierQuestion()   { /* seals ClassifierQuestion */ }

// The question and answer types marshal with their "type": the interface
// they are held in loses it.
const (
	typeChoice = "choice"
	typeScore  = "score"
	typeBool   = "bool"
)

// MarshalJSON adds the type.
func (q ChoiceQuestion) MarshalJSON() ([]byte, error) {
	type plain ChoiceQuestion
	return json.Marshal(struct {
		Type string `json:"type"`
		plain
	}{Type: typeChoice, plain: plain(q)})
}

// MarshalJSON adds the type.
func (q ScoreQuestion) MarshalJSON() ([]byte, error) {
	type plain ScoreQuestion
	return json.Marshal(struct {
		Type string `json:"type"`
		plain
	}{Type: typeScore, plain: plain(q)})
}

// MarshalJSON adds the type.
func (q BoolQuestion) MarshalJSON() ([]byte, error) {
	type plain BoolQuestion
	return json.Marshal(struct {
		Type string `json:"type"`
		plain
	}{Type: typeBool, plain: plain(q)})
}

// ClassifierResult holds the answers to a request.
type ClassifierResult struct {
	// Answers by question ID; each has the type matching its question.
	Answers  map[string]ClassifierAnswer `json:"answers"`
	Usage    Usage                       `json:"usage,omitzero"`
	Provider string                      `json:"provider,omitempty"`
	Model    string                      `json:"model,omitempty"`
}

// ClassifierAnswer is a ChoiceAnswer, a ScoreAnswer or a BoolAnswer. In
// JSON, its "type" is "choice", "score" or "bool".
type ClassifierAnswer interface{ isClassifierAnswer() }

// ChoiceAnswer answers a ChoiceQuestion.
type ChoiceAnswer struct {
	// Label is the most probable label.
	Label string `json:"label"`
	// Probabilities by label, summing to 1.
	Probabilities map[string]float64 `json:"probabilities"`
	// Confidence is from 0 (no preference) to 1 (certain); see
	// PeakConfidence.
	Confidence float64 `json:"confidence"`
}

// ScoreAnswer answers a ScoreQuestion.
type ScoreAnswer struct {
	// Score is the expected level index, from 0 to len(Levels)-1.
	Score float64 `json:"score"`
	// Probabilities by level, summing to 1; nil when the model reports
	// none.
	Probabilities []float64 `json:"probabilities,omitempty"`
	// Confidence is from 0 (no preference) to 1 (certain).
	Confidence float64 `json:"confidence"`
}

// BoolAnswer answers a BoolQuestion.
type BoolAnswer struct {
	// Probability is the probability of true.
	Probability float64 `json:"probability"`
}

func (ChoiceAnswer) isClassifierAnswer() { /* seals ClassifierAnswer */ }
func (ScoreAnswer) isClassifierAnswer()  { /* seals ClassifierAnswer */ }
func (BoolAnswer) isClassifierAnswer()   { /* seals ClassifierAnswer */ }

// MarshalJSON adds the type.
func (a ChoiceAnswer) MarshalJSON() ([]byte, error) {
	type plain ChoiceAnswer
	return json.Marshal(struct {
		Type string `json:"type"`
		plain
	}{Type: typeChoice, plain: plain(a)})
}

// MarshalJSON adds the type.
func (a ScoreAnswer) MarshalJSON() ([]byte, error) {
	type plain ScoreAnswer
	return json.Marshal(struct {
		Type string `json:"type"`
		plain
	}{Type: typeScore, plain: plain(a)})
}

// MarshalJSON adds the type.
func (a BoolAnswer) MarshalJSON() ([]byte, error) {
	type plain BoolAnswer
	return json.Marshal(struct {
		Type string `json:"type"`
		plain
	}{Type: typeBool, plain: plain(a)})
}

// PeakConfidence is the confidence of probabilities over n options:
// (n·peak − 1)/(n − 1), 0 for a uniform distribution and 1 when one option
// has it all (TypeSafe's definition, which pi uses).
func PeakConfidence(probabilities []float64) float64 {
	n := float64(len(probabilities))
	if n < 2 {
		return 1
	}
	var peak float64
	for _, p := range probabilities {
		peak = max(peak, p)
	}
	return min(1, max(0, (n*peak-1)/(n-1)))
}

// Validate reports a request that no model can answer: no questions, a
// question without instructions or with fewer than two options, a State
// that is not JSON, or a temperature that is not a positive number. Models
// call it before sending anything.
func (r ClassifierRequest) Validate() error {
	if len(r.State) > 0 && !json.Valid(r.State) {
		return errors.New("ai: classifier state is not valid json")
	}
	isFinite := !math.IsNaN(r.Temperature) && !math.IsInf(r.Temperature, 0)
	if r.Temperature < 0 || !isFinite {
		return fmt.Errorf("ai: classifier temperature %v is not a positive number", r.Temperature)
	}
	if len(r.Questions) == 0 {
		return errors.New("ai: no classifier questions")
	}
	for id, q := range r.Questions {
		if err := validateQuestion(q); err != nil {
			return fmt.Errorf("ai: classifier question %q: %w", id, err)
		}
	}
	return nil
}

func validateQuestion(q ClassifierQuestion) error {
	var instructions string
	switch q := q.(type) {
	case ChoiceQuestion:
		if len(q.Criteria) < 2 {
			return errors.New("a choice needs at least two labels")
		}
		instructions = q.Instructions
	case ScoreQuestion:
		if len(q.Levels) < 2 {
			return errors.New("a score needs at least two levels")
		}
		instructions = q.Instructions
	case BoolQuestion:
		if q.True == "" || q.False == "" {
			return errors.New("a bool needs both criteria")
		}
		instructions = q.Instructions
	default:
		return fmt.Errorf("unknown question type %T", q)
	}
	if instructions == "" {
		return errors.New("no instructions")
	}
	return nil
}

// UnmarshalJSON reads the questions by their type.
func (r *ClassifierRequest) UnmarshalJSON(b []byte) error {
	type plain ClassifierRequest
	var raw struct {
		plain
		Questions map[string]json.RawMessage `json:"questions"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*r = ClassifierRequest(raw.plain)
	r.Questions = make(map[string]ClassifierQuestion, len(raw.Questions))
	for id, data := range raw.Questions {
		q, err := unmarshalQuestion(data)
		if err != nil {
			return fmt.Errorf("ai: classifier question %q: %w", id, err)
		}
		r.Questions[id] = q
	}
	return nil
}

// UnmarshalJSON reads the answers by their type.
func (r *ClassifierResult) UnmarshalJSON(b []byte) error {
	type plain ClassifierResult
	var raw struct {
		plain
		Answers map[string]json.RawMessage `json:"answers"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*r = ClassifierResult(raw.plain)
	r.Answers = make(map[string]ClassifierAnswer, len(raw.Answers))
	for id, data := range raw.Answers {
		a, err := unmarshalAnswer(data)
		if err != nil {
			return fmt.Errorf("ai: classifier answer %q: %w", id, err)
		}
		r.Answers[id] = a
	}
	return nil
}

func unmarshalQuestion(data json.RawMessage) (ClassifierQuestion, error) {
	typ, err := typeOf(data)
	if err != nil {
		return nil, err
	}
	switch typ {
	case typeChoice:
		var q ChoiceQuestion
		err = json.Unmarshal(data, &q)
		return q, err
	case typeScore:
		var q ScoreQuestion
		err = json.Unmarshal(data, &q)
		return q, err
	case typeBool:
		var q BoolQuestion
		err = json.Unmarshal(data, &q)
		return q, err
	}
	return nil, fmt.Errorf("unknown type %q", typ)
}

func unmarshalAnswer(data json.RawMessage) (ClassifierAnswer, error) {
	typ, err := typeOf(data)
	if err != nil {
		return nil, err
	}
	switch typ {
	case typeChoice:
		var a ChoiceAnswer
		err = json.Unmarshal(data, &a)
		return a, err
	case typeScore:
		var a ScoreAnswer
		err = json.Unmarshal(data, &a)
		return a, err
	case typeBool:
		var a BoolAnswer
		err = json.Unmarshal(data, &a)
		return a, err
	}
	return nil, fmt.Errorf("unknown type %q", typ)
}

func typeOf(data json.RawMessage) (string, error) {
	var head struct {
		Type string `json:"type"`
	}
	err := json.Unmarshal(data, &head)
	return head.Type, err
}
