package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/futurenestit/harness/agent"
)

// Func is the typed body of a tool. in holds the decoded arguments.
//
// The results become the tool Result:
//   - a non-nil error becomes an error result with err.Error() as its text,
//     ambiguous if it wraps [agent.ErrOutcomeUnknown] (see [agent.ResultFromError]);
//   - an [agent.Result] is returned as is (use it for Suspend, Detail,
//     Terminate or Usage);
//   - a string becomes a text result;
//   - any other value is encoded as JSON into both Content and Data.
//
// It must not panic. ctx carries the kernel's per-call values, such as
// [agent.StepFrom] and [agent.ResumeFrom].
type Func[In, Out any] func(ctx context.Context, in In) (Out, error)

// Typed is an [agent.Tool] backed by a Func. Create it with [New] or
// [MustNew] and register it with session.Builder.AddTool.
type Typed[In, Out any] struct {
	spec agent.ToolSpec
	fn   Func[In, Out]
}

var _ agent.Tool = (*Typed[struct{}, string])(nil)

// New returns a tool described by spec whose arguments are decoded into In
// and passed to fn. All fields of spec are kept. An empty spec.Schema is
// inferred from In (see the package documentation); a non-empty one is kept
// byte for byte, and the caller must keep it consistent with In.
//
// New returns an error if spec.Name is empty, fn is nil, spec.Schema is not
// valid JSON, or the schema cannot be inferred from In (In is not an object
// type, or contains a channel, function, complex number, recursive type,
// duplicate JSON name or a ",string" field).
func New[In, Out any](spec agent.ToolSpec, fn Func[In, Out]) (*Typed[In, Out], error) {
	if spec.Name == "" {
		return nil, errors.New("tool: empty name")
	}
	if fn == nil {
		return nil, fmt.Errorf("tool %q: nil func", spec.Name)
	}
	switch {
	case len(bytes.TrimSpace(spec.Schema)) == 0:
		schema, err := inputSchema[In]()
		if err != nil {
			return nil, fmt.Errorf(
				"tool %q: cannot infer the input schema: %w (change the input type, or set ToolSpec.Schema)",
				spec.Name,
				err,
			)
		}
		spec.Schema = schema
	case !json.Valid(spec.Schema):
		return nil, fmt.Errorf("tool %q: schema is not valid JSON", spec.Name)
	}
	return &Typed[In, Out]{spec: spec, fn: fn}, nil
}

// MustNew is like [New] but panics on error. Use it for package-level tool
// variables, where an error is a programming mistake.
func MustNew[In, Out any](spec agent.ToolSpec, fn Func[In, Out]) *Typed[In, Out] {
	t, err := New(spec, fn)
	if err != nil {
		panic(err)
	}
	return t
}

// Spec implements [agent.Tool]. Schema holds the given or inferred schema.
func (t *Typed[In, Out]) Spec() agent.ToolSpec { return t.spec }

// Call implements [agent.Tool]. It decodes args into In (empty args decode
// as {}), calls the Func and converts its results as described on [Func].
func (t *Typed[In, Out]) Call(ctx context.Context, args json.RawMessage) agent.Result {
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	var in In
	if err := json.Unmarshal(args, &in); err != nil {
		return agent.ErrorResult("invalid arguments: " + err.Error())
	}
	out, err := t.fn(ctx, in)
	if err != nil {
		return agent.ResultFromError(err)
	}
	switch v := any(out).(type) {
	case agent.Result:
		return v
	case string:
		return agent.TextResult(v)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return agent.ErrorResult("encoding result: " + err.Error())
	}
	return agent.Result{Content: agent.Text(string(b)), Data: b}
}
