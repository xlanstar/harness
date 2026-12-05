package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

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
		{name: "string", args: `{"e":"1"}`, isValid: true},
		{name: "string equal after unescaping", args: `{"e":"\u00e9<"}`, isValid: true},
		{name: "bool", args: `{"e":true}`, isValid: true},
		{name: "number by value", args: `{"e":2.0}`, isValid: true},
		{name: "null", args: `{"e":null}`, isValid: true},
		{name: "array", args: `{"e":["x"]}`, isValid: true},
		{name: "object", args: `{"e":{"k":"v"}}`, isValid: true},
		{name: "number is not its string", args: `{"e":1}`},
		{name: "string is not the bool", args: `{"e":"true"}`},
		{name: "other bool", args: `{"e":false}`},
		{name: "const", args: `{"c":false}`, isValid: true},
		{name: "const other bool", args: `{"c":true}`},
		{name: "const string", args: `{"c":"false"}`},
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

func TestValidateArgs_emptySchema(t *testing.T) {
	tests := []struct {
		name     string
		args     string
		expected string
	}{
		{name: "empty args", args: ``},
		{name: "whitespace args", args: " \n\t"},
		{name: "object", args: `{}`},
		{name: "surrounding whitespace", args: " {} \n"},
		{name: "null", args: `null`},
		{name: "number", args: `-0.5e3`},
		{name: "string", args: `"s"`},
		{name: "nested", args: `[1,{"a":null}]`},
		{name: "closing bracket after value", args: `{}}`},
		{name: "closing square bracket after value", args: `{}]`},
		{name: "truncated", args: `{`, expected: "arguments are not valid json: unexpected EOF"},
		{name: "second value", args: `{} {}`, expected: "arguments are not valid json: trailing data"},
		{name: "second number", args: `1 2`, expected: "arguments are not valid json: trailing data"},
		{name: "leading zero", args: `01`, expected: "arguments are not valid json: trailing data"},
		{name: "garbage after value", args: `{} x`, expected: "arguments are not valid json: trailing data"},
		{
			name:     "bare word",
			args:     `x`,
			expected: "arguments are not valid json: invalid character 'x' looking for beginning of value",
		},
		{
			name:     "unquoted key",
			args:     `{bad json}`,
			expected: "arguments are not valid json: invalid character 'b' looking for beginning of object key string",
		},
		{
			name:     "trailing comma",
			args:     `[1,]`,
			expected: "arguments are not valid json: invalid character ']' looking for beginning of value",
		},
		{
			name:     "invalid escape",
			args:     `"\x"`,
			expected: "arguments are not valid json: invalid escape sequence `\\x` in string",
		},
		{name: "truncated literal", args: `nul`, expected: "arguments are not valid json: unexpected EOF"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateArgs(nil, json.RawMessage(tt.args))
			got := ""
			if err != nil {
				got = err.Error()
			}
			if got != tt.expected {
				t.Errorf("ValidateArgs(nil, %q) = %q, want %q", tt.args, got, tt.expected)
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
		{name: "valid", tool: "named", args: `{"name":"a"}`, expected: "ok"},
		{
			name:     "missing property",
			tool:     "named",
			args:     `{}`,
			expected: `invalid arguments for named: $: missing required property "name"`,
		},
		{
			name:     "invalid json",
			tool:     "named",
			args:     `{`,
			expected: "invalid arguments for named: arguments are not valid json: unexpected EOF",
		},
		{name: "valid again", tool: "named", args: `{"name":"b"}`, expected: "ok"},
		{
			name:     "invalid schema",
			tool:     "broken",
			args:     `{}`,
			expected: "invalid arguments for broken: invalid schema: unexpected EOF",
		},
		{
			name:     "invalid schema again",
			tool:     "broken",
			args:     `{}`,
			expected: "invalid arguments for broken: invalid schema: unexpected EOF",
		},
		{
			name: "invalid json before schema",
			tool: "broken",
			args: `x`,
			expected: "invalid arguments for broken: arguments are not valid json: " +
				"invalid character 'x' looking for beginning of value",
		},
		{name: "pattern", tool: "patterned", args: `{"word":"abc","list":["x1","y2"]}`, expected: "ok"},
		{
			name:     "pattern mismatch",
			tool:     "patterned",
			args:     `{"word":"ABC"}`,
			expected: `invalid arguments for patterned: $.word: does not match pattern "^[a-z]+$"`,
		},
		{
			name: "nested pattern mismatch",
			tool: "patterned",
			args: `{"list":["x","z"]}`,
			expected: `invalid arguments for patterned: $.list[1]: does not match any allowed schema ` +
				`($.list[1]: does not match pattern "^x")`,
		},
		{name: "invalid pattern ignored", tool: "patterned", args: `{"any":"("}`, expected: "ok"},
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

// TestExecutor_RunBatch_fallback pins that only names no tool is registered
// under reach ExecutorOptions.Fallback, through the gates, ToolStarted,
// WrapTool and events like any call, batch or nested, and that a recovered
// call follows FallbackSpec.Replay.
func TestExecutor_RunBatch_fallback(t *testing.T) {
	var trace eventLog // Text: what each layer saw, in order
	seen := func(format string, args ...any) { trace.emit(Event{Text: fmt.Sprintf(format, args...)}) }
	noop := func(context.Context, json.RawMessage) Result { return TextResult("ok") }
	tools := []Tool{
		funcTool{spec: ToolSpec{Name: "inactive"}, fn: noop},
		funcTool{spec: ToolSpec{Name: "hidden", Exposure: ExposureHidden}, fn: noop},
		funcTool{spec: ToolSpec{Name: "outer"}, fn: func(ctx context.Context, args json.RawMessage) Result {
			var in struct{ Call string }
			_ = json.Unmarshal(args, &in)
			var callable []string
			for _, spec := range CallableTools(ctx) {
				callable = append(callable, spec.Name)
			}
			nested := ExecuteTool(ctx, in.Call, json.RawMessage(`{"x":1}`))
			return TextResult(fmt.Sprintf("%s | callable %s", nested.Text(), strings.Join(callable, ",")))
		}},
	}
	gate := NamedGate{Name: "g", Fn: func(_ context.Context, call Call) Verdict {
		seen("gate %s/%s", call.Name, call.Spec.Name)
		if string(call.Args) == `{"x":"drop"}` {
			return Verdict{Args: json.RawMessage(`{}`)}
		}
		return Allow()
	}}
	wrap := func(next ToolFunc) ToolFunc {
		return func(ctx context.Context, call Call) Result {
			seen("wrap %s", call.Name)
			return next(ctx, call)
		}
	}
	fallback := func(_ context.Context, call Call) Result {
		seen("fallback %s", call.Name)
		return TextResult(fmt.Sprintf("fallback %s/%s %s", call.Name, call.Spec.Name, call.Args))
	}
	call := func(name, args string) ai.ToolCall {
		return ai.ToolCall{ID: "c", Name: name, Args: json.RawMessage(args)}
	}
	tests := []struct {
		name              string
		isWithoutFallback bool
		replay            Replay // of FallbackSpec
		call              BatchCall
		// expected
		facts  string // S: ToolStarted, R: tool result
		result string
		trace  []string
		events []string
	}{
		{
			name:   "unregistered name",
			call:   BatchCall{Call: call("remote", `{"x":1}`)},
			facts:  "S R",
			result: `fallback remote/remote {"x":1}`,
			trace:  []string{"gate remote/remote", "wrap remote", "fallback remote"},
			events: []string{"tool_start remote", "tool_done remote"},
		},
		{
			name:   "arguments checked against FallbackSpec.Schema",
			call:   BatchCall{Call: call("remote", `{}`)},
			facts:  "R",
			result: `invalid arguments for remote: $: missing required property "x"`,
			events: []string{"tool_done remote"},
		},
		{
			name:   "arguments a gate rewrote checked against FallbackSpec.Schema",
			call:   BatchCall{Call: call("other", `{"x":"drop"}`)},
			facts:  "R",
			result: `invalid arguments for other after gate g: $: missing required property "x"`,
			trace:  []string{"gate other/other"},
			events: []string{"tool_done other"},
		},
		{
			name:   "inactive registered tool",
			call:   BatchCall{Call: call("inactive", `{}`)},
			facts:  "R",
			result: "unknown tool: inactive",
			events: []string{"tool_done inactive"},
		},
		{
			name:   "hidden registered tool",
			call:   BatchCall{Call: call("hidden", `{}`)},
			facts:  "R",
			result: "unknown tool: hidden",
			events: []string{"tool_done hidden"},
		},
		{
			name:   "recovered started call with ReplaySafe",
			replay: ReplaySafe,
			call:   BatchCall{Call: call("remote", `{"x":1}`), Status: CallStarted, StartedID: "s-old"},
			facts:  "R",
			result: `fallback remote/remote {"x":1}`,
			trace:  []string{"wrap remote", "fallback remote"},
			events: []string{"tool_start remote", "tool_done remote"},
		},
		{
			name:   "recovered started call with ReplayNever",
			call:   BatchCall{Call: call("remote", `{"x":1}`), Status: CallStarted, StartedID: "s-old"},
			facts:  "R",
			result: AmbiguousResult().Text(),
			events: []string{"tool_done remote"},
		},
		{
			name:   "nested call",
			call:   BatchCall{Call: call("outer", `{"call":"remote"}`)},
			facts:  "S R",
			result: `fallback remote/remote {"x":1} | callable inactive,outer`,
			trace:  []string{"gate outer/outer", "wrap outer", "gate remote/remote", "wrap remote", "fallback remote"},
			events: []string{"tool_start outer", "tool_start remote", "tool_done remote", "tool_done outer"},
		},
		{
			name:   "nested call to a hidden tool",
			call:   BatchCall{Call: call("outer", `{"call":"hidden"}`)},
			facts:  "S R",
			result: "unknown tool: hidden | callable inactive,outer",
			trace:  []string{"gate outer/outer", "wrap outer"},
			events: []string{"tool_start outer", "tool_done hidden", "tool_done outer"},
		},
		{
			name:              "without fallback",
			isWithoutFallback: true,
			call:              BatchCall{Call: call("remote", `{"x":1}`)},
			facts:             "R",
			result:            "unknown tool: remote",
			events:            []string{"tool_done remote"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := ExecutorOptions{
				Fallback: fallback,
				FallbackSpec: ToolSpec{
					Name:     "ignored",
					Schema:   json.RawMessage(`{"required":["x"]}`),
					Exposure: ExposureHidden,
					Replay:   tt.replay,
				},
			}
			if tt.isWithoutFallback {
				opts = ExecutorOptions{}
			}
			exec, err := NewExecutorWith(tools, []NamedGate{gate}, []ToolMiddleware{wrap}, opts)
			if err != nil {
				t.Fatal(err)
			}
			trace = eventLog{}
			var events eventLog
			var facts []string
			env := BatchEnv{
				Commit: func(_ context.Context, f Fact) (string, error) {
					facts = append(facts, strings.TrimSuffix(startedOrResult(f), "0"))
					return fmt.Sprint("s", len(facts)), nil
				},
				Emit:   events.emit,
				Active: func(name string) bool { return name != "inactive" },
			}
			parts := []ai.Part{{Type: ai.PartToolCall, ToolCall: &tt.call.Call}}
			batch := Batch{
				Assistant:   ai.Message{Role: ai.RoleAssistant, Content: parts},
				AssistantID: "a",
				Calls:       []BatchCall{tt.call},
			}

			it, _, err := exec.RunBatch(t.Context(), batch, env)

			if err != nil || len(it.Results) != 1 {
				t.Fatalf("RunBatch = %+v, %v", it, err)
			}
			if got := it.Results[0].Text(); got != tt.result {
				t.Errorf("result = %q, want %q", got, tt.result)
			}
			if got := strings.Join(facts, " "); got != tt.facts {
				t.Errorf("facts = %q, want %q", got, tt.facts)
			}
			var layers []string
			for _, e := range trace.events {
				layers = append(layers, e.Text)
			}
			if !slices.Equal(layers, tt.trace) {
				t.Errorf("layers saw %q, want %q", layers, tt.trace)
			}
			var kinds []string
			for _, e := range events.events {
				kinds = append(kinds, fmt.Sprintf("%s %s", e.Kind, e.Tool))
			}
			if !slices.Equal(kinds, tt.events) {
				t.Errorf("events = %q, want %q", kinds, tt.events)
			}
		})
	}
}

// rejectingValidator rejects arguments that contain "bad" and panics on
// those that contain "panic". It records what it checked.
type rejectingValidator struct{ checked *eventLog }

func (v rejectingValidator) Validate(spec ToolSpec, args json.RawMessage) error {
	v.checked.emit(Event{Text: spec.Name + " " + string(args)})
	switch {
	case strings.Contains(string(args), "panic"):
		panic("boom")
	case strings.Contains(string(args), "bad"):
		return errors.New("rejected")
	}
	return nil
}

// TestExecutor_RunBatch_argsValidator pins that ExecutorOptions.Validator
// replaces the schema check of batch, nested and fallback calls, including
// after a gate rewrites the arguments, and that nil keeps the built-in one.
func TestExecutor_RunBatch_argsValidator(t *testing.T) {
	noop := func(context.Context, json.RawMessage) Result { return TextResult("ok") }
	tools := []Tool{
		funcTool{spec: ToolSpec{Name: "named", Schema: json.RawMessage(`{"required":["name"]}`)}, fn: noop},
		funcTool{spec: ToolSpec{Name: "outer"}, fn: func(ctx context.Context, _ json.RawMessage) Result {
			return ExecuteTool(ctx, "named", json.RawMessage(`{"bad":1}`))
		}},
	}
	gate := NamedGate{Name: "g", Fn: func(_ context.Context, call Call) Verdict {
		if string(call.Args) == `{"rewrite":1}` {
			return Verdict{Args: json.RawMessage(`{"bad":1}`)}
		}
		return Allow()
	}}
	fallback := func(_ context.Context, call Call) Result { return TextResult("fallback " + call.Name) }
	tests := []struct {
		name        string
		isBuiltIn   bool
		tool, args  string
		expected    string
		validations []string // spec name and arguments the validator checked
	}{
		{name: "schema not checked", tool: "named", args: `{}`, expected: "ok", validations: []string{"named {}"}},
		{
			name:        "rejected",
			tool:        "named",
			args:        `{"bad":1}`,
			expected:    "invalid arguments for named: rejected",
			validations: []string{`named {"bad":1}`},
		},
		{
			name:        "rejected after a gate rewrite",
			tool:        "named",
			args:        `{"rewrite":1}`,
			expected:    "invalid arguments for named after gate g: rejected",
			validations: []string{`named {"rewrite":1}`, `named {"bad":1}`},
		},
		{
			name:        "nested call rejected",
			tool:        "outer",
			args:        `{}`,
			expected:    "invalid arguments for named: rejected",
			validations: []string{"outer {}", `named {"bad":1}`},
		},
		{name: "fallback call", tool: "remote", args: `{}`, expected: "fallback remote", validations: []string{"remote {}"}},
		{
			name:        "panic",
			tool:        "named",
			args:        `{"panic":1}`,
			expected:    "invalid arguments for named: validator panicked: boom",
			validations: []string{`named {"panic":1}`},
		},
		{
			name:      "nil keeps the built-in validator",
			isBuiltIn: true,
			tool:      "named",
			args:      `{}`,
			expected:  `invalid arguments for named: $: missing required property "name"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var checked eventLog
			opts := ExecutorOptions{Fallback: fallback, Validator: rejectingValidator{checked: &checked}}
			if tt.isBuiltIn {
				opts.Validator = nil
			}
			exec, err := NewExecutorWith(tools, []NamedGate{gate}, nil, opts)
			if err != nil {
				t.Fatal(err)
			}
			call := ai.ToolCall{ID: "c", Name: tt.tool, Args: json.RawMessage(tt.args)}
			msg := ai.Message{Role: ai.RoleAssistant, Content: []ai.Part{{Type: ai.PartToolCall, ToolCall: &call}}}
			env := BatchEnv{
				Commit: func(context.Context, Fact) (string, error) { return "s", nil },
				Emit:   func(Event) {},
			}

			it, _, err := exec.RunBatch(t.Context(), *NewBatch(msg, "a"), env)

			if err != nil || len(it.Results) != 1 {
				t.Fatalf("RunBatch = %+v, %v", it, err)
			}
			if got := it.Results[0].Text(); got != tt.expected {
				t.Errorf("result = %q, want %q", got, tt.expected)
			}
			var validations []string
			for _, e := range checked.events {
				validations = append(validations, e.Text)
			}
			if !slices.Equal(validations, tt.validations) {
				t.Errorf("validator checked %q, want %q", validations, tt.validations)
			}
		})
	}
}

// TestExecutor_RunBatch_index pins that each fact of a call and the
// StepInfo its tool sees carry the call's position in the assistant
// message, whatever the call IDs (all "c" here), the order calls run in, or
// how much of the batch is left.
func TestExecutor_RunBatch_index(t *testing.T) {
	probe := func(ctx context.Context, _ json.RawMessage) Result {
		step := StepFrom(ctx)
		return TextResult(fmt.Sprintf("%s@%d", step.CallID, step.Index))
	}
	var cancelRun context.CancelFunc
	tools := []Tool{
		funcTool{
			spec: ToolSpec{Name: "parallel", Annotations: Annotations{ReadOnly: true}, Replay: ReplaySafe},
			fn:   probe,
		},
		funcTool{spec: ToolSpec{Name: "sequential"}, fn: probe},
		funcTool{spec: ToolSpec{Name: "named", Schema: json.RawMessage(`{"required":["name"]}`)}, fn: probe},
		funcTool{spec: ToolSpec{Name: "outer"}, fn: func(ctx context.Context, _ json.RawMessage) Result {
			return ExecuteTool(ctx, "sequential", nil)
		}},
		funcTool{spec: ToolSpec{Name: "cancel"}, fn: func(context.Context, json.RawMessage) Result {
			cancelRun()
			return TextResult("cancelled")
		}},
	}
	gate := NamedGate{Name: "g", Fn: func(_ context.Context, call Call) Verdict {
		switch string(call.Args) {
		case `{"block":true}`:
			return Block("blocked")
		case `{"suspend":true}`:
			return Verdict{Suspend: &Suspend{Reason: "wait"}}
		}
		return Allow()
	}}
	exec, err := NewExecutor(tools, []NamedGate{gate}, nil)
	if err != nil {
		t.Fatal(err)
	}
	call := func(name, args string) ai.ToolCall {
		return ai.ToolCall{ID: "c", Name: name, Args: json.RawMessage(args)}
	}
	aborted, ambiguous := AbortedResult().Text(), AmbiguousResult().Text()
	tests := []struct {
		name  string
		calls []BatchCall
		// expected
		facts   string // S: ToolStarted, R: tool result, P: Suspend; each followed by its Index
		results []string
	}{
		{
			name: "parallel",
			calls: []BatchCall{
				{Call: call("parallel", `{}`)},
				{Call: call("parallel", `{}`)},
				{Call: call("parallel", `{}`)},
			},
			facts:   "S0 S1 S2 R0 R1 R2",
			results: []string{"c@0", "c@1", "c@2"},
		},
		{
			name: "sequential",
			calls: []BatchCall{
				{Call: call("sequential", `{}`)},
				{Call: call("parallel", `{}`)},
				{Call: call("sequential", `{}`)},
			},
			facts:   "S0 R0 S1 R1 S2 R2",
			results: []string{"c@0", "c@1", "c@2"},
		},
		{
			name: "decided without running",
			calls: []BatchCall{
				{Call: call("unknown", `{}`)},
				{Call: call("named", `{}`)},
				{Call: call("parallel", `{"block":true}`)},
				{Call: call("parallel", `{}`)},
			},
			facts: "R0 R1 R2 S3 R3",
			results: []string{
				"unknown tool: unknown",
				`invalid arguments for named: $: missing required property "name"`,
				"blocked",
				"c@3",
			},
		},
		{
			name: "suspended by a gate",
			calls: []BatchCall{
				{Call: call("parallel", `{"suspend":true}`)},
				{Call: call("parallel", `{}`)},
			},
			facts:   "P0 S1 R1",
			results: []string{"c@1"},
		},
		{
			name: "aborted",
			calls: []BatchCall{
				{Call: call("cancel", `{}`)},
				{Call: call("sequential", `{}`)},
				{Call: call("parallel", `{}`)},
			},
			facts:   "S0 R0 R1 R2",
			results: []string{"cancelled", aborted, aborted},
		},
		{
			name: "nested call keeps the index of its caller",
			calls: []BatchCall{
				{Call: call("parallel", `{}`)},
				{Call: call("outer", `{}`)},
			},
			facts:   "S0 R0 S1 R1",
			results: []string{"c@0", "c/1@1"},
		},
		{
			name: "resumed",
			calls: []BatchCall{
				{
					Call:   call("parallel", `{}`),
					Status: CallDone,
					Result: &ToolResult{CallID: "c", Name: "parallel", Result: TextResult("earlier")},
				},
				{Call: call("parallel", `{"suspend":true}`), Status: CallSuspended, Layer: "g"},
				{Call: call("parallel", `{}`), Status: CallResumed, Layer: LayerTool, Payload: json.RawMessage(`"p"`)},
				{Call: call("parallel", `{}`), Status: CallStarted, StartedID: "s-old"},
				{Call: call("sequential", `{}`), Status: CallStarted, StartedID: "s-old"},
				{Call: call("parallel", `{}`)},
			},
			facts:   "S2 S5 R2 R3 R4 R5",
			results: []string{"earlier", "c@2", "c@3", ambiguous, "c@5"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cancelRun = cancel
			var parts []ai.Part
			for _, bc := range tt.calls {
				parts = append(parts, ai.Part{Type: ai.PartToolCall, ToolCall: &bc.Call})
			}
			batch := Batch{
				Assistant:   ai.Message{Role: ai.RoleAssistant, Content: parts},
				AssistantID: "a",
				Calls:       tt.calls,
			}
			letters := map[FactKind]string{FactToolStarted: "S", FactToolResult: "R", FactSuspend: "P"}
			var facts []string
			env := BatchEnv{
				Commit: func(_ context.Context, f Fact) (string, error) {
					facts = append(facts, fmt.Sprint(letters[f.Kind], f.Index))
					return fmt.Sprint("s", len(facts)), nil
				},
				Emit: func(Event) {},
			}

			it, _, err := exec.RunBatch(ctx, batch, env)
			if err != nil {
				t.Fatalf("RunBatch: %v", err)
			}
			if got := strings.Join(facts, " "); got != tt.facts {
				t.Errorf("facts = %q, want %q", got, tt.facts)
			}
			var results []string
			for _, r := range it.Results {
				results = append(results, r.Text())
			}
			if !slices.Equal(results, tt.results) {
				t.Errorf("results = %q, want %q", results, tt.results)
			}
		})
	}
}

// TestExecutor_RunBatch_started pins that ready calls record ToolStarted in
// their original order, with or without MaxParallel, and that ctx is checked
// before each record whether or not there is a limit: cancelling it in the
// Commit of the first ToolStarted lets that call run, and leaves the others
// unrecorded with aborted results.
func TestExecutor_RunBatch_started(t *testing.T) {
	probe := func(ctx context.Context, _ json.RawMessage) Result {
		return TextResult(fmt.Sprint("ran@", StepFrom(ctx).Index))
	}
	tools := []Tool{
		funcTool{spec: ToolSpec{Name: "parallel", Parallel: true}, fn: probe},
		funcTool{spec: ToolSpec{Name: "sequential"}, fn: probe},
	}
	exec, err := NewExecutor(tools, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	aborted := AbortedResult().Text()
	ran := []string{"ran@0", "ran@1", "ran@2", "ran@3"}
	firstRan := []string{"ran@0", aborted, aborted, aborted}
	tests := []struct {
		name        string
		tool        string
		maxParallel int
		isCancelled bool // in the Commit of the first ToolStarted
		// expected
		facts   string // S: ToolStarted, R: tool result; each followed by its Index
		results []string
	}{
		{name: "parallel unlimited", tool: "parallel", facts: "S0 S1 S2 S3 R0 R1 R2 R3", results: ran},
		{
			name:        "parallel limited",
			tool:        "parallel",
			maxParallel: 2,
			facts:       "S0 S1 S2 S3 R0 R1 R2 R3",
			results:     ran,
		},
		{name: "sequential", tool: "sequential", facts: "S0 R0 S1 R1 S2 R2 S3 R3", results: ran},
		{
			name:        "parallel unlimited cancelled",
			tool:        "parallel",
			isCancelled: true,
			facts:       "S0 R0 R1 R2 R3",
			results:     firstRan,
		},
		{
			name:        "parallel limited cancelled",
			tool:        "parallel",
			maxParallel: 2,
			isCancelled: true,
			facts:       "S0 R0 R1 R2 R3",
			results:     firstRan,
		},
		{
			name:        "sequential cancelled",
			tool:        "sequential",
			isCancelled: true,
			facts:       "S0 R0 R1 R2 R3",
			results:     firstRan,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var facts []string
			env := BatchEnv{
				Commit: func(_ context.Context, f Fact) (string, error) {
					facts = append(facts, startedOrResult(f))
					if tt.isCancelled && f.Kind == FactToolStarted && f.Index == 0 {
						cancel()
					}
					return fmt.Sprint("s", len(facts)), nil
				},
				Emit:        func(Event) {},
				MaxParallel: tt.maxParallel,
			}

			it, isAborted, err := exec.RunBatch(ctx, toolBatch(tt.tool, 4), env)
			if err != nil {
				t.Fatalf("RunBatch: %v", err)
			}
			if isAborted != tt.isCancelled {
				t.Errorf("isAborted = %v, want %v", isAborted, tt.isCancelled)
			}
			if got := strings.Join(facts, " "); got != tt.facts {
				t.Errorf("facts = %q, want %q", got, tt.facts)
			}
			if got := resultTexts(it); !slices.Equal(got, tt.results) {
				t.Errorf("results = %q, want %q", got, tt.results)
			}
		})
	}
}

// TestExecutor_RunBatch_queued pins that a parallel call waiting for a slot
// of MaxParallel has no ToolStarted: it records one when the slot frees, and
// none if ctx is cancelled while it waits.
func TestExecutor_RunBatch_queued(t *testing.T) {
	tests := []struct {
		name                   string
		isCancelledWhileQueued bool
		// expected
		facts   string // S: ToolStarted, R: tool result; each followed by its Index
		results []string
	}{
		{name: "slot frees", facts: "S0 S1 R0 R1", results: []string{"ran@0", "ran@1"}},
		{
			name:                   "cancelled while queued",
			isCancelledWhileQueued: true,
			facts:                  "S0 R0 R1",
			results:                []string{"ran@0", AbortedResult().Text()},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				holdFirst := funcTool{
					spec: ToolSpec{Name: "parallel", Parallel: true},
					fn: func(ctx context.Context, _ json.RawMessage) Result {
						index := StepFrom(ctx).Index
						if index == 0 {
							<-release
						}
						return TextResult(fmt.Sprint("ran@", index))
					},
				}
				exec, err := NewExecutor([]Tool{holdFirst}, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var mu sync.Mutex
				var facts []string
				factsSoFar := func() string {
					mu.Lock()
					defer mu.Unlock()
					return strings.Join(facts, " ")
				}
				env := BatchEnv{
					Commit: func(_ context.Context, f Fact) (string, error) {
						mu.Lock()
						defer mu.Unlock()
						facts = append(facts, startedOrResult(f))
						return fmt.Sprint("s", len(facts)), nil
					},
					Emit:        func(Event) {},
					MaxParallel: 1,
				}

				var it Iteration
				var runErr error
				done := make(chan struct{})
				go func() {
					defer close(done)
					it, _, runErr = exec.RunBatch(ctx, toolBatch("parallel", 2), env)
				}()
				synctest.Wait()
				if got := factsSoFar(); got != "S0" {
					t.Errorf("facts while call 0 holds the only slot = %q, want %q", got, "S0")
				}
				if tt.isCancelledWhileQueued {
					cancel()
					synctest.Wait()
				}
				close(release)
				<-done

				if runErr != nil {
					t.Fatalf("RunBatch: %v", runErr)
				}
				if got := factsSoFar(); got != tt.facts {
					t.Errorf("facts = %q, want %q", got, tt.facts)
				}
				if got := resultTexts(it); !slices.Equal(got, tt.results) {
					t.Errorf("results = %q, want %q", got, tt.results)
				}
			})
		})
	}
}

// toolBatch returns a fresh batch of n calls of the named tool.
func toolBatch(name string, n int) Batch {
	var parts []ai.Part
	for range n {
		call := &ai.ToolCall{ID: "c", Name: name, Args: json.RawMessage(`{}`)}
		parts = append(parts, ai.Part{Type: ai.PartToolCall, ToolCall: call})
	}
	return *NewBatch(ai.Message{Role: ai.RoleAssistant, Content: parts}, "a")
}

// startedOrResult writes a ToolStarted as S and a tool result as R, followed
// by the call's Index.
func startedOrResult(f Fact) string {
	if f.Kind == FactToolStarted {
		return fmt.Sprint("S", f.Index)
	}
	return fmt.Sprint("R", f.Index)
}

func resultTexts(it Iteration) []string {
	var texts []string
	for _, r := range it.Results {
		texts = append(texts, r.Text())
	}
	return texts
}

func TestAnnotations(t *testing.T) {
	if !(Annotations{}).MayDestroy() || !(Annotations{}).IsOpenWorld() {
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
	model           ModelFunc
	afterIterations int
	settles         int
}

func (h *hooks) PrepareModel(context.Context, error) (Prepared, error) {
	return Prepared{Request: ai.ChatRequest{}, Model: h.model}, nil
}

func (h *hooks) AfterIteration(context.Context, Iteration) (Control, error) {
	h.afterIterations++
	return Control{}, nil
}

func (h *hooks) BeforeSettle(context.Context) (Control, error) {
	h.settles++
	return Control{}, nil
}

func TestStepFrom(t *testing.T) {
	if got := StepFrom(t.Context()); got != (StepInfo{}) {
		t.Errorf("StepFrom outside a call = %+v, want zero", got)
	}
	info := StepInfo{StepID: "s1", CallID: "c1", Index: 2, Purpose: "compact"}
	if got := StepFrom(WithStep(t.Context(), info)); got != info {
		t.Errorf("StepFrom(WithStep(%+v)) = %+v", info, got)
	}
}

// eventLog records the events of a batch, which may come from parallel calls.
type eventLog struct {
	mu     sync.Mutex
	events []Event
}

func (l *eventLog) emit(e Event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, e)
}

func (l *eventLog) ofKind(kind EventKind) []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []Event
	for _, e := range l.events {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// runCalls runs one batch of calls and returns their results.
func runCalls(t *testing.T, exec *Executor, log *eventLog, calls ...BatchCall) []ToolResult {
	t.Helper()
	var parts []ai.Part
	for _, bc := range calls {
		parts = append(parts, ai.Part{Type: ai.PartToolCall, ToolCall: &bc.Call})
	}
	batch := Batch{Assistant: ai.Message{Role: ai.RoleAssistant, Content: parts}, AssistantID: "a", Calls: calls}
	env := BatchEnv{
		Commit: func(context.Context, Fact) (string, error) { return "s", nil },
		Emit:   log.emit,
	}
	it, _, err := exec.RunBatch(t.Context(), batch, env)
	if err != nil || len(it.Results) != len(calls) {
		t.Fatalf("RunBatch = %+v, %v", it, err)
	}
	return it.Results
}

func resumeText(ctx context.Context) string {
	payload, ok := ResumeFrom(ctx)
	if !ok {
		return "none"
	}
	return string(payload)
}

// innerTool reports the step info and Resume payload a nested call sees.
func innerTool() funcTool {
	return funcTool{spec: ToolSpec{Name: "inner"}, fn: func(ctx context.Context, _ json.RawMessage) Result {
		return TextResult(fmt.Sprintf("%+v resume=%s", StepFrom(ctx), resumeText(ctx)))
	}}
}

// TestWithStep_insideToolCall pins that WithStep inside a tool call, as
// session.AuxModel does, replaces only the step info: the call's Resume
// payload, Progress and nested calls still work.
func TestWithStep_insideToolCall(t *testing.T) {
	auxStep := StepInfo{StepID: "aux", Purpose: "summary"}
	outer := funcTool{spec: ToolSpec{Name: "outer"}, fn: func(ctx context.Context, _ json.RawMessage) Result {
		auxCtx := WithStep(ctx, auxStep)
		if got := StepFrom(auxCtx); got != auxStep {
			return ErrorResult(fmt.Sprintf("StepFrom = %+v", got))
		}
		if payload, ok := ResumeFrom(auxCtx); !ok || string(payload) != `"yes"` {
			return ErrorResult(fmt.Sprintf("ResumeFrom = %s, %v", payload, ok))
		}
		if got := len(CallableTools(auxCtx)); got != 2 {
			return ErrorResult(fmt.Sprintf("CallableTools = %d tools", got))
		}
		Progress(auxCtx, TextResult("half"))
		nested := ExecuteTool(auxCtx, "inner", nil)
		return TextResult(fmt.Sprintf("%s | %+v", nested.Text(), StepFrom(ctx)))
	}}
	exec, err := NewExecutor([]Tool{outer, innerTool()}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var log eventLog
	results := runCalls(t, exec, &log, BatchCall{
		Call:   ai.ToolCall{ID: "c1", Name: "outer", Args: json.RawMessage(`{}`)},
		Status: CallResumed, Layer: LayerTool, Payload: json.RawMessage(`"yes"`),
	})
	const expected = "{StepID:aux CallID:c1/1 Index:0 Purpose:} resume=none | {StepID:s CallID:c1 Index:0 Purpose:}"
	if got := results[0].Text(); got != expected {
		t.Errorf("result = %q, want %q", got, expected)
	}
	updates := log.ofKind(EventToolUpdate)
	if len(updates) != 1 || updates[0].Tool != "outer" || updates[0].CallID != "c1" ||
		updates[0].Result.Text() != "half" {
		t.Errorf("updates = %+v", updates)
	}
}

// TestWithStep_outsideToolCall pins that WithStep does not make a call:
// nothing else is read from ctx.
func TestWithStep_outsideToolCall(t *testing.T) {
	ctx := WithStep(t.Context(), StepInfo{StepID: "s1", CallID: "c1"})
	if payload, ok := ResumeFrom(ctx); ok {
		t.Errorf("ResumeFrom = %s, want none", payload)
	}
	if got := CallableTools(ctx); got != nil {
		t.Errorf("CallableTools = %+v, want nil", got)
	}
	if got := ExecuteTool(ctx, "any", nil); !got.IsError || got.Text() != "ExecuteTool called outside a tool call" {
		t.Errorf("ExecuteTool = %+v", got)
	}
	Progress(ctx, TextResult("ignored"))
}

// TestResumeFrom pins that only the layer that suspended sees the payload:
// the gate it names but not the gates after it or the tool, and a resumed
// tool but not its nested calls or their gates.
func TestResumeFrom(t *testing.T) {
	gateLog := &eventLog{}
	gate := func(name string) NamedGate {
		return NamedGate{Name: name, Fn: func(ctx context.Context, call Call) Verdict {
			gateLog.emit(Event{Kind: EventKind(name), CallID: call.ID, Text: resumeText(ctx)})
			return Allow()
		}}
	}
	outer := funcTool{spec: ToolSpec{Name: "outer"}, fn: func(ctx context.Context, _ json.RawMessage) Result {
		nested := ExecuteTool(ctx, "inner", nil)
		return TextResult(fmt.Sprintf("%s | resume=%s", nested.Text(), resumeText(ctx)))
	}}
	exec, err := NewExecutor([]Tool{outer, innerTool()}, []NamedGate{gate("g1"), gate("g2")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, layer string
		expected    string
		gates       []string // "gate call:payload" in order
	}{
		{
			name:     "gate",
			layer:    "g1",
			expected: "{StepID:s CallID:c1/1 Index:0 Purpose:} resume=none | resume=none",
			gates:    []string{`g1 c1:"p"`, "g2 c1:none", "g1 c1/1:none", "g2 c1/1:none"},
		},
		{
			name:     "tool",
			layer:    LayerTool,
			expected: `{StepID:s CallID:c1/1 Index:0 Purpose:} resume=none | resume="p"`,
			gates:    []string{"g1 c1/1:none", "g2 c1/1:none"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gateLog = &eventLog{}
			results := runCalls(t, exec, &eventLog{}, BatchCall{
				Call:   ai.ToolCall{ID: "c1", Name: "outer", Args: json.RawMessage(`{}`)},
				Status: CallResumed, Layer: tt.layer, Payload: json.RawMessage(`"p"`),
			})
			if got := results[0].Text(); got != tt.expected {
				t.Errorf("result = %q, want %q", got, tt.expected)
			}
			var gates []string
			for _, e := range gateLog.events {
				gates = append(gates, fmt.Sprintf("%s %s:%s", e.Kind, e.CallID, e.Text))
			}
			if !slices.Equal(gates, tt.gates) {
				t.Errorf("gates saw %q, want %q", gates, tt.gates)
			}
		})
	}
}

// TestWithEmitter_insideToolCall pins that WithEmitter inside a tool call
// redirects only the events of that ctx, and keeps its step info.
func TestWithEmitter_insideToolCall(t *testing.T) {
	var redirected eventLog
	outer := funcTool{spec: ToolSpec{Name: "outer"}, fn: func(ctx context.Context, _ json.RawMessage) Result {
		emitCtx := WithEmitter(ctx, redirected.emit)
		Progress(emitCtx, TextResult("mine"))
		nested := ExecuteTool(emitCtx, "inner", nil)
		Progress(ctx, TextResult("batch"))
		return TextResult(fmt.Sprintf("%s | %+v", nested.Text(), StepFrom(emitCtx)))
	}}
	exec, err := NewExecutor([]Tool{outer, innerTool()}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var log eventLog
	results := runCalls(t, exec, &log, BatchCall{Call: ai.ToolCall{ID: "c1", Name: "outer", Args: json.RawMessage(`{}`)}})
	const expected = "{StepID:s CallID:c1/1 Index:0 Purpose:} resume=none | {StepID:s CallID:c1 Index:0 Purpose:}"
	if got := results[0].Text(); got != expected {
		t.Errorf("result = %q, want %q", got, expected)
	}
	var kinds []string
	for _, e := range redirected.events {
		kinds = append(kinds, fmt.Sprintf("%s %s<%s", e.Kind, e.CallID, e.ParentCallID))
	}
	if expected := []string{"tool_update c1<", "tool_start c1/1<c1", "tool_done c1/1<c1"}; !slices.Equal(kinds, expected) {
		t.Errorf("redirected events = %q, want %q", kinds, expected)
	}
	if updates := log.ofKind(EventToolUpdate); len(updates) != 1 || updates[0].Result.Text() != "batch" {
		t.Errorf("batch updates = %+v", updates)
	}
	if nested := log.ofKind(EventToolStart); len(nested) != 1 || nested[0].CallID != "c1" {
		t.Errorf("batch tool starts = %+v", nested)
	}
}

// TestExecuteTool_parallelCalls runs parallel calls that share the batch
// ctx and derive their own from it; run with -race.
func TestExecuteTool_parallelCalls(t *testing.T) {
	outer := funcTool{
		spec: ToolSpec{Name: "outer", Annotations: Annotations{ReadOnly: true}},
		fn: func(ctx context.Context, _ json.RawMessage) Result {
			callID := StepFrom(ctx).CallID
			ctx = WithStep(WithEmitter(ctx, func(Event) {}), StepInfo{StepID: "aux-" + callID})
			nested := ExecuteTool(ctx, "inner", nil)
			return TextResult(callID + ": " + nested.Text())
		},
	}
	inner := innerTool()
	inner.spec.Annotations.ReadOnly = true
	exec, err := NewExecutor([]Tool{outer, inner}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var calls []BatchCall
	for i := range 8 {
		calls = append(calls, BatchCall{Call: ai.ToolCall{ID: fmt.Sprint("c", i), Name: "outer", Args: json.RawMessage(`{}`)}})
	}
	for i, r := range runCalls(t, exec, &eventLog{}, calls...) {
		expected := fmt.Sprintf("c%d: {StepID:aux-c%d CallID:c%d/1 Index:0 Purpose:} resume=none", i, i, i)
		if got := r.Text(); got != expected {
			t.Errorf("result %d = %q, want %q", i, got, expected)
		}
	}
}

func TestLoop_Run(t *testing.T) {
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
	if events[0] != EventIterationStart {
		t.Fatalf("events = %v", events)
	}
}

// cancellingModel streams msg and cancels the run at its final chunk: right
// after sending it when isComplete, otherwise instead of sending it, failing
// as a provider does when its call is cancelled.
func cancellingModel(msg ai.Message, cancel context.CancelFunc, isComplete bool) ModelFunc {
	return func(ctx context.Context, _ ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
		return func(yield func(ai.Chunk, error) bool) {
			for chunk, err := range aitest.StreamMessage(ctx, msg) {
				if chunk.StopReason != "" && !isComplete {
					cancel()
					yield(ai.Chunk{}, ctx.Err())
					return
				}
				if !yield(chunk, err) {
					return
				}
			}
			cancel()
		}
	}
}

func TestLoop_Run_cancelledAtFinalChunk(t *testing.T) {
	twoCalls, err := aitest.Calls("", aitest.Call("c1", "add", `{}`), aitest.Call("c2", "add", `{}`))(ai.ChatRequest{})
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name       string
		reply      ai.Message
		isComplete bool
		// expected
		stopReason      ai.StopReason
		facts           string // A: assistant, R: aborted tool result followed by its Index
		isModelDoneSent bool
	}{
		{
			name:            "text reply completed",
			reply:           ai.AssistantText("done"),
			isComplete:      true,
			stopReason:      ai.StopEnd,
			facts:           "A",
			isModelDoneSent: true,
		},
		{
			name:            "tool calls completed",
			reply:           twoCalls,
			isComplete:      true,
			stopReason:      ai.StopToolUse,
			facts:           "AR0R1",
			isModelDoneSent: true,
		},
		{
			name:       "text reply cut short",
			reply:      ai.AssistantText("done"),
			stopReason: ai.StopAborted,
			facts:      "A",
		},
		{
			name:       "tool calls cut short",
			reply:      twoCalls,
			stopReason: ai.StopAborted,
			facts:      "AR0R1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			add := funcTool{spec: ToolSpec{Name: "add"}, fn: func(context.Context, json.RawMessage) Result {
				t.Error("a tool ran after the cancellation")
				return TextResult("2")
			}}
			exec, err := NewExecutor([]Tool{add}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			h := &hooks{model: cancellingModel(tt.reply, cancel, tt.isComplete)}
			var facts []Fact
			isModelDoneSent := false
			loop := Loop{
				Exec:  exec,
				Hooks: h,
				Commit: func(_ context.Context, f Fact) (string, error) {
					facts = append(facts, f)
					return fmt.Sprint("s", len(facts)), nil
				},
				Emit: func(e Event) { isModelDoneSent = isModelDoneSent || e.Kind == EventModelDone },
			}

			out, err := loop.Run(ctx, Start{})

			if err != nil || out.Status != StatusAborted {
				t.Fatalf("Run = %+v, %v; want StatusAborted", out, err)
			}
			var kinds strings.Builder
			for _, f := range facts {
				switch {
				case f.Kind == FactAssistant:
					kinds.WriteString("A")
				case f.Kind == FactToolResult && IsAborted(Result{IsError: f.Message.IsError, Detail: f.Detail}):
					fmt.Fprint(&kinds, "R", f.Index)
				default:
					kinds.WriteString("?")
				}
			}
			if got := kinds.String(); got != tt.facts {
				t.Fatalf("facts = %q, want %q", got, tt.facts)
			}
			if reply := facts[0].Message; reply.StopReason != tt.stopReason || reply.Text() != tt.reply.Text() {
				t.Errorf("reply = %q (stop %q), want %q (stop %q)", reply.Text(), reply.StopReason, tt.reply.Text(), tt.stopReason)
			}
			if isModelDoneSent != tt.isModelDoneSent {
				t.Errorf("EventModelDone sent = %v, want %v", isModelDoneSent, tt.isModelDoneSent)
			}
			// No hook runs after the cancellation.
			if h.afterIterations != 0 || h.settles != 0 {
				t.Errorf("AfterIteration ran %d times, BeforeSettle %d times; want none", h.afterIterations, h.settles)
			}
		})
	}
}

// failingAtCancel streams some text, then cancels the run and ends the
// stream with err, or without an error when err is nil.
func failingAtCancel(err error) func(context.CancelFunc) ModelFunc {
	return func(cancel context.CancelFunc) ModelFunc {
		return func(context.Context, ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
			return func(yield func(ai.Chunk, error) bool) {
				if !yield(ai.Chunk{Type: ai.PartText, Text: "partial"}, nil) {
					return
				}
				cancel()
				if err != nil {
					yield(ai.Chunk{}, err)
				}
			}
		}
	}
}

func TestLoop_Run_abortedErr(t *testing.T) {
	reset := errors.New("connection reset")
	tests := []struct {
		name                 string
		isCancelledBeforeRun bool
		model                func(cancel context.CancelFunc) ModelFunc
		// expected
		err error
	}{
		{name: "model error at cancel", model: failingAtCancel(reset), err: reset},
		{name: "provider returns context canceled", model: failingAtCancel(context.Canceled), err: context.Canceled},
		{name: "stream stops at cancel", model: failingAtCancel(nil), err: ai.ErrIncomplete},
		{
			name: "reply completed before cancel",
			model: func(cancel context.CancelFunc) ModelFunc {
				return cancellingModel(ai.AssistantText("done"), cancel, true)
			},
		},
		{
			name: "cancelled during a tool",
			model: func(context.CancelFunc) ModelFunc {
				m := aitest.Script(aitest.Calls("", aitest.Call("c1", "cancel", `{}`)))
				m.ByCall = true
				return m.Stream
			},
		},
		{
			name:                 "cancelled before the model call",
			isCancelledBeforeRun: true,
			model: func(context.CancelFunc) ModelFunc {
				return aitest.Script(aitest.Reply("never")).Stream
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.isCancelledBeforeRun {
				cancel()
			}
			cancelTool := funcTool{spec: ToolSpec{Name: "cancel"}, fn: func(context.Context, json.RawMessage) Result {
				cancel()
				return TextResult("cancelled")
			}}
			exec, err := NewExecutor([]Tool{cancelTool}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			var facts []Fact
			loop := Loop{
				Exec:  exec,
				Hooks: &hooks{model: tt.model(cancel)},
				Commit: func(_ context.Context, f Fact) (string, error) {
					facts = append(facts, f)
					return fmt.Sprint("s", len(facts)), nil
				},
				Emit: func(Event) {},
			}

			out, err := loop.Run(ctx, Start{})

			if err != nil || out.Status != StatusAborted {
				t.Fatalf("Run = %+v, %v; want StatusAborted", out, err)
			}
			if !errors.Is(out.Err, tt.err) {
				t.Errorf("Outcome.Err = %v, want %v", out.Err, tt.err)
			}
			// The Path records the cancellation, not the model error.
			for _, f := range facts {
				if f.Err != nil {
					t.Errorf("fact %+v recorded error %v", f, f.Err)
				}
				if f.Kind == FactAssistant && f.Message.Text() == "partial" && f.Message.StopReason != ai.StopAborted {
					t.Errorf("partial reply recorded with stop %q, want %q", f.Message.StopReason, ai.StopAborted)
				}
			}
		})
	}
}

func TestIsAmbiguous(t *testing.T) {
	tests := []struct {
		name     string
		result   Result
		expected bool
	}{
		{name: "ambiguous result", result: AmbiguousResult(), expected: true},
		{
			name:     "outcome unknown error",
			result:   ResultFromError(fmt.Errorf("charge: %w", ErrOutcomeUnknown)),
			expected: true,
		},
		{name: "plain error", result: ResultFromError(errors.New("boom"))},
		{name: "error result", result: ErrorResult("boom")},
		{name: "mark without error", result: Result{Detail: json.RawMessage(`{"outcome":"unknown"}`)}},
		{name: "other detail", result: Result{IsError: true, Detail: json.RawMessage(`{"outcome":"done"}`)}},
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
		{name: "aborted result", result: AbortedResult(), expected: true},
		{name: "ambiguous result", result: AmbiguousResult()},
		{name: "error result", result: ErrorResult("aborted: the tool call was cancelled")},
		{name: "mark without error", result: Result{Detail: json.RawMessage(`{"outcome":"aborted"}`)}},
	}
	for _, tt := range tests {
		if got := IsAborted(tt.result); got != tt.expected {
			t.Errorf("%s: IsAborted = %v", tt.name, got)
		}
	}
}

// TestIsPanicked pins that a tool's panic, top-level or nested, keeps the
// text and error flag it always had and gains the mark; no other result
// has it.
func TestIsPanicked(t *testing.T) {
	boom := funcTool{spec: ToolSpec{Name: "boom"}, fn: func(context.Context, json.RawMessage) Result {
		panic("kaboom")
	}}
	var nested Result
	outer := funcTool{spec: ToolSpec{Name: "outer"}, fn: func(ctx context.Context, _ json.RawMessage) Result {
		nested = ExecuteTool(ctx, "boom", nil)
		return TextResult("done")
	}}
	exec, err := NewExecutor([]Tool{boom, outer}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var log eventLog
	results := runCalls(t, exec, &log,
		BatchCall{Call: ai.ToolCall{ID: "c1", Name: "boom", Args: json.RawMessage(`{}`)}},
		BatchCall{Call: ai.ToolCall{ID: "c2", Name: "outer", Args: json.RawMessage(`{}`)}},
	)
	tests := []struct {
		name     string
		result   Result
		expected bool
	}{
		{name: "tool panic", result: results[0].Result, expected: true},
		{name: "nested tool panic", result: nested, expected: true},
		{name: "caller of a nested panic", result: results[1].Result},
		{name: "error result", result: ErrorResult("tool boom panicked: kaboom")},
		{name: "aborted result", result: AbortedResult()},
		{name: "ambiguous result", result: AmbiguousResult()},
		{name: "mark without error", result: Result{Detail: json.RawMessage(`{"outcome":"panicked"}`)}},
	}
	for _, tt := range tests {
		if got := IsPanicked(tt.result); got != tt.expected {
			t.Errorf("%s: IsPanicked = %v", tt.name, got)
		}
	}
	for _, r := range []Result{results[0].Result, nested} {
		if !r.IsError || r.Text() != "tool boom panicked: kaboom" || IsAborted(r) || IsAmbiguous(r) {
			t.Errorf("panicked result = %q (error %v)", r.Text(), r.IsError)
		}
	}
}

// TestLoop_Run_modelPanicked pins that a model's panic fails the turn with
// an error matching ErrModelPanicked whose text, which the Path records,
// is the one it always had.
func TestLoop_Run_modelPanicked(t *testing.T) {
	model := func(context.Context, ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
		return func(yield func(ai.Chunk, error) bool) {
			if !yield(ai.Chunk{Type: ai.PartText, Text: "partial"}, nil) {
				return
			}
			panic("kaboom")
		}
	}
	exec, err := NewExecutor(nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var facts []Fact
	loop := Loop{
		Exec:  exec,
		Hooks: &hooks{model: model},
		Commit: func(_ context.Context, f Fact) (string, error) {
			facts = append(facts, f)
			return fmt.Sprint("s", len(facts)), nil
		},
		Emit: func(Event) {},
	}

	out, err := loop.Run(t.Context(), Start{})

	const expected = "model panicked: kaboom"
	if err != nil || out.Status != StatusFailed {
		t.Fatalf("Run = %+v, %v; want StatusFailed", out, err)
	}
	if !errors.Is(out.Err, ErrModelPanicked) || out.Err.Error() != expected {
		t.Errorf("Outcome.Err = %q, want %q wrapping ErrModelPanicked", out.Err, expected)
	}
	if len(facts) != 1 || facts[0].Err == nil || facts[0].Err.Error() != expected {
		t.Fatalf("facts = %+v, want the partial reply recording %q", facts, expected)
	}
}
