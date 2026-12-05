package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/codemode"
	"github.com/xlanstar/harness/extension/mcp"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

type greetIn struct {
	Name string `json:"name" jsonschema:"who to greet"`
}

type greetOut struct {
	Greeting string `json:"greeting"`
}

// connect starts an in-memory MCP server and connects to it.
func connect(t *testing.T) *mcp.Server {
	t.Helper()
	srv := sdk.NewServer(
		&sdk.Implementation{Name: "test", Version: "1"},
		&sdk.ServerOptions{Instructions: "Greets people."},
	)
	sdk.AddTool(srv, &sdk.Tool{
		Name: "greet", Description: "Greet someone.",
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *sdk.CallToolRequest, in greetIn) (*sdk.CallToolResult, greetOut, error) {
		return nil, greetOut{Greeting: "hello " + in.Name}, nil
	})
	srv.AddTool(&sdk.Tool{
		Name: "rm-rf", InputSchema: json.RawMessage(`{"type":"object"}`),
		Annotations: &sdk.ToolAnnotations{DestructiveHint: new(true)},
	}, func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		return &sdk.CallToolResult{IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: "refused"}}}, nil
	})
	srv.AddTool(&sdk.Tool{Name: "slow", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			for i := range 3 {
				_ = req.Session.NotifyProgress(ctx, &sdk.ProgressNotificationParams{
					ProgressToken: req.Params.GetProgressToken(), Progress: float64(i + 1), Total: 3, Message: "working",
				})
				time.Sleep(30 * time.Millisecond)
			}
			return &sdk.CallToolResult{Content: []sdk.Content{
				&sdk.TextContent{Text: "a"}, &sdk.TextContent{Text: "b"},
				&sdk.ImageContent{MIMEType: "image/png", Data: []byte{1, 2}},
			}}, nil
		})
	st, ct := sdk.NewInMemoryTransports()
	return dial(t, srv, st, ct)
}

