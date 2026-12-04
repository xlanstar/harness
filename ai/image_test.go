package ai_test

import (
	"testing"

	"github.com/xlanstar/harness/ai"
)

func TestImageRequest_Validate(t *testing.T) {
	img := ai.Part{Type: ai.PartImage, MediaType: "image/png", Data: []byte("png")}
	tests := []struct {
		name    string
		req     ai.ImageRequest
		isValid bool
	}{
		{name: "text", req: ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}}, isValid: true},
		{
			name:    "text and image",
			req:     ai.ImageRequest{Input: []ai.Part{img, ai.TextPart("make it blue")}, Count: 2},
			isValid: true,
		},
		{name: "image only", req: ai.ImageRequest{Input: []ai.Part{img}}},
		{name: "blank text", req: ai.ImageRequest{Input: []ai.Part{ai.TextPart("  ")}}},
		{name: "negative count", req: ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}, Count: -1}},
		{name: "size", req: ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}, Size: "1024x1536"}, isValid: true},
		{name: "auto size", req: ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}, Size: "auto"}, isValid: true},
		{name: "size without height", req: ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}, Size: "1024x"}},
		{name: "size with zero width", req: ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}, Size: "0x1024"}},
		{name: "negative size", req: ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}, Size: "-1x1024"}},
		{name: "size with spaces", req: ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}, Size: "1024 x 1024"}},
		{name: "size in words", req: ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}, Size: "large"}},
		{name: "upper-case separator", req: ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}, Size: "1024X1024"}},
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

func TestImageParts(t *testing.T) {
	img := ai.Part{Type: ai.PartImage, URL: "https://example.com/a.png"}
	got := ai.ImageParts([]ai.Part{ai.TextPart("caption"), img})
	if len(got) != 1 || got[0].URL != img.URL {
		t.Fatalf("ImageParts() = %+v", got)
	}
}
