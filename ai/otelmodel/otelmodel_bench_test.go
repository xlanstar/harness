package otelmodel_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/embedded"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/otelmodel"
)

// recordingProvider starts spans that report recording but keep nothing,
// so that content is encoded as under an SDK without the benchmark
// retaining it.
type recordingProvider struct{ embedded.TracerProvider }

func (recordingProvider) Tracer(string, ...trace.TracerOption) trace.Tracer {
	return recordingTracer{}
}

type recordingTracer struct{ embedded.Tracer }

func (recordingTracer) Start(ctx context.Context, _ string, _ ...trace.SpanStartOption) (context.Context, trace.Span) {
	s := recordingSpan{}
	return trace.ContextWithSpan(ctx, s), s
}

type recordingSpan struct{ noop.Span }

func (recordingSpan) IsRecording() bool { return true }

// benchHistory is a conversation of turns of a user question, an assistant
// tool call and a tool result, as an agent sends on every call.
func benchHistory(turns int) []ai.Message {
	msgs := []ai.Message{ai.SystemText(strings.Repeat("instruction ", 100))}
	for i := range turns {
		id := fmt.Sprintf("call_%d", i)
		msgs = append(msgs,
			ai.UserText(strings.Repeat("question ", 40)),
			ai.Message{Role: ai.RoleAssistant, Content: []ai.Part{
				ai.TextPart(strings.Repeat("answer ", 40)),
				{Type: ai.PartToolCall, ToolCall: &ai.ToolCall{ID: id, Name: "search", Args: json.RawMessage(`{"q":"go"}`)}},
			}},
			ai.Message{
				Role:       ai.RoleTool,
				ToolCallID: id,
				ToolName:   "search",
				Content:    []ai.Part{ai.TextPart(strings.Repeat("result ", 300))},
			},
		)
	}
	return msgs
}

// BenchmarkWrap_Stream traces a call with a reply of 200 text deltas, with
// and without the history and reply recorded.
func BenchmarkWrap_Stream(b *testing.B) {
	chunks := make([]ai.Chunk, 0, 202)
	chunks = append(chunks, ai.Chunk{Provider: "bedrock", Model: "claude-x-2026"})
	for range 200 {
		chunks = append(chunks, ai.Chunk{Type: ai.PartText, Text: "word "})
	}
	chunks = append(chunks, ai.Chunk{
		StopReason: ai.StopEnd,
		Usage:      &ai.Usage{Input: 10, Output: 200},
		Provider:   "bedrock",
		Model:      "claude-x-2026",
	})
	inner := model{info: info, chunks: chunks}
	for _, tc := range []struct {
		name         string
		shouldRecord bool
		history      int
	}{
		{name: "content=off/turns=100", history: 100},
		{name: "content=on/turns=5", shouldRecord: true, history: 5},
		{name: "content=on/turns=100", shouldRecord: true, history: 100},
	} {
		b.Run(tc.name, func(b *testing.B) {
			m := otelmodel.Wrap(inner, otelmodel.Config{TracerProvider: recordingProvider{}, RecordContent: tc.shouldRecord})
			req := ai.ChatRequest{MaxTokens: 1000, Messages: benchHistory(tc.history)}
			b.ReportAllocs()
			for b.Loop() {
				for _, err := range m.Stream(b.Context(), req) {
					if err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