// dial serves srv over st and connects to it over ct.
func dial(t testing.TB, srv *sdk.Server, st, ct sdk.Transport) *mcp.Server {
	t.Helper()
	ss, err := srv.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	s, err := mcp.Connect(t.Context(), "test-srv", ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func open(t *testing.T, m *Model, exts ...session.Extension) *session.Session {
	t.Helper()
	all := append([]session.Extension{ext(func(b *session.Builder) error { b.AddModel("m", m); return nil })}, exts...)
	sess, err := session.Open(t.Context(), memstore.New(), "", all...)
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Do(t.Context(), session.Send{ID: "u", Msg: ai.UserText("go")}); err != nil {
		t.Fatal(err)
	}
	return sess
}

// done returns the results of the finished calls by call ID.
func done(evs []agent.Event) map[string]*agent.Result {
	out := map[string]*agent.Result{}
	for _, e := range evs {
		if e.Kind == agent.EventToolDone {
			out[e.CallID] = e.Result
		}
	}
	return out
}

// result returns the tool result of a call.
func result(t *testing.T, sess *session.Session, callID string) ai.Message {
	t.Helper()
	for _, m := range sess.State().Messages {
		if m.Role == ai.RoleTool && m.ToolCallID == callID {
			return m
		}
	}
	t.Fatalf("no result for %s", callID)
	return ai.Message{}
}

func TestTools_Specs(t *testing.T) {
	tools := mcp.Tools{Servers: []*mcp.Server{connect(t)}}
	specs := map[string]agent.ToolSpec{}
	for _, s := range tools.Specs() {
		specs[s.Name] = s
	}
	greet, rm := specs["mcp__test_srv__greet"], specs["mcp__test_srv__rm_rf"]
	if greet.Description != "Greet someone." || !greet.Annotations.ReadOnly || greet.Replay != agent.ReplaySafe {
		t.Fatalf("greet = %+v", greet)
	}
	if !strings.Contains(string(greet.Schema), `"name":{"description":"who to greet","type":"string"}`) {
		t.Fatalf("greet schema = %s", greet.Schema)
	}
	if !rm.Annotations.MayDestroy() || rm.Replay != agent.ReplayNever ||
		string(rm.Schema) != `{"properties":{},"type":"object"}` {
		t.Fatalf("rm = %+v %s", rm, rm.Schema)
	}
	if len(specs) != 3 {
		t.Fatalf("specs = %v", specs)
	}
}

func TestTools_Specs_schema(t *testing.T) {
	srv := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	schemas := map[string]string{
		"nested": `{"type":"object","properties":{"q":{"type":"string","description":"<a> & \"b\" \u00e9\u2028",` +
			`"default":"x"},"n":{"type":"number","minimum":-1.5e-7,"maximum":1e21},"tags":{"type":"array",` +
			`"items":{"enum":[1,"two",true,null]}}},"required":["q"],"additionalProperties":false}`,
		"no properties":            `{"type":"object","$schema":"https://json-schema.org/draft/2020-12/schema"}`,
		"properties not an object": `{"type":"object","properties":[1]}`,
	}
	for name, schema := range schemas {
		srv.AddTool(&sdk.Tool{Name: name, InputSchema: json.RawMessage(schema)},
			func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
				return &sdk.CallToolResult{}, nil
			})
	}
	st, ct := sdk.NewInMemoryTransports()
	client := dial(t, srv, st, ct)
	listed := map[string]string{}
	for _, remote := range client.Tools() {
		listed[remote.Name] = string(agent.JSON(remote.InputSchema))
	}
	specs := map[string]agent.ToolSpec{}
	for _, s := range (mcp.Tools{Servers: []*mcp.Server{client}}).Specs() {
		specs[s.Name] = s
	}
	for _, remote := range client.Tools() {
		if got := string(agent.JSON(remote.InputSchema)); got != listed[remote.Name] {
			t.Errorf("%s: listed schema changed from %s to %s", remote.Name, listed[remote.Name], got)
		}
		// The schema as a JSON round trip of the listed one gives it.
		expected := map[string]any{}
		if err := json.Unmarshal([]byte(listed[remote.Name]), &expected); err != nil {
			t.Fatal(err)
		}
		expected["type"] = "object"
		if _, ok := expected["properties"].(map[string]any); !ok {
			expected["properties"] = map[string]any{}
		}
		spec := specs[mcp.ToolName(client.Name(), remote.Name, nil)]
		if string(spec.Schema) != string(agent.JSON(expected)) {
			t.Errorf("%s: schema = %s, want %s", remote.Name, spec.Schema, agent.JSON(expected))
		}
	}
	if len(specs) != len(schemas) {
		t.Fatalf("specs = %v", specs)
	}
}

func TestToResult(t *testing.T) {
	res := mcp.ToResult(&sdk.CallToolResult{Content: []sdk.Content{
		&sdk.TextContent{Text: "a"}, &sdk.TextContent{Text: "b"},
		&sdk.ImageContent{MIMEType: "image/png", Data: []byte{1}},
		&sdk.TextContent{Text: "c"}, &sdk.AudioContent{MIMEType: "audio/wav"},
	}}, "t")
	c := res.Content
	if len(c) != 3 || c[0].Text != "a\nb" || c[1].Type != ai.PartImage || c[2].Text != "c\n[audio audio/wav omitted]" {
		t.Fatalf("content = %+v", c)
	}
}

func TestToolName(t *testing.T) {
	if got := mcp.ToolName("a-b", "c.d", nil); got != "mcp__a_b__c_d" {
		t.Fatal(got)
	}
	long := mcp.ToolName("srv", strings.Repeat("x", 100), nil)
	taken := mcp.ToolName("srv", "x", func(string) bool { return true })
	if len(long) != 64 || !strings.HasPrefix(taken, "mcp__srv__x_") || len(taken) != len("mcp__srv__x_")+8 {
		t.Fatal(long, taken)
	}
}

func TestDirectCalls(t *testing.T) {
	m := Script(
		Calls("", Call("c1", "mcp__test_srv__greet", `{"name":"ann"}`), Call("c2", "mcp__test_srv__rm_rf", `{}`)),
		Calls("", Call("c3", "mcp__test_srv__slow", `{}`)),
		Reply("done"),
	)
	sess := open(t, m, mcp.Tools{Servers: []*mcp.Server{connect(t)}})
	evs, err := Drain(t.Context(), sess)
	if err != nil {
		t.Fatal(err)
	}
	if r := result(t, sess, "c1"); r.IsError || r.Text() != `{"greeting":"hello ann"}` {
		t.Fatalf("greet = %+v", r)
	}
	if r := result(t, sess, "c2"); !r.IsError || r.Text() != "refused" {
		t.Fatalf("rm = %+v", r)
	}
	if r := result(t, sess, "c3"); len(r.Content) != 2 || r.Content[0].Text != "a\nb" ||
		r.Content[1].MediaType != "image/png" {
		t.Fatalf("slow = %+v", r)
	}
	var progress []string
	for _, e := range evs {
		if e.Kind == agent.EventToolUpdate && e.Tool == "mcp__test_srv__slow" {
			progress = append(progress, e.Result.Text())
		}
	}
	if len(progress) != 3 || progress[2] != "working (progress 3/3)" {
		t.Fatalf("progress = %q", progress)
	}
	if loadout := sess.State().Loadout(); len(loadout.Sections) != 1 ||
		!strings.Contains(loadout.Sections[0].Text, "## test-srv\nGreets people.") {
		t.Fatalf("sections = %+v", loadout.Sections)
	}
}

func TestTools_timeout(t *testing.T) {
	m := Script(Calls("", Call("c1", "mcp__test_srv__slow", `{}`)), Reply("done"))
	sess := open(t, m, mcp.Tools{Servers: []*mcp.Server{connect(t)}, Timeout: 10 * time.Millisecond})
	evs, err := Drain(t.Context(), sess)
	if err != nil {
		t.Fatal(err)
	}
	// The server got the request: the tool may have run.
	if r := done(evs)["c1"]; !strings.Contains(r.Text(), "timed out") || !agent.IsAmbiguous(*r) {
		t.Fatalf("result = %+v", r)
	}
}

// droppable keeps the server end of the connection so a tool can break it.
type droppable struct {
	sdk.Transport
	conn sdk.Connection
}

func (d *droppable) Connect(ctx context.Context) (sdk.Connection, error) {
	conn, err := d.Transport.Connect(ctx)
	d.conn = conn
	return conn, err
}

func TestCallErrors(t *testing.T) {
	srv := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	st, ct := sdk.NewInMemoryTransports()
	server := &droppable{Transport: st}
	noArgs := json.RawMessage(`{"type":"object"}`)
	srv.AddTool(&sdk.Tool{Name: "fail", InputSchema: noArgs},
		func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			return nil, errors.New("boom") // a JSON-RPC error
		})
	srv.AddTool(&sdk.Tool{Name: "drop", InputSchema: noArgs},
		func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			_ = server.conn.Close()
			return &sdk.CallToolResult{}, nil
		})
	closed := connect(t)
	_ = closed.Close()
	m := Script(
		Calls("", Call("c1", "mcp__test_srv__fail", `{}`), Call("c2", "mcp__test_srv__greet", `{"name":"x"}`)),
		Calls("", Call("c3", "mcp__test_srv__drop", `{}`)),
		Reply("done"),
	)
	// greet is a tool of the closed server.
	sess := open(t, m, mcp.Tools{Servers: []*mcp.Server{dial(t, srv, server, ct), closed}})
	evs, err := Drain(t.Context(), sess)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, callID, text string
		isAmbiguous        bool
	}{
		{name: "server error", callID: "c1", text: "boom"},
		{name: "not sent", callID: "c2", text: "connection closed"},
		{name: "connection broke", callID: "c3", text: "may have run", isAmbiguous: true},
	}
	results := done(evs)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := results[tt.callID]
			if !r.IsError || !strings.Contains(r.Text(), tt.text) || agent.IsAmbiguous(*r) != tt.isAmbiguous {
				t.Fatalf("result = %q, ambiguous = %v", r.Text(), agent.IsAmbiguous(*r))
			}
		})
	}
}

