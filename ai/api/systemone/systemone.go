// Package systemone implements TypeSafe's System One protocol, which serves
// decision models (TypeSafe's Jev, and others through OpenRouter, Vercel AI
// Gateway or llama.cpp's /v1/systemone), as an ai.ClassifierModel.
//
// It is the wire format only: the provider, endpoint and key are inputs
// (filled in by packages typesafe and openrouter), and nothing is read from
// the environment. The protocol has no official Go SDK, so this package is
// built on net/http, and it does not retry: wrap it in ai/retry.
package systemone

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/internal/transient"
)

// imagesOptInHeader is TypeSafe's opt-in header for its experimental image
// input; without it, a request with assets is answered 400.
const imagesOptInHeader = "TypeSafe-Danger-Zone-Images"

// assetFormatByMediaType holds the only media types assets take.
var assetFormatByMediaType = map[string]string{"image/png": "png", "image/jpeg": "jpeg"}

// maxErrorReplyBytes bounds how much of an error reply is read: a gateway's
// HTML page says nothing more past it.
const maxErrorReplyBytes = 64 << 10

// maxErrorMessageBytes bounds the reply quoted in an error.
const maxErrorMessageBytes = 1 << 10

// ImageInput is how a service takes images.
type ImageInput int

// Image inputs. The zero value is a text-only model.
const (
	// ImageInputNone rejects requests with images before sending them.
	ImageInputNone ImageInput = iota
	// ImageInputAssets sends inline PNG and JPEG images as TypeSafe's
	// assets, with TypeSafe's opt-in header.
	ImageInputAssets
	// ImageInputStateURLs sends images as image_url parts ahead of the
	// state, as OpenRouter takes them: it drops assets silently.
	ImageInputStateURLs
)

var _ ai.ClassifierModel = (*Model)(nil)

// Model is a decision model served through the System One protocol.
type Model struct {
	// Provider is the reported provider name (required).
	Provider string
	// BaseURL is the API's base URL (required), e.g.
	// "https://api.typesafe.ai/v1"; requests go to its /systemone.
	BaseURL string
	// APIKey is sent as a bearer token; empty sends none (llama.cpp).
	APIKey     string
	ID         string // e.g. "jev-latest"
	ImageInput ImageInput
	// Pricing prices the input and output tokens the API reports.
	Pricing ai.Pricing
	// Header holds extra request headers, such as TypeSafe's
	// TypeSafe-Danger-Zone-Long-Context.
	Header     http.Header
	HTTPClient *http.Client // nil uses http.DefaultClient
}

// Info implements ai.ClassifierModel.
func (m *Model) Info() ai.ModelInfo {
	return ai.ModelInfo{
		Provider: m.Provider,
		ID:       m.ID,
		Type:     ai.ModelTypeClassifier,
		Images:   m.ImageInput != ImageInputNone,
		Pricing:  m.Pricing,
	}
}

// Classify implements ai.ClassifierModel with one request for all the
// questions. req.Temperature is ignored: the service reports the
// probabilities itself and takes no temperature.
func (m *Model) Classify(ctx context.Context, req ai.ClassifierRequest) (ai.ClassifierResult, error) {
	if err := req.Validate(); err != nil {
		return ai.ClassifierResult{}, err
	}
	body, err := m.requestBody(req)
	if err != nil {
		return ai.ClassifierResult{}, fmt.Errorf("%s: %w", m.Provider, err)
	}
	reply, err := m.post(ctx, body, len(req.Images) > 0)
	if err != nil {
		return ai.ClassifierResult{}, err
	}
	var res response
	if err := json.Unmarshal(reply, &res); err != nil {
		return ai.ClassifierResult{}, fmt.Errorf("%s: read the reply: %w", m.Provider, err)
	}
	// The request was billed even when its answers are unusable, so the
	// usage goes with the error.
	out := ai.ClassifierResult{Usage: m.usage(res.Usage), Provider: m.Provider, Model: cmp.Or(res.Model, m.ID)}
	answers, err := answers(req.Questions, res.Answers)
	if err != nil {
		return out, fmt.Errorf("%s: %w", m.Provider, err)
	}
	out.Answers = answers
	return out, nil
}

type request struct {
	Model     string              `json:"model"`
	State     json.RawMessage     `json:"state"`
	Questions map[string]question `json:"questions"`
	Assets    map[string]asset    `json:"assets,omitempty"`
}

// question is a question on the wire, where every type's options are its
// "criteria" and a bool is a "noul".
type question struct {
	Type         string `json:"type"`
	Instructions string `json:"instructions"`
	Criteria     any    `json:"criteria"`
}

type noulCriteria struct {
	True  string `json:"true"`
	False string `json:"false"`
}

type asset struct {
	Type       string `json:"type"`
	Format     string `json:"format"`
	DataBase64 string `json:"data_base64"`
}

