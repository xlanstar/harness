package tool_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/futurenestit/harness/agent"
	"github.com/futurenestit/harness/agent/tool"
)

type Base struct {
	ID string `json:"id" jsonschema:"record id"`
}

type Args struct {
	Base
	Query   string            `json:"query" jsonschema:"what to search for"`
	Limit   uint              `json:"limit,omitempty"`
	Score   *float64          `json:"score,omitzero"`
	Tags    []string          `json:"tags,omitempty"`
	Labels  map[string]int    `json:"labels,omitempty"`
	Raw     json.RawMessage   `json:"raw,omitempty"`
	Since   time.Time         `json:"since,omitzero"`
	Blob    []byte            `json:"blob,omitempty"`
	Nested  struct{ On bool } `json:"nested"`
	Skipped string            `json:"-"`
	private string
}

func TestInferredSchema(t *testing.T) {
	_ = Args{private: "unexported fields are skipped"}
	noop := func(context.Context, Args) (string, error) { return "", nil }
	search := tool.MustNew(agent.ToolSpec{Name: "search"}, noop)
	want := `{"type":"object","properties":{` +
		`"id":{"type":"string","description":"record id"},` +
		`"query":{"type":"string","description":"what to search for"},` +
		`"limit":{"type":"integer","minimum":0},` +
		`"score":{"type":"number"},` +
		`"tags":{"type":"array","items":{"type":"string"}},` +
		`"labels":{"type":"object","additionalProperties":{"type":"integer"}},` +
		`"raw":{},` +
		`"since":{"type":"string","format":"date-time"},` +
		`"blob":{"type":"string"},` +
		`"nested":{"type":"object","properties":{"On":{"type":"boolean"}},` +
		`"required":["On"],"additionalProperties":false}` +
		`},"required":["id","query","nested"],"additionalProperties":false}`
	if got := string(search.Spec().Schema); got != want {
		t.Fatalf("schema\n got %s\nwant %s", got, want)
	}
	// Stable bytes across constructions keep the prompt cacheable.
	if again := tool.MustNew(agent.ToolSpec{Name: "b"}, noop); string(again.Spec().Schema) != want {
		t.Fatal("schema bytes differ between constructions")
	}

	// The inferred schema is understood by the kernel's validator.
	schema := search.Spec().Schema
	valid := `{"id":"1","query":"q","nested":{"On":true},"limit":3}`
	if err := agent.ValidateArgs(schema, json.RawMessage(valid)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`{"id":"1","nested":{"On":true}}`,
		`{"id":"1","query":"q","nested":{"On":true},"extra":1}`,
		`{"id":"1","query":"q","nested":{"On":true},"limit":-1}`,
	} {
		if agent.ValidateArgs(schema, json.RawMessage(bad)) == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestOpenInputs(t *testing.T) {
	// A struct without fields still declares properties: some
	// OpenAI-compatible endpoints require the key on object schemas.
	noargs := tool.MustNew(agent.ToolSpec{Name: "noargs"},
		func(context.Context, struct{}) (string, error) { return "", nil })
	if s := string(noargs.Spec().Schema); s != `{"type":"object","properties":{},"additionalProperties":false}` {
		t.Fatalf("empty struct schema = %s", s)
	}
	raw := tool.MustNew(agent.ToolSpec{Name: "raw"},
		func(_ context.Context, in json.RawMessage) (string, error) { return string(in), nil })
	if s := string(raw.Spec().Schema); s != `{"type":"object"}` {
		t.Fatalf("raw schema = %s", s)
	}
	if r := raw.Call(context.Background(), nil); r.Text() != "{}" {
		t.Fatalf("empty args = %q", r.Text())
	}
	mapped := tool.MustNew(agent.ToolSpec{Name: "m"},
		func(_ context.Context, in map[string]string) (string, error) { return in["k"], nil })
	if s := string(mapped.Spec().Schema); s != `{"type":"object","additionalProperties":{"type":"string"}}` {
		t.Fatalf("map schema = %s", s)
	}
	// An explicit schema and the rest of the spec are kept byte for byte.
	schema := json.RawMessage(`{"type":"object",  "properties":{"q":{"type":"string","enum":["a","b"]}}}`)
	explicit := tool.MustNew(agent.ToolSpec{Name: "q", Schema: schema, Replay: agent.ReplaySafe},
		func(context.Context, struct{ Q string }) (string, error) { return "", nil })
	if s := explicit.Spec(); string(s.Schema) != string(schema) || s.Replay != agent.ReplaySafe {
		t.Fatalf("explicit spec = %+v", s)
	}
}

func TestCall(t *testing.T) {
	ctx := context.Background()
	type in struct {
		N int `json:"n"`
	}
	type out struct {
		Double int `json:"double"`
	}
	structured := tool.MustNew(agent.ToolSpec{Name: "s"},
		func(_ context.Context, in in) (out, error) { return out{Double: in.N * 2}, nil })
	r := structured.Call(ctx, json.RawMessage(`{"n":21}`))
	if r.IsError || r.Text() != `{"double":42}` || string(r.Data) != `{"double":42}` {
		t.Fatalf("structured = %+v", r)
	}
	r = structured.Call(ctx, json.RawMessage(`{"n":"x"}`))
	if !r.IsError || !strings.HasPrefix(r.Text(), "invalid arguments") {
		t.Fatalf("bad args = %+v", r)
	}

	failing := tool.MustNew(agent.ToolSpec{Name: "f"},
		func(context.Context, in) (string, error) { return "", errors.New("boom") })
	if r := failing.Call(ctx, nil); !r.IsError || r.Text() != "boom" || agent.IsAmbiguous(r) {
		t.Fatalf("error = %+v", r)
	}
	unknown := tool.MustNew(agent.ToolSpec{Name: "u"}, func(context.Context, in) (string, error) {
		return "", fmt.Errorf("charge timed out: %w", agent.ErrOutcomeUnknown)
	})
	if r := unknown.Call(ctx, nil); !agent.IsAmbiguous(r) || !strings.HasPrefix(r.Text(), "charge timed out") {
		t.Fatalf("outcome unknown = %+v", r)
	}

	suspend := tool.MustNew(agent.ToolSpec{Name: "r"}, func(context.Context, in) (agent.Result, error) {
		return agent.Result{Suspend: &agent.Suspend{Reason: "job"}}, nil
	})
	if r := suspend.Call(ctx, nil); r.Suspend == nil || r.Suspend.Reason != "job" {
		t.Fatalf("result passthrough = %+v", r)
	}
}

func TestNewErrors(t *testing.T) {
	noop := func(context.Context, struct{}) (string, error) { return "", nil }
	type recursive struct {
		Next *recursive `json:"next"`
	}
	type dupA struct{ X string }
	type dupB struct{ X string }
	type dup struct {
		dupA
		dupB
	}
	type stringOpt struct {
		N int `json:"n,string"`
	}
	type badField struct {
		C chan int `json:"c"`
	}
	cases := map[string]func() error{
		"empty name": func() error { _, err := tool.New(agent.ToolSpec{}, noop); return err },
		"nil func":   func() error { _, err := tool.New[struct{}, string](agent.ToolSpec{Name: "x"}, nil); return err },
		"invalid schema": func() error {
			_, err := tool.New(agent.ToolSpec{Name: "x", Schema: json.RawMessage(`{`)}, noop)
			return err
		},
		"scalar input":   newWithInput[int],
		"recursive":      newWithInput[recursive],
		"duplicate name": newWithInput[dup],
		"string option":  newWithInput[stringOpt],
		"chan field":     newWithInput[badField],
	}
	for name, fn := range cases {
		if fn() == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// newWithInput returns the error of New for a tool whose input type is In.
func newWithInput[In any]() error {
	_, err := tool.New(agent.ToolSpec{Name: "x"}, func(context.Context, In) (string, error) { return "", nil })
	return err
}
