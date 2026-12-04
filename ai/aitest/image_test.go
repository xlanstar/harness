package aitest_test

import (
	"context"
	"errors"
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/aitest"
)

var imageReq = ai.ImageRequest{Input: []ai.Part{ai.TextPart("a cat")}}

func TestImageModel_Generate(t *testing.T) {
	png := ai.Part{Type: ai.PartImage, MediaType: "image/png", Data: []byte("one")}
	m := aitest.ScriptImage(aitest.ImageReply(png), aitest.ImageReply(ai.TextPart("caption"), png))
	m.Usage = ai.Usage{Output: 1000}

	first, err := m.Generate(t.Context(), imageReq)
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.Generate(t.Context(), imageReq)
	if err != nil {
		t.Fatal(err)
	}

	// Calls get the responses in order.
	if len(first.Output) != 1 || string(first.Output[0].Data) != "one" {
		t.Errorf("first output = %+v", first.Output)
	}
	if len(second.Output) != 2 || second.Output[0].Text != "caption" {
		t.Errorf("second output = %+v", second.Output)
	}
	if first.Provider != "fake" || first.Model != "fake-image-1" || first.Usage.Output != 1000 {
		t.Errorf("result = %+v", first)
	}
	if info := m.Info(); info.Type != ai.ModelTypeImage {
		t.Errorf("Info().Type = %q", info.Type)
	}
	if got := m.Requests(); len(got) != 2 || got[0].Input[0].Text != "a cat" {
		t.Errorf("requests = %+v", got)
	}
}

func TestImageModel_Generate_errors(t *testing.T) {
	refused := ai.ErrRefused
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name string
		m    *aitest.ImageModel
		ctx  context.Context
		req  ai.ImageRequest
		want error // nil: any error
	}{
		{name: "scripted failure", m: aitest.ScriptImage(aitest.ImageFail(refused)), req: imageReq, want: refused},
		{name: "no script left", m: aitest.ScriptImage(), req: imageReq},
		{name: "invalid request", m: aitest.ScriptImage(aitest.ImageFail(refused)), req: ai.ImageRequest{}},
		{
			name: "cancelled",
			m:    aitest.ScriptImage(aitest.ImageFail(refused)),
			ctx:  cancelled,
			req:  imageReq,
			want: context.Canceled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := tt.ctx
			if ctx == nil {
				ctx = t.Context()
			}
			_, err := tt.m.Generate(ctx, tt.req)
			if err == nil ||
				errors.Is(err, refused) != errors.Is(tt.want, refused) ||
				tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("err = %v, want %v", err, tt.want)
			}
			if got := len(tt.m.Requests()); got != 1 {
				t.Errorf("%d requests recorded, want 1", got)
			}
		})
	}
}