type imageURLPart struct {
	Type     string `json:"type"`
	ImageURL struct {
		URL string `json:"url"`
	} `json:"image_url"`
}

type response struct {
	Model string `json:"model"`
	// Answers is decoded apart, so that malformed answers keep the usage.
	Answers json.RawMessage `json:"answers"`
	Usage   usage           `json:"usage"`
}

type usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// answer is any answer on the wire; pointers tell a missing field from 0.
type answer struct {
	Type          string             `json:"type"`
	Choice        *string            `json:"choice"`
	Score         *float64           `json:"score"`
	Noul          *float64           `json:"noul"`
	Confidence    *float64           `json:"confidence"`
	Probabilities map[string]float64 `json:"probabilities"`
}

// Wire types of the questions and answers.
const (
	wireChoice = "choice"
	wireScore  = "score"
	wireNoul   = "noul"
)

func (m *Model) requestBody(req ai.ClassifierRequest) ([]byte, error) {
	if len(req.Images) > 0 && m.ImageInput == ImageInputNone {
		return nil, fmt.Errorf("model %s takes no images", m.ID)
	}
	out := request{Model: m.ID, State: req.State, Questions: make(map[string]question, len(req.Questions))}
	if len(out.State) == 0 {
		out.State = json.RawMessage(`{}`)
	}
	for id, q := range req.Questions {
		out.Questions[id] = wireQuestion(q)
	}
	var err error
	switch {
	case len(req.Images) == 0:
	case m.ImageInput == ImageInputAssets:
		out.State, out.Assets, err = stateWithAssets(out.State, req.Images)
	default:
		out.State, err = stateWithImageURLs(out.State, req.Images)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

// wireQuestion takes a validated question: its type is known.
func wireQuestion(q ai.ClassifierQuestion) question {
	switch q := q.(type) {
	case ai.ChoiceQuestion:
		return question{Type: wireChoice, Instructions: q.Instructions, Criteria: q.Criteria}
	case ai.ScoreQuestion:
		return question{Type: wireScore, Instructions: q.Instructions, Criteria: q.Levels}
	case ai.BoolQuestion:
		return question{Type: wireNoul, Instructions: q.Instructions, Criteria: noulCriteria{True: q.True, False: q.False}}
	}
	return question{}
}

// stateWithAssets returns the state led by a placeholder per image, and the
// assets the placeholders name. The service replaces a placeholder
// wherever it appears in a string, so each request gets random ones that
// no state contains by chance, as TypeSafe recommends.
func stateWithAssets(state json.RawMessage, images []ai.Part) (json.RawMessage, map[string]asset, error) {
	nonce := rand.Text()
	assets := make(map[string]asset, len(images))
	items := make([]any, 0, len(images)+1)
	for i, p := range images {
		if err := checkImage(i, p); err != nil {
			return nil, nil, err
		}
		if p.URL != "" {
			return nil, nil, fmt.Errorf("image %d is a url: assets take inline images only", i)
		}
		format, ok := assetFormatByMediaType[p.MediaType]
		if !ok {
			return nil, nil, fmt.Errorf("image %d is %s: assets take png and jpeg only", i, p.MediaType)
		}
		name := fmt.Sprintf("<image-%d-%s>", i+1, nonce)
		assets[name] = asset{Type: "image", Format: format, DataBase64: base64.StdEncoding.EncodeToString(p.Data)}
		items = append(items, name)
	}
	items = append(items, state)
	b, err := json.Marshal(items)
	return b, assets, err
}

// stateWithImageURLs returns the state led by an image_url part per image.
func stateWithImageURLs(state json.RawMessage, images []ai.Part) (json.RawMessage, error) {
	items := make([]any, 0, len(images)+1)
	for i, p := range images {
		if err := checkImage(i, p); err != nil {
			return nil, err
		}
		part := imageURLPart{Type: "image_url"}
		part.ImageURL.URL = p.URL
		if p.URL == "" {
			part.ImageURL.URL = "data:" + p.MediaType + ";base64," + base64.StdEncoding.EncodeToString(p.Data)
		}
		items = append(items, part)
	}
	items = append(items, state)
	return json.Marshal(items)
}

func checkImage(i int, p ai.Part) error {
	if p.Type != ai.PartImage {
		return fmt.Errorf("image %d is a %s part", i, p.Type)
	}
	return nil
}

func (m *Model) post(ctx context.Context, body []byte, hasImages bool) ([]byte, error) {
	url := strings.TrimRight(m.BaseURL, "/") + "/systemone"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", m.Provider, err)
	}
	for k, vs := range m.Header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Content-Type", "application/json")
	if m.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+m.APIKey)
	}
	if hasImages && m.ImageInput == ImageInputAssets {
		req.Header.Set(imagesOptInHeader, "true")
	}
	resp, err := cmp.Or(m.HTTPClient, http.DefaultClient).Do(req)
	if err != nil {
		return nil, m.transportError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return nil, m.statusError(resp)
	}
	reply, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, m.transportError(fmt.Errorf("read the reply: %w", err))
	}
	return reply, nil
}

