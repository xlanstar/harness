package codemode_test

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"testing/synctest"
	"unicode/utf8"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/codemode"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

func code(id, src string) ai.ToolCall {
	return Call(id, codemode.ToolName, map[string]string{"code": src})
}

var (
	add = Tool{
		ToolSpec: agent.ToolSpec{
			Name: "add", Description: "Add two numbers.",
			Schema: json.RawMessage(`{"type":"object","properties":{"a":{"type":"number"},"b":{"type":"number"}},` +
				`"required":["a","b"]}`),
			Annotations: agent.Annotations{ReadOnly: true},
		},
		Fn: func(_ context.Context, args json.RawMessage) agent.Result {
			var in struct{ A, B float64 }
			_ = json.Unmarshal(args, &in)
			return agent.Result{
				Content: agent.Text("sum"),
				Data:    agent.JSON(map[string]float64{"sum": in.A + in.B}),
				Usage:   &ai.Usage{Output: 2},
			}
		},
	}
	fail = Tool{
		ToolSpec: agent.ToolSpec{Name: "fail-now", Description: "Always fails."},
		Fn:       func(context.Context, json.RawMessage) agent.Result { return agent.ErrorResult("it broke") },
	}
	secret = Tool{
		ToolSpec: agent.ToolSpec{Name: "secret", Exposure: agent.ExposureHidden},
		Fn:       func(context.Context, json.RawMessage) agent.Result { return agent.TextResult("hidden") },
	}
	slow = Tool{
		ToolSpec: agent.ToolSpec{Name: "slow", Exposure: agent.ExposureDeferred},
		Fn: func(ctx context.Context, _ json.RawMessage) agent.Result {
			<-ctx.Done()
			return agent.ErrorResult("cancelled")
		},
	}
)

func echo() Tool {
	e := Echo("echo")
	e.ToolSpec.Exposure = agent.ExposureDeferred
	return e
}

// runScripts runs one codemode call per script, each in its own iteration,
// and returns the session and the events.
func runScripts(t *testing.T, extra []session.Extension, scripts ...string) (*session.Session, []agent.Event) {
	t.Helper()
	var rs []Response
	for i, s := range scripts {
		rs = append(rs, Calls("", code("c"+string(rune('1'+i)), s)))
	}
	rs = append(rs, Reply("done"))
	m := Script(rs...)
	exts := []session.Extension{
		ext(func(b *session.Builder) error {
			b.AddModel("m", m)
			for _, tl := range []agent.Tool{echo(), add, fail, secret, slow} {
				b.AddTool(tl)
			}
			return nil
		}),
	}
	exts = append(exts, extra...)
	exts = append(exts, codemode.Tool{})
	sess, err := session.Open(t.Context(), memstore.New(), "", exts...)
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Do(t.Context(), session.Send{ID: "u", Msg: ai.UserText("go")}); err != nil {
		t.Fatal(err)
	}
	evs, err := Drain(t.Context(), sess)
	if err != nil {
		t.Fatal(err)
	}
	return sess, evs
}

// result returns the n-th codemode result message (0-based).
func result(t *testing.T, sess *session.Session, n int) ai.Message {
	t.Helper()
	for _, m := range sess.State().Messages {
		if m.Role == ai.RoleTool && m.ToolName == codemode.ToolName {
			if n == 0 {
				return m
			}
			n--
		}
	}
	t.Fatal("no codemode result")
	return ai.Message{}
}

func runOne(t *testing.T, src string) ai.Message {
	t.Helper()
	sess, _ := runScripts(t, nil, src)
	return result(t, sess, 0)
}

func TestCallsOutputAndReturn(t *testing.T) {
	sess, evs := runScripts(t, nil, `
const [a, b] = await Promise.all([tools.echo({ text: "hi" }), tools.add({ a: 1, b: 2 })]);
text(a);
console.log("sum is", b.sum, { ok: true });
text({ n: 1 });
return b;`)
	m := result(t, sess, 0)
	want := "\n==> text 1/3 <==\nhi\n==> text 2/3 <==\n{\"n\":1}\n==> text 3/3 <==\n{\"sum\":3}\n" +
		"<console_output>\nsum is 3 {\"ok\":true}\n</console_output>"
	if m.IsError || !strings.HasPrefix(m.Text(), "Script completed in ") || !strings.HasSuffix(m.Text(), want) {
		t.Fatalf("result = %q", m.Text())
	}
	var nested int
	for _, e := range evs {
		if e.Kind == agent.EventToolDone && e.ParentCallID == "c1" {
			nested++
		}
	}
	if nested != 2 {
		t.Fatalf("nested EventToolDone events = %d", nested)
	}
	if u := sess.State().Usage.Output; u != 2 {
		t.Fatalf("nested usage = %d", u)
	}
}

