package ai_test

import (
	"testing"

	"github.com/futurenestit/harness/ai"
)

func TestEmbeddingRequest_Validate(t *testing.T) {
	tests := []struct {
		name    string
		req     ai.EmbeddingRequest
		isValid bool
	}{
		{name: "texts", req: ai.EmbeddingRequest{Input: []string{"a", "b"}}, isValid: true},
		{name: "dimensions", req: ai.EmbeddingRequest{Input: []string{"a"}, Dimensions: 256}, isValid: true},
		{name: "blank text", req: ai.EmbeddingRequest{Input: []string{" "}}, isValid: true},
		{name: "no input", req: ai.EmbeddingRequest{}},
		{name: "empty text", req: ai.EmbeddingRequest{Input: []string{"a", ""}}},
		{name: "negative dimensions", req: ai.EmbeddingRequest{Input: []string{"a"}, Dimensions: -1}},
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