// statusError is the ai.APIError of a reply with an error status,
// transient by its status and message.
func (m *Model) statusError(resp *http.Response) error {
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorReplyBytes))
	msg := errorMessage(body)
	err := fmt.Errorf("HTTP %s", resp.Status)
	if msg != "" {
		err = fmt.Errorf("%w: %s", err, msg)
	}
	if readErr != nil {
		err = fmt.Errorf("%w (reading the reply: %w)", err, readErr)
	}
	apiErr := &ai.APIError{
		Provider: m.Provider, Status: resp.StatusCode, Message: msg,
		RetryAfter: transient.RetryAfter(resp.Header), Err: err,
	}
	return transient.Wrap(apiErr, resp.StatusCode, msg)
}

// errorMessage reads TypeSafe's {"detail": …} and OpenRouter's
// {"error": {"message": …}}, and quotes any other reply.
func errorMessage(body []byte) string {
	var e struct {
		Detail json.RawMessage `json:"detail"`
		Error  struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil {
		var detail string
		switch {
		case e.Error.Message != "":
			return e.Error.Message
		case json.Unmarshal(e.Detail, &detail) == nil:
			return detail
		case len(e.Detail) > 0:
			body = e.Detail // validation errors: a list of objects
		}
	}
	msg := strings.TrimSpace(string(body))
	if len(msg) > maxErrorMessageBytes {
		msg = strings.ToValidUTF8(msg[:maxErrorMessageBytes], "") + "…"
	}
	return msg
}

// transportError reports a failure to reach the service or to read its
// reply. A dropped connection or a timeout is transient; the caller's
// cancellation is not.
func (m *Model) transportError(err error) error {
	wrapped := fmt.Errorf("%s: %w", m.Provider, err)
	// A connection closed before the reply ended reads as EOF, which
	// transient's patterns, written for providers' messages, do not match.
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: %w", ai.ErrTransient, wrapped)
	}
	return transient.Wrap(wrapped, 0, err.Error())
}

func (m *Model) usage(u usage) ai.Usage {
	out := ai.Usage{Input: max(u.InputTokens, 0), Output: max(u.OutputTokens, 0)}
	out.CostUSD = m.Pricing.Cost(out)
	return out
}

// answers matches the answers to the questions by ID.
func answers(questions map[string]ai.ClassifierQuestion, raw json.RawMessage) (map[string]ai.ClassifierAnswer, error) {
	var wire map[string]answer
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("read the answers: %w", err)
	}
	out := make(map[string]ai.ClassifierAnswer, len(questions))
	for _, id := range slices.Sorted(maps.Keys(questions)) {
		a, ok := wire[id]
		if !ok {
			return nil, fmt.Errorf("no answer to question %q", id)
		}
		converted, err := classifierAnswer(questions[id], a)
		if err != nil {
			return nil, fmt.Errorf("question %q: %w", id, err)
		}
		out[id] = converted
	}
	return out, nil
}

func classifierAnswer(q ai.ClassifierQuestion, a answer) (ai.ClassifierAnswer, error) {
	if want := wireQuestion(q).Type; a.Type != want {
		return nil, fmt.Errorf("got a %q answer, want a %s", a.Type, want)
	}
	switch q := q.(type) {
	case ai.ChoiceQuestion:
		isComplete := a.Choice != nil && a.Confidence != nil && a.Probabilities != nil
		if !isComplete {
			return nil, errors.New("the answer has no choice, confidence or probabilities")
		}
		if _, ok := q.Criteria[*a.Choice]; !ok {
			return nil, fmt.Errorf("the answer's choice %q is not a label", *a.Choice)
		}
		return ai.ChoiceAnswer{Label: *a.Choice, Probabilities: a.Probabilities, Confidence: *a.Confidence}, nil
	case ai.ScoreQuestion:
		if a.Score == nil || a.Confidence == nil {
			return nil, errors.New("the answer has no score or confidence")
		}
		return ai.ScoreAnswer{
			Score:         *a.Score,
			Probabilities: levelProbabilities(a.Probabilities, len(q.Levels)),
			Confidence:    *a.Confidence,
		}, nil
	}
	if a.Noul == nil {
		return nil, errors.New("the answer has no probability")
	}
	return ai.BoolAnswer{Probability: *a.Noul}, nil
}

// levelProbabilities turns probabilities keyed by level index ("0", "1"…)
// into a slice by level, or nil when no key is a level.
func levelProbabilities(byKey map[string]float64, levelCount int) []float64 {
	var out []float64
	for key, p := range byKey {
		level, err := strconv.Atoi(key)
		isLevel := level >= 0 && level < levelCount
		if err != nil || !isLevel {
			continue
		}
		if out == nil {
			out = make([]float64, levelCount)
		}
		out[level] = p
	}
	return out
}
