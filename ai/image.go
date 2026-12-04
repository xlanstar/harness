package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ImageModel generates images from a prompt of text and reference images.
//
// Contract: the result reports the provider and model that actually
// answered and the Usage. Failures are errors: transient ones wrap
// ErrTransient, refusals (a prompt or image blocked by moderation)
// ErrRefused, and a failure the service reported is an *APIError, read
// with errors.As. A request that fails ImageRequest.Validate fails without
// being sent. An ImageModel must never panic.
type ImageModel interface {
	Info() ModelInfo
	Generate(ctx context.Context, req ImageRequest) (ImageResult, error)
}

// ImageRequest is a prompt for images.
type ImageRequest struct {
	// Model is the model asked for. Adapters send their own ID; it matters
	// to models that route by name, such as a proxy's.
	Model string `json:"model,omitempty"`
	// Input is the prompt: text parts, and image parts to edit or follow.
	// Only models whose Info reports Images take image parts.
	Input []Part `json:"input"`
	// Count is how many images to make; 0 makes one.
	Count int `json:"count,omitempty"`
	// Size is "WIDTHxHEIGHT", e.g. "1024x1536"; empty or "auto" lets the
	// model choose. Models fail on sizes they do not make.
	Size string `json:"size,omitempty"`
}

// ImageResult holds the generated images.
type ImageResult struct {
	// Output holds image parts, and text parts for models that also return
	// text.
	Output   []Part `json:"output"`
	Usage    Usage  `json:"usage,omitzero"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
}

// Validate reports a request that no model can answer: no text in the
// prompt, a negative count, or a size that is neither "auto" nor
// "WIDTHxHEIGHT" with positive integers. Models call it before sending
// anything.
func (r ImageRequest) Validate() error {
	if strings.TrimSpace(PartsText(r.Input)) == "" {
		return errors.New("ai: the image prompt has no text")
	}
	if r.Count < 0 {
		return errors.New("ai: negative image count")
	}
	isModelChosen := r.Size == "" || r.Size == "auto"
	if !isModelChosen && !isImageDimensions(r.Size) {
		return fmt.Errorf("ai: image size %q is not WIDTHxHEIGHT", r.Size)
	}
	return nil
}

// isImageDimensions reports whether size is "WIDTHxHEIGHT" in positive
// decimal integers.
func isImageDimensions(size string) bool {
	width, height, ok := strings.Cut(size, "x")
	return ok && isPositiveInteger(width) && isPositiveInteger(height)
}

func isPositiveInteger(s string) bool {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return false
	}
	return strings.TrimLeft(s, "0") != ""
}

// ImageParts returns the image parts of parts.
func ImageParts(parts []Part) []Part {
	var out []Part
	for _, p := range parts {
		if p.Type == PartImage {
			out = append(out, p)
		}
	}
	return out
}
