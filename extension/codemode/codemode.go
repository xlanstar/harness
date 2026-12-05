// Package codemode adds a tool that runs model-written JavaScript which calls
// the session's other tools. It follows the codemode tool of pi
// (earendil-works/pi).
//
// A script can chain calls, run them in parallel and filter large results;
// only its output and return value reach the model, not the results of the
// calls it makes:
//
//	const [a, b] = await Promise.all([
//		tools.read({ path: "go.mod" }),
//		tools.read({ path: "go.sum" }),
//	]);
//	text(a.split("\n")[0]);
//	return b.split("\n").length;
//
// # Nested calls
//
// tools.<name>(args) goes through agent.ExecuteTool, so argument validation,
// every ToolGate and every WrapTool apply exactly as for calls the model
// makes, and the usage of nested calls is added to the codemode result.
// Scripts can call every tool that is not ExposureHidden, including
// ExposureDeferred tools (for example MCP tools kept out of the model's tool
// list), but not codemode itself. A nested call cannot suspend: a gate that
// would ask for approval blocks it instead.
//
// A call resolves to the tool's Result.Data when it has some (tools built
// with package agent/tool return their value there; MCP tools their
// structured content), else to its text, or to an array of text and image
// blocks when the result has images. A failed or blocked call rejects with
// an Error carrying the tool's error text.
//
// # Sandbox
//
// Scripts run in goja, a JavaScript interpreter written in Go, as the body
// of an async function. They have no file system, network, timers or
// modules: they reach the outside world only through tools. A script stops
// at its deadline or when the run is cancelled, and the calls it left
// running are cancelled. goja has no memory limit; run untrusted
// workloads in a process you can restart.
//
// # Store
//
// store(key, value) and load(key) keep small JSON values across codemode
// calls. Writes of a successful script are recorded in the tool result and
// appended to the Path as a Custom step of type [StoreCustomType] after the
// iteration, so they survive restarts and follow branches.
package codemode

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/session"
)

const (
	// ToolName is the name of the codemode tool; scripts cannot call it.
	ToolName = "codemode"
	// StoreCustomType is the type of the Custom steps holding store writes.
	StoreCustomType = "codemode.store"
)

// Defaults of the Tool fields.
const (
	DefaultTimeout          = 5 * time.Minute
	DefaultMaxOutputTokens  = 10_000
	DefaultMaxParallelCalls = 8
)

// Tool is the extension that adds the codemode tool.
type Tool struct {
	// Timeout is the deadline of a script when its options line sets none
	// (default 5 minutes; negative: none). A script's timeout_ms may not
	// exceed it.
	Timeout time.Duration
	// MaxOutputTokens limits the output the model sees when the options
	// line sets no max_output_tokens (default 10000, as estimated by
	// ai.EstimateTextTokens). Longer output keeps its start and end.
	MaxOutputTokens int
	// MaxParallelCalls is how many nested calls of one script run at once
	// (default 8). More calls wait for a free slot. Only ReadOnly calls run
	// together: the kernel runs any other call alone (agent.ExecuteTool).
	MaxParallelCalls int
	// Declared lists tools whose TypeScript declarations are written into
	// the codemode description, for tools the model does not otherwise see
	// (for example ExposureDeferred MCP tools). Scripts find every other
	// tool with ALL_TOOLS, searchTools and describeTool.
	Declared []agent.ToolSpec
	// Exposure of the codemode tool itself (default ExposureDirect).
	Exposure agent.Exposure
	// Replay of the codemode tool. The default, ReplayNever, records a
	// script interrupted by a crash as ambiguous instead of running it
	// again, because its calls may already have had effects. Set ReplaySafe
	// only when every tool scripts can call is safe to run again.
	Replay agent.Replay
}

// Name implements the optional extension name.
func (Tool) Name() string { return "codemode" }

