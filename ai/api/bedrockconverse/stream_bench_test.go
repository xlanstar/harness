package bedrockconverse

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/xlanstar/harness/ai"
)

// eventReader serves decoded stream events, leaving the SDK's decoding out
// of the measure.
type eventReader struct {
	events chan types.ConverseStreamOutput
}

func (r eventReader) Events() <-chan types.ConverseStreamOutput { return r.events }
func (eventReader) Close() error                                { return nil }
func (eventReader) Err() error                                  { return nil }

// benchEvents is a reply streamed token by token: reasoning, text, then a
// tool call whose arguments arrive in fragments.
var benchEvents = func() []types.ConverseStreamOutput {
	delta := func(index int32, d types.ContentBlockDelta) types.ConverseStreamOutput {
		return &types.ConverseStreamOutputMemberContentBlockDelta{Value: types.ContentBlockDeltaEvent{
			ContentBlockIndex: aws.Int32(index), Delta: d,
		}}
	}
	events := []types.ConverseStreamOutput{&types.ConverseStreamOutputMemberMessageStart{}}
	for range 200 {
		events = append(events, delta(0, &types.ContentBlockDeltaMemberReasoningContent{
			Value: &types.ReasoningContentBlockDeltaMemberText{Value: "think "},
		}))
	}
	for range 200 {
		events = append(events, delta(1, &types.ContentBlockDeltaMemberText{Value: "word "}))
	}
	events = append(events, &types.ConverseStreamOutputMemberContentBlockStart{Value: types.ContentBlockStartEvent{
		ContentBlockIndex: aws.Int32(2),
		Start: &types.ContentBlockStartMemberToolUse{Value: types.ToolUseBlockStart{
			ToolUseId: aws.String("t1"), Name: aws.String("echo"),
		}},
	}})
	for range 100 {
		events = append(events, delta(2, &types.ContentBlockDeltaMemberToolUse{
			Value: types.ToolUseBlockDelta{Input: aws.String("ab")},
		}))
	}
	return append(events,
		&types.ConverseStreamOutputMemberMessageStop{Value: types.MessageStopEvent{StopReason: types.StopReasonToolUse}},
		&types.ConverseStreamOutputMemberMetadata{Value: types.ConverseStreamMetadataEvent{Usage: &types.TokenUsage{
			InputTokens: aws.Int32(10), OutputTokens: aws.Int32(500),
		}}},
	)
}()

// BenchmarkReadStream reads a streamed reply of about 500 events, as every
// model call does.
func BenchmarkReadStream(b *testing.B) {
	m := &Model{Provider: testProvider, ID: claudeID}
	yield := func(_ ai.Chunk, err error) bool {
		if err != nil {
			b.Fatal(err)
		}
		return true
	}
	b.ReportAllocs()
	for b.Loop() {
		events := make(chan types.ConverseStreamOutput, len(benchEvents))
		for _, e := range benchEvents {
			events <- e
		}
		close(events)
		stream := bedrockruntime.NewConverseStreamEventStream(func(s *bedrockruntime.ConverseStreamEventStream) {
			s.Reader = eventReader{events: events}
		})
		m.readStream(stream, yield)
	}
}