func TestErrorsAndGates(t *testing.T) {
	gate := ext(func(b *session.Builder) error {
		b.ToolGate(func(_ context.Context, call agent.Call) agent.Verdict {
			if call.Name == "echo" && strings.Contains(string(call.Args), "forbidden") {
				return agent.Block("not allowed")
			}
			return agent.Allow()
		})
		return nil
	})
	sess, _ := runScripts(t, []session.Extension{gate}, `
const r = await Promise.allSettled([
  tools.fail_now({}), tools["fail-now"]({}), tools.echo({ text: "forbidden" }), tools.echo({ text: 3 }),
]);
for (const x of r) text(x.status + ": " + x.reason.message);
text(typeof tools.secret + " " + typeof tools.codemode);
`)
	got := result(t, sess, 0).Text()
	for _, w := range []string{
		"rejected: it broke\n", "rejected: not allowed\n", "rejected: invalid arguments for echo", "undefined undefined",
	} {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in %q", w, got)
		}
	}
}

func TestScriptFailure(t *testing.T) {
	m := runOne(t, "text('before');\nnull.x;")
	if !m.IsError || !strings.Contains(m.Text(), "Script failed") ||
		!strings.Contains(m.Text(), "\nbefore\nScript error: TypeError") ||
		!strings.Contains(m.Text(), "script.js:2") {
		t.Fatalf("result = %q", m.Text())
	}
	m = runOne(t, "let = ;")
	if !m.IsError || !strings.Contains(m.Text(), "SyntaxError") {
		t.Fatalf("syntax error result = %q", m.Text())
	}
	m = runOne(t, "await new Promise(() => {});")
	if !m.IsError || !strings.Contains(m.Text(), "nothing can settle") {
		t.Fatalf("stuck result = %q", m.Text())
	}
	m = runOne(t, "// @options: {\"timeout_ms\": 50}\nwhile (true) {}")
	if !m.IsError || !strings.Contains(m.Text(), "timeout") {
		t.Fatalf("timeout result = %q", m.Text())
	}
	m = runOne(t, "// @options: {\"timeout_ms\": 50}\nawait tools.slow({});")
	if !m.IsError || !strings.Contains(m.Text(), "timeout") {
		t.Fatalf("timeout during a call = %q", m.Text())
	}
	m = runOne(t, "text(1);\n// @options: {}")
	if !m.IsError || !strings.Contains(m.Text(), "first line") {
		t.Fatalf("misplaced options = %q", m.Text())
	}
}

func TestExit(t *testing.T) {
	m := runOne(t, "text('a'); store('k', 1); try { exit(); } catch (e) { text('caught'); } text('b');")
	if m.IsError || !strings.HasSuffix(m.Text(), "\na") {
		t.Fatalf("result = %q", m.Text())
	}
}

func TestOutputLimitAndImages(t *testing.T) {
	m := runOne(t, "// @options: {\"max_output_tokens\": 100}\n"+
		"text('x'.repeat(10000)); image('data:image/png;base64,iVBORw0KGgo='); text('end');")
	if len(m.Content) != 2 || m.Content[1].Type != ai.PartImage || m.Content[1].MediaType != "image/png" {
		t.Fatalf("content = %+v", m.Content)
	}
	if txt := m.Content[0].Text; len(txt) > 600 ||
		!strings.Contains(txt, "tokens of output omitted") || !strings.HasSuffix(txt, "end") {
		t.Fatalf("text = %q", txt)
	}
	// The limit is in estimated tokens, so CJK text, one token a character,
	// is cut to far fewer characters than ASCII.
	m = runOne(t, "// @options: {\"max_output_tokens\": 100}\ntext('\u4e2d'.repeat(10000)); text('\u5c3e');")
	if txt := m.Text(); !utf8.ValidString(txt) || strings.Count(txt, "\u4e2d") > 100 ||
		!strings.Contains(txt, "tokens of output omitted") || !strings.HasSuffix(txt, "\u5c3e") {
		t.Fatalf("cjk text = %q", txt)
	}
	m = runOne(t, "image('https://example.com/a.png')")
	if !m.IsError || !strings.Contains(m.Text(), "remote URLs") {
		t.Fatalf("remote image = %q", m.Text())
	}
}

func TestDiscovery(t *testing.T) {
	m := runOne(t, `
text(ALL_TOOLS.map(t => t.name).join(","));
text(searchTools("add numbers").map(t => t.name).join(","));
text(describeTool("add").declaration);
text(String(describeTool("secret")));`)
	got := m.Text()
	for _, w := range []string{
		"\necho,add,fail_now,slow\n", "\nadd\n", "add(args: { a: number; b: number; }): Promise<unknown>;", "\nundefined",
	} {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in %q", w, got)
		}
	}
}

