package sessiontest

import (
	"context"
	"encoding/json"

	"github.com/futurenestit/harness/agent"
)

// Tool is an agent.Tool whose spec and behavior are given as values.
type Tool struct {
	ToolSpec agent.ToolSpec
	Fn       func(ctx context.Context, args json.RawMessage) agent.Result
}

// Spec implements agent.Tool.
func (t Tool) Spec() agent.ToolSpec { return t.ToolSpec }

// Call implements agent.Tool.
func (t Tool) Call(ctx context.Context, args json.RawMessage) agent.Result { return t.Fn(ctx, args) }

// Echo returns a read-only, replay-safe tool that answers with its "text"
// argument.
func Echo(name string) Tool {
	return Tool{
		ToolSpec: agent.ToolSpec{
			Name:        name,
			Description: "echo the text",
			Schema:      json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`),
			Annotations: agent.Annotations{ReadOnly: true, Idempotent: true},
			Replay:      agent.ReplaySafe,
		},
		Fn: func(_ context.Context, args json.RawMessage) agent.Result {
			var in struct{ Text string }
			_ = json.Unmarshal(args, &in)
			return agent.TextResult(in.Text)
		},
	}
}