// TestDeferredWithCodemode checks that deferred MCP tools are not declared
// to the model but codemode scripts call them, and receive their structured
// content.
func TestDeferredWithCodemode(t *testing.T) {
	tools := mcp.Tools{Servers: []*mcp.Server{connect(t)}, Exposure: agent.ExposureDeferred}
	script := `const r = await tools.mcp__test_srv__greet({ name: "bo" });
const e = await tools.mcp__test_srv__rm_rf({}).catch(e => e.message);
return [r.greeting, e];`
	m := Script(Calls("", Call("c1", codemode.ToolName, map[string]string{"code": script})), Reply("done"))
	sess := open(t, m, tools, codemode.Tool{Declared: tools.Specs()})
	if _, err := Drain(t.Context(), sess); err != nil {
		t.Fatal(err)
	}
	if r := result(t, sess, "c1"); r.IsError || !strings.HasSuffix(r.Text(), `["hello bo","refused"]`) {
		t.Fatalf("result = %+v", r)
	}
	decls := m.Requests()[0].Tools
	if len(decls) != 1 || decls[0].Name != codemode.ToolName ||
		!strings.Contains(decls[0].Description, "mcp__test_srv__greet(args: {\n") {
		t.Fatalf("declared = %+v", decls)
	}
	if sec := sess.State().Loadout().Sections; len(sec) != 1 || !strings.Contains(sec[0].Text, "codemode script") {
		t.Fatalf("sections = %+v", sec)
	}
}
