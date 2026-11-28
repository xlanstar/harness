// Package openaiimages implements the OpenAI Images API (generations, and
// edits when the prompt has images) as an ai.ImageModel on the official
// SDK.
//
// It is the wire format only: the provider, endpoint and key are inputs
// (filled in by package openai), and nothing is read from the environment.
package openaiimages

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	sdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/param"

	"github.com/futurenestit/harness/ai"
	"github.com/futurenestit/harness/ai/internal/openaiwire"
)

var _ ai.ImageModel = (*Model)(nil)

// Model is a model served by the Images API.
type Model struct {
	// Provider is the reported provider name (required).
	Provider string
	// BaseURL is the API's base URL (required), e.g.
	// "https://api.openai.com/v1".
	BaseURL string
	// APIKey is sent as a bearer token; empty sends none.
	APIKey string
	ID     string // e.g. "gpt-image-1"
	// Quality ("low", "medium", "high"), Background ("transparent",
	// "opaque") and OutputFormat ("png", "jpeg", "webp") are sent when set;
	// empty keeps the model's default.
	Quality      string
	Background   string
	OutputFormat string
	// Pricing prices input tokens with Input and generated image tokens
	// with Output.
	Pricing ai.Pricing
	// ImageInputPrice is the price in USD per million image input tokens
	// (reference images), which the models price apart from text; 0 prices
	// them as Pricing.Input.
	ImageInputPrice float64
	HTTPClient      *http.Client
	// MaxRetries is how many times the SDK retries a failed request
	// (connection errors, 408, 409, 429, 5xx); nil keeps the SDK's default
	// of 2.
	MaxRetries *int
	// Options are extra SDK request options, applied after the fields
	// above.
	Options []option.RequestOption
}

// Info implements ai.ImageModel.
func (m *Model) Info() ai.ModelInfo {
	return ai.ModelInfo{Provider: m.Provider, ID: m.ID, Type: ai.ModelTypeImage, Images: true, Pricing: m.Pricing}
}

// Generate implements ai.ImageModel. A prompt with images is sent to the
// edits endpoint, which takes them as references; the images must be
// inline data, since the endpoint takes uploads only.
func (m *Model) Generate(ctx context.Context, req ai.ImageRequest) (ai.ImageResult, error) {
	if err := req.Validate(); err != nil {
		return ai.ImageResult{}, err
	}
	svc, err := m.service()
	if err != nil {
		return ai.ImageResult{}, err
	}
	res, err := m.send(ctx, svc, req)
	if err != nil {
		return ai.ImageResult{}, err
	}
	return m.result(res)
}

func (m *Model) send(ctx context.Context, svc sdk.ImageService, req ai.ImageRequest) (*sdk.ImagesResponse, error) {
	prompt := promptText(req.Input)
	images := ai.ImageParts(req.Input)
	if len(images) == 0 {
		res, err := svc.Generate(ctx, m.generateParams(req, prompt))
		if err != nil {
			return nil, m.apiError(err)
		}
		return res, nil
	}
	files, err := m.uploads(images)
	if err != nil {
		return nil, err
	}
	res, err := svc.Edit(ctx, m.editParams(req, prompt, files))
	if err != nil {
		return nil, m.apiError(err)
	}
	return res, nil
}

// refusalCodes are the error codes of a prompt or image that moderation
// blocked: gpt-image's, and DALL·E's.
var refusalCodes = map[string]bool{"moderation_blocked": true, "content_policy_violation": true}

// apiError wraps a request error, marking moderation blocks with
// ai.ErrRefused.
func (m *Model) apiError(err error) error {
	wrapped := openaiwire.WrapError(m.Provider, err)
	if apiErr, ok := errors.AsType[*sdk.Error](err); ok && refusalCodes[apiErr.Code] {
		return fmt.Errorf("%w: %w", ai.ErrRefused, wrapped)
	}
	return wrapped
}

func (m *Model) service() (sdk.ImageService, error) {
	opts, err := openaiwire.Conn{
		API: "openai-images", Provider: m.Provider, APIKey: m.APIKey, BaseURL: m.BaseURL, HTTPClient: m.HTTPClient,
		MaxRetries: m.MaxRetries, Options: m.Options,
	}.RequestOptions()
	if err != nil {
		return sdk.ImageService{}, err
	}
	return sdk.NewImageService(opts...), nil
}

