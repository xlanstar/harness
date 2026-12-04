package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
)

// BenchmarkExecutor_RunBatch runs a batch of calls to the same tool through
// validation, a gate and the tool, as each iteration with tool calls does.
func BenchmarkExecutor_RunBatch(b *testing.B) {
	schema := json.RawMessage(`{"type":"object","properties":{
		"path":{"type":"string","pattern":"^[A-Za-z0-9_./-]+$","minLength":1},
		"mode":{"type":"string","enum":["read","write","append","overwrite","patch","delete"]},
		"offset":{"type":"integer","minimum":0},
		"limit":{"type":"integer","minimum":1,"maximum":10000}
	},"required":["path","mode"],"additionalProperties":false}`)
	for _, isParallel := range []bool{false, true} {
		b.Run(fmt.Sprintf("parallel=%v", isParallel), func(b *testing.B) {
			files := funcTool{
				spec: agent.ToolSpec{Name: "files", Schema: schema, Annotations: agent.Annotations{ReadOnly: isParallel}},
				fn:   func(context.Context, json.RawMessage) agent.Result { return agent.TextResult("ok") },
			}
			allow := agent.NamedGate{Name: "allow", Fn: func(context.Context, agent.Call) agent.Verdict { return agent.Allow() }}
			exec, err := agent.NewExecutor([]agent.Tool{files}, []agent.NamedGate{allow}, nil)
			if err != nil {
				b.Fatal(err)
			}
			var parts []ai.Part
			for i := range 4 {
				args := fmt.Sprintf(`{"path":"src/file%d.go","mode":"read","offset":%d,"limit":200}`, i, i*10)
				call := ai.ToolCall{ID: fmt.Sprint("c", i), Name: "files", Args: json.RawMessage(args)}
				parts = append(parts, ai.Part{Type: ai.PartToolCall, ToolCall: &call})
			}
			batch := agent.NewBatch(ai.Message{Role: ai.RoleAssistant, Content: parts}, "a")
			env := agent.BatchEnv{
				Commit: func(context.Context, agent.Fact) (string, error) { return "s", nil },
				Emit:   func(agent.Event) {},
			}
			b.ReportAllocs()
			for b.Loop() {
				it, _, err := exec.RunBatch(b.Context(), *batch, env)
				if err != nil || len(it.Results) != 4 || it.Results[0].Result.IsError {
					b.Fatalf("it = %+v, %v", it, err)
				}
			}
		})
	}
}