// TestStoredValues folds writes that reuse keys, delete them, and fail to
// decode partway: a write that fails applies nothing, and no write carries
// over into the next.
func TestStoredValues(t *testing.T) {
	sess, err := session.Open(t.Context(), memstore.New(), "", ext(func(b *session.Builder) error {
		b.AddModel("m", Script())
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	for _, data := range []string{
		`{"set":{"a":1,"b":{"n":2},"c":3}}`,
		`{"set":{"a":10},"delete":["c"]}`,
		`{"set":{"x":1,"b":0},"delete":5}`,
		`{"delete":["a"]}`,
		`{"set":null}`,
		`{"set":{"d":[4]}}`,
	} {
		write := session.AppendCustom{Type: codemode.StoreCustomType, Data: json.RawMessage(data)}
		if err := sess.Do(t.Context(), write); err != nil {
			t.Fatal(err)
		}
	}
	got := codemode.StoredValues(sess.State())
	want := map[string]json.RawMessage{"b": json.RawMessage(`{"n":2}`), "d": json.RawMessage(`[4]`)}
	if !maps.EqualFunc(got, want, func(a, b json.RawMessage) bool { return bytes.Equal(a, b) }) {
		t.Fatalf("store = %s, want %s", got, want)
	}
}

func TestStore(t *testing.T) {
	sess, _ := runScripts(t, nil,
		`store("a", { n: 1 }); store("b", 2); return load("a").n;`,
		`store("b", undefined); text(JSON.stringify([load("a"), load("b")]));`,
		`store("c", 1); throw new Error("x");`,
	)
	if got := result(t, sess, 1).Text(); !strings.HasSuffix(got, "\n[{\"n\":1},null]") {
		t.Fatalf("second script = %q", got)
	}
	st := codemode.StoredValues(sess.State())
	if len(st) != 1 || string(st["a"]) != `{"n":1}` {
		t.Fatalf("store = %v", st)
	}
}

func TestStoreRecovery(t *testing.T) {
	// The bubble's fake clock keeps each script's recorded run time at 0 ms;
	// on the real clock it varies between runs and breaks the comparison.
	synctest.Test(t, func(t *testing.T) {
		CheckRecovery(t, Scenario{
			Extensions: func() []session.Extension {
				m := Script(
					Calls("", code("c1", `store("n", (load("n") ?? 0) + 1); return load("n");`)),
					Calls("", code("c2", `store("n", load("n") + 1); return load("n");`)),
					Reply("done"),
				)
				return []session.Extension{
					ext(func(b *session.Builder) error { b.AddModel("m", m); return nil }),
					codemode.Tool{Replay: agent.ReplaySafe},
				}
			},
			Inputs: []session.Command{session.Send{ID: "u", Msg: ai.UserText("go")}},
		})
	})
}

func TestDeclared(t *testing.T) {
	cm := codemode.Tool{Declared: []agent.ToolSpec{add.ToolSpec}}
	m := Script(Reply("ok"))
	sess, err := session.Open(t.Context(), memstore.New(), "",
		ext(func(b *session.Builder) error { b.AddModel("m", m); return nil }), cm)
	if err != nil {
		t.Fatal(err)
	}
	_ = sess.Do(t.Context(), session.Send{ID: "u", Msg: ai.UserText("go")})
	if _, err := Drain(t.Context(), sess); err != nil {
		t.Fatal(err)
	}
	var desc string
	for _, d := range m.Requests()[0].Tools {
		if d.Name == codemode.ToolName {
			desc = d.Description
		}
	}
	if !strings.Contains(desc, "/** Add two numbers. */\n  add(args: { a: number; b: number; }): Promise<unknown>;") {
		t.Fatalf("description = %s", desc)
	}
}

func TestTypeScriptType(t *testing.T) {
	// Each schema stays on one line next to its type, past the usual length.
	cases := map[string]string{
		`{"type":"object","properties":{"b":{"type":"integer"},"a-b":{"type":"string"}},"required":["b"]}`: `{ "a-b"?: string; b: number; }`,
		`{"type":"array","items":{"enum":["x",1]}}`:                                                        `Array<"x" | 1>`,
		`{"anyOf":[{"type":"string"},{"type":"null"}]}`:                                                    `string | null`,
		`{"type":["string","number"]}`:                                                                     `string | number`,
		`{"$defs":{"N":{"type":"object","properties":{"next":{"$ref":"#/$defs/N"}}}},"$ref":"#/$defs/N"}`:  `{ next?: unknown; }`,
		`{"type":"object","additionalProperties":{"type":"boolean"}}`:                                      `Record<string, boolean>`,
		`{"type":"object","properties":{"q":{"type":"string","description":"query"}}}`:                     "{\n  // query\n  q?: string;\n}",
		`{}`: `unknown`,
	}
	for in, want := range cases {
		if got := codemode.TypeScriptType(json.RawMessage(in)); got != want {
			t.Errorf("%s:\n got %s\nwant %s", in, got, want)
		}
	}
	if got := codemode.Identifier("mcp__a-b.c"); got != "mcp__a_b_c" {
		t.Errorf("Identifier = %s", got)
	}
}

func TestParseScript(t *testing.T) {
	opts, src, err := codemode.ParseScript("// @options: {\"timeout_ms\": 5}\ncode()")
	if err != nil || opts.TimeoutMS != 5 || src != "\ncode()" {
		t.Fatalf("got %+v %q %v", opts, src, err)
	}
	for _, bad := range []string{"", "  ", "// @options: {\"x\":1}\ncode", "// @options: {}", "// @options: {bad\ncode"} {
		if _, _, err := codemode.ParseScript(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