// promptText joins the text parts: the API takes a single prompt string.
func promptText(parts []ai.Part) string {
	var texts []string
	for _, p := range parts {
		if p.Type == ai.PartText && p.Text != "" {
			texts = append(texts, p.Text)
		}
	}
	return strings.Join(texts, "\n\n")
}

func (m *Model) uploads(images []ai.Part) ([]io.Reader, error) {
	files := make([]io.Reader, len(images))
	for i, p := range images {
		if len(p.Data) == 0 {
			return nil, fmt.Errorf("%s: image %d is not inline data; the edits endpoint takes uploads only", m.Provider, i)
		}
		mediaType := cmp.Or(p.MediaType, "image/png")
		name := fmt.Sprintf("image-%d.%s", i, strings.TrimPrefix(mediaType, "image/"))
		files[i] = sdk.File(bytes.NewReader(p.Data), name, mediaType)
	}
	return files, nil
}

func (m *Model) generateParams(req ai.ImageRequest, prompt string) sdk.ImageGenerateParams {
	p := sdk.ImageGenerateParams{
		Prompt:       prompt,
		Model:        m.ID,
		Size:         sdk.ImageGenerateParamsSize(req.Size),
		Quality:      sdk.ImageGenerateParamsQuality(m.Quality),
		Background:   sdk.ImageGenerateParamsBackground(m.Background),
		OutputFormat: sdk.ImageGenerateParamsOutputFormat(m.OutputFormat),
	}
	if req.Count > 1 {
		p.N = param.NewOpt(int64(req.Count))
	}
	return p
}

func (m *Model) editParams(req ai.ImageRequest, prompt string, files []io.Reader) sdk.ImageEditParams {
	p := sdk.ImageEditParams{
		Image:        sdk.ImageEditParamsImageUnion{OfFileArray: files},
		Prompt:       prompt,
		Model:        m.ID,
		Size:         sdk.ImageEditParamsSize(req.Size),
		Quality:      sdk.ImageEditParamsQuality(m.Quality),
		Background:   sdk.ImageEditParamsBackground(m.Background),
		OutputFormat: sdk.ImageEditParamsOutputFormat(m.OutputFormat),
	}
	if req.Count > 1 {
		p.N = param.NewOpt(int64(req.Count))
	}
	return p
}

// result converts a reply. The API does not report the model that
// answered, so the requested ID is reported.
func (m *Model) result(res *sdk.ImagesResponse) (ai.ImageResult, error) {
	mediaType := "image/" + cmp.Or(string(res.OutputFormat), m.OutputFormat, "png")
	out := ai.ImageResult{Provider: m.Provider, Model: m.ID, Usage: m.usage(res.Usage)}
	for i, img := range res.Data {
		switch {
		case img.B64JSON != "":
			data, err := base64.StdEncoding.DecodeString(img.B64JSON)
			if err != nil {
				return ai.ImageResult{}, fmt.Errorf("%s: image %d: %w", m.Provider, i, err)
			}
			out.Output = append(out.Output, ai.Part{Type: ai.PartImage, MediaType: mediaType, Data: data})
		case img.URL != "":
			out.Output = append(out.Output, ai.Part{Type: ai.PartImage, URL: img.URL})
		}
	}
	if len(out.Output) == 0 {
		return ai.ImageResult{}, fmt.Errorf("%s: the reply has no images", m.Provider)
	}
	return out, nil
}

func (m *Model) usage(u sdk.ImagesResponseUsage) ai.Usage {
	out := ai.Usage{Input: int(u.InputTokens), Output: int(u.OutputTokens)}
	text, images := u.InputTokensDetails.TextTokens, u.InputTokensDetails.ImageTokens
	if text+images != u.InputTokens { // details missing: price all input as text
		text, images = u.InputTokens, 0
	}
	imagePrice := cmp.Or(m.ImageInputPrice, m.Pricing.Input)
	out.CostUSD = (float64(text)*m.Pricing.Input + float64(images)*imagePrice +
		float64(u.OutputTokens)*m.Pricing.Output) / 1e6
	return out
}