// Install implements session.Extension.
func (t Tool) Install(b *session.Builder) error {
	b.AddTool(scriptTool{cfg: t})
	b.AfterIteration(func(_ context.Context, it session.Iteration) []session.Command {
		var cmds []session.Command
		for _, r := range it.Results {
			if r.Name != ToolName || r.Result.IsError {
				continue
			}
			var detail resultDetail
			if json.Unmarshal(r.Result.Detail, &detail) != nil {
				continue
			}
			if detail.Store == nil || detail.Store.isEmpty() {
				continue
			}
			cmds = append(cmds, session.AppendCustom{Type: StoreCustomType, Data: agent.JSON(detail.Store)})
		}
		return cmds
	})
	return nil
}

// StoredValues returns the codemode store as of st: the writes of every
// successful script on the Path, applied in order.
func StoredValues(st session.State) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	// One w for all writes: decoding into its cleared map and slice does
	// not allocate them again for each write of the Path.
	var w storeWrites
	for _, raw := range st.Custom(StoreCustomType) {
		clear(w.Set)
		w.Delete = w.Delete[:0]
		if json.Unmarshal(raw, &w) != nil {
			continue
		}
		maps.Copy(out, w.Set)
		for _, k := range w.Delete {
			delete(out, k)
		}
	}
	return out
}

type resultDetail struct {
	Calls   []callRecord `json:"calls,omitempty"`
	Store   *storeWrites `json:"store,omitempty"`
	Failure string       `json:"failure,omitempty"`
	Elapsed milliseconds `json:"ms"`
}

type milliseconds time.Duration

func (d milliseconds) MarshalJSON() ([]byte, error) {
	return []byte(strconv.FormatInt(time.Duration(d).Milliseconds(), 10)), nil
}

func (d *milliseconds) UnmarshalJSON(b []byte) error {
	ms, err := strconv.ParseInt(string(b), 10, 64)
	*d = milliseconds(time.Duration(ms) * time.Millisecond)
	return err
}

type scriptTool struct{ cfg Tool }

var argsSchema = json.RawMessage(`{"type":"object","properties":{"code":{"type":"string",` +
	`"description":"JavaScript source: the body of an async function. Top-level await and return work."}},` +
	`"required":["code"],"additionalProperties":false}`)

// The lines of globalsDeclaration and of the description around it are
// what the model reads, so they are not wrapped to the code's line length.
const globalsDeclaration = `/** Call a tool; see "Calls". */
declare const tools: { [name: string]: (args?: object) => Promise<unknown> };
/** Every tool scripts can call, including tools not declared to you. */
declare const ALL_TOOLS: { name: string; description: string }[];
/** Tools whose name or description match the query, best first (default limit 8). */
declare function searchTools(query: string, options?: { limit?: number }): { name: string; description: string }[];
/** A tool's description and TypeScript declaration, or undefined. */
declare function describeTool(name: string): { name: string; description: string; declaration: string } | undefined;
/** Add a text item to the output: strings as is, other values as JSON. */
declare function text(value: unknown): void;
/** Add an image to the output: a base64 data: URL, { image_url }, or { type: "image", data, mimeType } (PNG, JPEG, GIF, WebP). */
declare function image(value: string | { image_url: string | { url: string } } | { type: "image"; data: string; mimeType: string }): void;
/** Add a line to the console block after the other output (also info, warn, error, debug). */
declare const console: { log(...values: unknown[]): void };
/** Keep a small JSON value for later codemode calls; undefined deletes it. Kept only if the script succeeds. */
declare function store(key: string, value: unknown): void;
/** A value kept with store(), or undefined. */
declare function load(key: string): unknown;
/** End the script successfully now. */
declare function exit(): never;`

