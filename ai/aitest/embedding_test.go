package aitest_test

import (
	"context"
	"errors"
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/aitest"
)

var embeddingReq = ai.EmbeddingRequest{Input: []string{"a cat"}}

func TestEmbeddingModel_Embed(t *testing.T) {
	m := aitest.ScriptEmbedding(
		aitest.EmbeddingReply([]float32{1, 0}),
		aitest.EmbeddingReply([]float32{0, 1}, []float32{1, 1}),
	)
	m.Usage = ai.Usage{Input: 3}

	first, err := m.Embed(t.Context(), embeddingReq)
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.Embed(t.Context(), ai.EmbeddingRequest{Input: []string{"a", "b"}})
	if err != nil {
		t.Fatal(err)
	}

	// Calls get the responses in order.
	if len(first.Vectors) != 1 || first.Vectors[0][0] != 1 {
		t.Errorf("first vectors = %v", first.Vectors)
	}
	if len(second.Vectors) != 2 || second.Vectors[1][1] != 1 {
		t.Errorf("second vectors = %v", second.Vectors)
	}
	if first.Provider != "fake" || first.Model != "fake-embedding-1" || first.Usage.Input != 3 {
		t.Errorf("result = %+v", first)
	}
	if info := m.Info(); info.Type != ai.ModelTypeEmbedding {
		t.Errorf("Info().Type = %q", info.Type)
	}
	if got := m.Requests(); len(got) != 2 || got[0].Input[0] != "a cat" {
		t.Errorf("requests = %+v", got)
	}
}

func TestEmbeddingModel_Embed_errors(t *testing.T) {
	transient := ai.ErrTransient
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name string
		m    *aitest.EmbeddingModel
		ctx  context.Context
		req  ai.EmbeddingRequest
		want error // nil: any error
	}{
		{
			name: "scripted failure",
			m:    aitest.ScriptEmbedding(aitest.EmbeddingFail(transient)),
			req:  embeddingReq,
			want: transient,
		},
		{name: "no script left", m: aitest.ScriptEmbedding(), req: embeddingReq},
		{name: "invalid request", m: aitest.ScriptEmbedding(aitest.EmbeddingFail(transient)), req: ai.EmbeddingRequest{}},
		{
			name: "cancelled",
			m:    aitest.ScriptEmbedding(aitest.EmbeddingFail(transient)),
			ctx:  cancelled,
			req:  embeddingReq,
			want: context.Canceled,
		},
		{name: "a vector per input", m: aitest.ScriptEmbedding(aitest.EmbeddingReply()), req: embeddingReq},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := tt.ctx
			if ctx == nil {
				ctx = t.Context()
			}
			_, err := tt.m.Embed(ctx, tt.req)
			if err == nil ||
				errors.Is(err, transient) != errors.Is(tt.want, transient) ||
				tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("err = %v, want %v", err, tt.want)
			}
			if got := len(tt.m.Requests()); got != 1 {
				t.Errorf("%d requests recorded, want 1", got)
			}
		})
	}
}
