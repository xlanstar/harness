package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	. "github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/aitest"
)

func TestValidateArgs(t *testing.T) {
	schema := json.RawMessage(`{
		"type":"object",
		"properties":{
			"name":{"type":"string","minLength":1,"pattern":"^[a-z]+$"},
			"n":{"type":"integer","minimum":0,"maximum":10},
			"tags":{"type":"array","items":{"type":"string"},"maxItems":2},
			"mode":{"enum":["a","b"]},
			"opt":{"anyOf":[{"type":"string"},{"type":"null"}]}
		},
		"required":["name"],
		"additionalProperties":false
	}`)
	ok := []string{`{"name":"abc"}`, `{"name":"a","n":3,"tags":["x"],"mode":"b","opt":null}`, `{"name":"a","n":2.0}`}
	bad := []string{
		``, `{}`, `{"name":""}`, `{"name":"A"}`, `{"name":"a","n":1.5}`, `{"name":"a","n":11}`,
		`{"name":"a","tags":[1]}`, `{"name":"a","tags":["a","b","c"]}`, `{"name":"a","mode":"c"}`,
		`{"name":"a","x":1}`, `{"name":"a","opt":1}`, `[1]`, `{"name":"a"} x`, `{bad json}`,
	}
	for _, s := range ok {
		if err := ValidateArgs(schema, json.RawMessage(s)); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	for _, s := range bad {
		if err := ValidateArgs(schema, json.RawMessage(s)); err == nil {
			t.Errorf("%s: accepted", s)
		}
	}
	if err := ValidateArgs(nil, json.RawMessage(`"anything"`)); err != nil {
		t.Errorf("empty schema: %v", err)
	}
}

func TestValidateArgs_enumAndConst(t *testing.T) {
	schema := json.RawMessage(`{"properties":{
		"e":{"enum":["1",true,2,null,["x"],{"k":"v"},"é\u003c"]},
		"c":{"const":false}
	}}`)
	tests := []struct {
		name    string
		args    string
		isValid bool
	}{
		{"string", `{"e":"1"}`, true},
		{"string equal after unescaping", `{"e":"\u00e9<"}`, true},
		{"bool", `{"e":true}`, true},
		{"number by value", `{"e":2.0}`, true},
		{"null", `{"e":null}`, true},
		{"array", `{"e":["x"]}`, true},
		{"object", `{"e":{"k":"v"}}`, true},
		{"number is not its string", `{"e":1}`, false},
		{"string is not the bool", `{"e":"true"}`, false},
		{"other bool", `{"e":false}`, false},
		{"const", `{"c":false}`, true},
		{"const other bool", `{"c":true}`, false},
		{"const string", `{"c":"false"}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateArgs(schema, json.RawMessage(tt.args))
			if (err == nil) != tt.isValid {
				t.Errorf("ValidateArgs(%s) = %v, want valid %v", tt.args, err, tt.isValid)
			}
		})
	}
}

// TestExecutor_RunBatch_validation runs batches on one Executor, which
// keeps each tool's decoded schema between calls.
func TestExecutor_RunBatch_validation(t *testing.T) {
	noop := func(context.Context, json.RawMessage) Result { return TextResult("ok") }
	named := funcTool{spec: ToolSpec{Name: "named", Schema: json.RawMessage(`{"required":["name"]}`)}, fn: noop}
	broken := funcTool{spec: ToolSpec{Name: "broken", Schema: json.RawMessage(`{"type":`)}, fn: noop}
	patterned := funcTool{spec: ToolSpec{Name: "patterned", Schema: json.RawMessage(`{"properties":{
		"word":{"pattern":"^[a-z]+$"},
		"any":{"pattern":"("},
		"list":{"items":{"anyOf":[{"pattern":"^x"},{"pattern":"^y"}]}}
	}}`)}, fn: noop}
	exec, err := NewExecutor([]Tool{named, broken, patterned}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, tool, args string
		expected         string
	}{
		{"valid", "named", `{"name":"a"}`, "ok"},
		{"missing property", "named", `{}`, `invalid arguments for named: $: missing required property "name"`},
		{"invalid json", "named", `{`, "invalid arguments for named: arguments are not valid JSON: unexpected EOF"},
		{"valid again", "named", `{"name":"b"}`, "ok"},
		{"invalid schema", "broken", `{}`, "invalid arguments for broken: invalid schema: unexpected EOF"},
		{"invalid schema again", "broken", `{}`, "invalid arguments for broken: invalid schema: unexpected EOF"},
		{"invalid json before schema", "broken", `x`, "invalid arguments for broken: arguments are not valid JSON: invalid character 'x' looking for beginning of value"},
		{"pattern", "patterned", `{"word":"abc","list":["x1","y2"]}`, "ok"},
		{"pattern mismatch", "patterned", `{"word":"ABC"}`, `invalid arguments for patterned: $.word: does not match pattern "^[a-z]+$"`},
		{"nested pattern mismatch", "patterned", `{"list":["x","z"]}`, `invalid arguments for patterned: $.list[1]: does not match any allowed schema ($.list[1]: does not match pattern "^x")`},
		{"invalid pattern ignored", "patterned", `{"any":"("}`, "ok"},
	}
	env := BatchEnv{
		Commit: func(context.Context, Fact) (string, error) { return "s", nil },
		Emit:   func(Event) {},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			call := ai.ToolCall{ID: "c", Name: tt.tool, Args: json.RawMessage(tt.args)}
			msg := ai.Message{Role: ai.RoleAssistant, Content: []ai.Part{{Type: ai.PartToolCall, ToolCall: &call}}}
			it, _, err := exec.RunBatch(t.Context(), *NewBatch(msg, "a"), env)
			if err != nil || len(it.Results) != 1 {
				t.Fatalf("RunBatch = %+v, %v", it, err)
			}
			if got := it.Results[0].Text(); got != tt.expected {
				t.Errorf("result = %q, want %q", got, tt.expected)
			}
		})
	}
}

func TestAnnotations(t *testing.T) {
	if !(Annotations{}).MayDestroy() || !(Annotations{}).OpenWorldHint() {
		t.Error("unannotated tools must default to MCP hints")
	}
	if (Annotations{ReadOnly: true}).MayDestroy() || (Annotations{Idempotent: true}).MayDestroy() {
		t.Error("annotated non-destructive tool reported as destructive")
	}
}

// Standalone loop test: fake hooks and an in-memory commit log.

type funcTool struct {
	spec ToolSpec
	fn   func(ctx context.Context, args json.RawMessage) Result
}

func (t funcTool) Spec() ToolSpec { return t.spec }

func (t funcTool) Call(ctx context.Context, args json.RawMessage) Result { return t.fn(ctx, args) }

type hooks struct {
	model   ModelFunc
	settles int
}

func (h *hooks) PrepareModel(context.Context, error) (Prepared, error) {
	return Prepared{Request: ai.ChatRequest{}, Model: h.model}, nil
}

func (h *hooks) AfterIteration(context.Context, Iteration) (Control, error) { return Control{}, nil }

func (h *hooks) BeforeSettle(context.Context) (Control, error) {
	h.settles++
	return Control{}, nil
}

func TestStepFrom(t *testing.T) {
	if got := StepFrom(t.Context()); got != (StepInfo{}) {
		t.Errorf("StepFrom outside a call = %+v, want zero", got)
	}
	info := StepInfo{StepID: "s1", CallID: "c1", Purpose: "compact"}
	if got := StepFrom(WithStep(t.Context(), info)); got != info {
		t.Errorf("StepFrom(WithStep(%+v)) = %+v", info, got)
	}
}

func TestLoopStandalone(t *testing.T) {
	m := aitest.Script(aitest.Calls("", aitest.Call("c1", "add", `{"a":1}`)), aitest.Reply("two"))
	m.ByCall = true // the hooks send an empty request every time
	h := &hooks{model: m.Stream}
	add := funcTool{spec: ToolSpec{Name: "add"}, fn: func(ctx context.Context, args json.RawMessage) Result {
		if StepFrom(ctx).CallID != "c1" || StepFrom(ctx).StepID != "s2" {
			return ErrorResult("bad step info")
		}
		return TextResult("2")
	}}
	gate := NamedGate{Name: "g", Fn: func(ctx context.Context, c Call) Verdict {
		return Verdict{Args: json.RawMessage(`{"a":2}`)}
	}}
	var facts []Fact
	var started json.RawMessage
	exec, err := NewExecutor([]Tool{add}, []NamedGate{gate}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var events []EventKind
	loop := Loop{
		Exec:  exec,
		Hooks: h,
		Commit: func(ctx context.Context, f Fact) (string, error) {
			facts = append(facts, f)
			if f.Kind == FactToolStarted {
				started = f.Args
			}
			return "s" + string(rune('0'+len(facts))), nil
		},
		Emit: func(e Event) { events = append(events, e.Kind) },
	}
	out, err := loop.Run(context.Background(), Start{})
	if err != nil || out.Status != StatusSettled || out.Reason != ReasonStop {
		t.Fatalf("out = %+v, %v", out, err)
	}
	letters := map[FactKind]string{FactAssistant: "A", FactToolStarted: "S", FactToolResult: "R", FactSuspend: "P"}
	var kinds []string
	for _, f := range facts {
		kinds = append(kinds, letters[f.Kind])
	}
	result := facts[2].Message.Text()
	if strings.Join(kinds, "") != "ASRA" || result != "2" || string(started) != `{"a":2}` || h.settles != 1 {
		t.Fatalf("facts = %v result=%q started=%s", kinds, result, started)
	}
	if events[0] != IterationStart {
		t.Fatalf("events = %v", events)
	}
}

func TestIsAmbiguous(t *testing.T) {
	tests := []struct {
		name     string
		result   Result
		expected bool
	}{
		{"ambiguous result", AmbiguousResult(), true},
		{"outcome unknown error", ResultFromError(fmt.Errorf("charge: %w", ErrOutcomeUnknown)), true},
		{"plain error", ResultFromError(errors.New("boom")), false},
		{"error result", ErrorResult("boom"), false},
		{"mark without error", Result{Detail: json.RawMessage(`{"outcome":"unknown"}`)}, false},
		{"other detail", Result{IsError: true, Detail: json.RawMessage(`{"outcome":"done"}`)}, false},
	}
	for _, tt := range tests {
		if got := IsAmbiguous(tt.result); got != tt.expected {
			t.Errorf("%s: IsAmbiguous = %v", tt.name, got)
		}
	}
}

func TestIsAborted(t *testing.T) {
	tests := []struct {
		name     string
		result   Result
		expected bool
	}{
		{"aborted result", AbortedResult(), true},
		{"ambiguous result", AmbiguousResult(), false},
		{"error result", ErrorResult("aborted: the tool call was cancelled"), false},
		{"mark without error", Result{Detail: json.RawMessage(`{"outcome":"aborted"}`)}, false},
	}
	for _, tt := range tests {
		if got := IsAborted(tt.result); got != tt.expected {
			t.Errorf("%s: IsAborted = %v", tt.name, got)
		}
	}
}