func (t scriptTool) Spec() agent.ToolSpec {
	var b strings.Builder
	b.WriteString(`Run JavaScript that calls other tools, to chain calls, run them in parallel, or filter large results. Only the script's output and return value reach you, not the results of the calls it makes.

The code is the body of an async function: top-level await and return work. There is no file system, network, timers or modules; scripts reach the outside world only through tools. An optional first line sets options: // @options: {"max_output_tokens": 10000, "timeout_ms": 60000}

Calls: every tool you can call is also tools.<name>(args), where characters not valid in an identifier become "_". A call resolves to the tool's structured data when it has some, else to its text (or an array of text and image blocks when it returns images). A failed or blocked call rejects with an Error; use Promise.allSettled to keep the others. Calls are real and are not undone when the script fails.

Output: text() items and images appear in order, a returned value last; console output follows in one block.

` + "```ts\n" + globalsDeclaration + "\n```")
	if len(t.cfg.Declared) > 0 {
		b.WriteString("\n\nMore tools, callable only from scripts:\n\n```ts\n")
		b.WriteString(Declarations(t.cfg.Declared))
		b.WriteString("\n```")
	}
	return agent.ToolSpec{
		Name:        ToolName,
		Description: b.String(),
		Schema:      argsSchema,
		Exposure:    t.cfg.Exposure,
		Replay:      t.cfg.Replay,
	}
}

func (t scriptTool) Call(ctx context.Context, args json.RawMessage) agent.Result {
	var in struct{ Code string }
	if err := json.Unmarshal(args, &in); err != nil {
		return agent.ErrorResult("invalid arguments: " + err.Error())
	}
	opts, code, err := ParseScript(in.Code)
	if err != nil {
		return agent.ErrorResult("Script failed before it ran: " + err.Error())
	}

	if timeout := t.timeout(opts); timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, timeout, fmt.Errorf("timeout: the script ran longer than %s", timeout))
		defer cancel()
	}

	var callable []agent.ToolSpec
	for _, s := range agent.CallableTools(ctx) {
		if s.Name != ToolName {
			callable = append(callable, s)
		}
	}
	start := time.Now()
	out := runScript(ctx, code, scriptEnv{
		tools:       callable,
		call:        agent.ExecuteTool,
		store:       StoredValues(session.StateFrom(ctx)),
		maxParallel: t.maxParallelCalls(),
	})
	elapsed := time.Since(start)

	detail := resultDetail{Calls: out.calls, Failure: out.failure, Elapsed: milliseconds(elapsed)}
	if out.failure == "" && !out.writes.isEmpty() {
		detail.Store = &out.writes
	}
	return agent.Result{
		Content: formatResult(out, elapsed, t.maxOutputTokens(opts)),
		Detail:  agent.JSON(detail),
		Data:    out.valueJSON,
		IsError: out.failure != "",
	}
}

// timeout returns the deadline of a script; zero or negative means none.
// The options line may only shorten the configured timeout.
func (t scriptTool) timeout(opts ScriptOptions) time.Duration {
	timeout := t.cfg.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	if opts.TimeoutMS > 0 {
		d := time.Duration(opts.TimeoutMS) * time.Millisecond
		if timeout < 0 || d < timeout {
			timeout = d
		}
	}
	return timeout
}

func (t scriptTool) maxParallelCalls() int {
	if t.cfg.MaxParallelCalls <= 0 {
		return DefaultMaxParallelCalls
	}
	return t.cfg.MaxParallelCalls
}

func (t scriptTool) maxOutputTokens(opts ScriptOptions) int {
	maxTokens := opts.MaxOutputTokens
	if maxTokens == 0 {
		maxTokens = t.cfg.MaxOutputTokens
	}
	if maxTokens <= 0 {
		maxTokens = DefaultMaxOutputTokens
	}
	return maxTokens
}

// formatResult renders a script outcome for the model: a header, the text
// and image items in order (each text item numbered when there are several),
// the console block, and the error. Text beyond maxTokens keeps its start
// and end.
func formatResult(out outcome, elapsed time.Duration, maxTokens int) []ai.Part {
	status := "completed"
	if out.failure != "" {
		status = "failed"
	}
	items := out.items
	hasValue := out.valueText != "" || (out.valueJSON != nil && out.failure == "")
	if hasValue {
		items = append(slices.Clip(items), outputItem{text: out.valueText})
	}
	var textCount int
	for _, it := range items {
		if !it.isConsole && it.image == nil {
			textCount++
		}
	}

	var parts []ai.Part
	var buf strings.Builder
	fmt.Fprintf(&buf, "Script %s in %.1fs.", status, elapsed.Seconds())
	if len(items) == 0 && out.failure == "" {
		buf.WriteString(" No output.")
	}
	flush := func() {
		if buf.Len() > 0 {
			parts = append(parts, ai.TextPart(buf.String()))
			buf.Reset()
		}
	}
	var textIndex int
	var consoleLines []string
	for _, it := range items {
		switch {
		case it.isConsole:
			consoleLines = append(consoleLines, it.text)
		case it.image != nil:
			flush()
			parts = append(parts, *it.image)
		default:
			textIndex++
			if textCount > 1 {
				fmt.Fprintf(&buf, "\n==> text %d/%d <==", textIndex, textCount)
			}
			buf.WriteString("\n")
			buf.WriteString(it.text)
		}
	}
	if len(consoleLines) > 0 {
		buf.WriteString("\n<console_output>\n")
		buf.WriteString(strings.Join(consoleLines, "\n"))
		buf.WriteString("\n</console_output>")
	}
	if out.failure != "" {
		buf.WriteString("\nScript error: ")
		buf.WriteString(out.failure)
	}
	flush()
	return limitText(parts, maxTokens)
}

// limitText keeps about maxTokens of text, as estimated by
// ai.EstimateTextTokens: when the text parts are longer, they are joined
// and cut in the middle; images are kept after the text.
func limitText(parts []ai.Part, maxTokens int) []ai.Part {
	var total int
	for _, p := range parts {
		total += ai.EstimateTextTokens(p.Text)
	}
	if total <= maxTokens {
		return parts
	}
	var text strings.Builder
	var images []ai.Part
	for _, p := range parts {
		if p.Type != ai.PartText {
			images = append(images, p)
			continue
		}
		if text.Len() > 0 {
			text.WriteByte('\n')
		}
		text.WriteString(p.Text)
	}
	s := text.String()
	// Head and tail are disjoint: the estimate is subadditive, so if they
	// overlapped all of s would fit in maxTokens.
	head, tail := tokenPrefix(s, maxTokens/2), tokenSuffix(s, maxTokens/2)
	omitted := ai.EstimateTextTokens(s[len(head) : len(s)-len(tail)])
	cut := fmt.Sprintf(
		"%s\n[… about %d tokens of output omitted; print less, or set max_output_tokens …]\n%s",
		head,
		omitted,
		tail,
	)
	return append([]ai.Part{ai.TextPart(cut)}, images...)
}

// tokenPrefix returns the longest prefix of s, cut at a character boundary,
// whose estimated tokens fit in budget. The estimate grows with the prefix,
// so it is found by binary search.
func tokenPrefix(s string, budget int) string {
	back := func(i int) int {
		for i > 0 && i < len(s) && !utf8.RuneStart(s[i]) {
			i--
		}
		return i
	}
	n := sort.Search(len(s)+1, func(i int) bool { return ai.EstimateTextTokens(s[:back(i)]) > budget })
	return s[:back(max(n-1, 0))]
}

// tokenSuffix returns the longest suffix of s, cut at a character boundary,
// whose estimated tokens fit in budget. The estimate shrinks as the start
// moves right, so it is found by binary search.
func tokenSuffix(s string, budget int) string {
	forward := func(i int) int {
		for i < len(s) && !utf8.RuneStart(s[i]) {
			i++
		}
		return i
	}
	n := sort.Search(len(s)+1, func(i int) bool { return ai.EstimateTextTokens(s[forward(i):]) <= budget })
	return s[forward(n):]
}
