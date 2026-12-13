// Command mcp is a terminal assistant whose tools come from Model Context
// Protocol servers. The servers are configured as in Claude Desktop:
//
//	{
//	  "mcpServers": {
//	    "fs": {
//	      "command": "npx",
//	      "args": ["-y", "@modelcontextprotocol/server-filesystem", "${HOME}/notes"]
//	    },
//	    "github": {
//	      "url": "https://api.githubcopilot.com/mcp/",
//	      "headers": {"Authorization": "Bearer ${GITHUB_TOKEN}"}
//	    }
//	  }
//	}
//
// A server with a command runs as a child process speaking over stdin and
// stdout (its stderr goes to -dir/logs/<name>.log); one with a url is
// reached over Streamable HTTP, or over SSE with "type": "sse". ${VAR} in
// command, args, env, url and headers is read from the environment, so
// secrets stay out of the file. "disabled": true leaves a server out.
//
// Tools a server marks read-only run at once. Every other call waits for
// your approval: y allows it, a allows that tool for the rest of the
// conversation, anything else declines it and is passed to the assistant as
// the reason. Approvals are durable: quit at the question (Ctrl-D) and it is
// asked again when the program starts.
//
// The assistant may also ask you a question (the ask_user tool): type the
// answer or the number of an option; an empty line declines. A question
// waiting when you quit is asked again too.
//
// -deny and -allow take comma-separated patterns of tool names as /tools
// lists them, where * matches any run of characters (mcp__github__delete_*).
// A denied tool is blocked, and -deny wins over -allow; with -allow, the
// server tools it does not match are blocked.
//
// When a tool's outcome is unknown (the server stopped answering after the
// call was sent), the turn stops at once: the calls after it do not run and
// the assistant is not asked to go on, so it cannot repeat something that
// may already have happened. Check, then tell the assistant what you found.
//
// A server that cannot be reached is reported and left out; the
// conversation goes on with the others. Model calls that fail before the
// reply starts (an overloaded server, a dropped connection) are retried.
//
// Usage:
//
//	export ANTHROPIC_API_KEY=...   # or OPENAI_API_KEY (and OPENAI_BASE_URL), OPENROUTER_API_KEY,
//	                               # AZURE_OPENAI_API_KEY, GEMINI_API_KEY…
//	go run ./examples/mcp [-config mcp.json] [-dir $TMPDIR/harness/mcp] \
//	    [-provider anthropic|openai|openai-codex|openrouter|azure|bedrock|google|deepseek] [-model ID] \
//	    [-allow PATTERNS] [-deny PATTERNS]
//
// Type /tools to list the tools. Enter sends a message and Ctrl-D quits.
// Ctrl-C stops a reply in progress, records it as aborted, and quits. Use
// one process per -dir.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	xterm "golang.org/x/term"
	"golang.org/x/text/width"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/provider"
	"github.com/xlanstar/harness/ai/retry"
	"github.com/xlanstar/harness/extension/approval"
	"github.com/xlanstar/harness/extension/askuser"
	"github.com/xlanstar/harness/extension/compact"
	"github.com/xlanstar/harness/extension/mcp"
	"github.com/xlanstar/harness/extension/policy"
	"github.com/xlanstar/harness/extension/rules"
	"github.com/xlanstar/harness/extension/toolresult"
	"github.com/xlanstar/harness/extension/uncertain"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/filestore"
)

func main() {
	config := flag.String("config", "mcp.json", "file listing the MCP servers")
	// Outside the working directory, which is often a repository.
	dir := flag.String("dir", filepath.Join(os.TempDir(), "harness", "mcp"),
		"directory where the conversation and server logs are stored")
	connectTimeout := flag.Duration("connect-timeout", 30*time.Second, "time limit for connecting to one server")
	callTimeout := flag.Duration("call-timeout", mcp.DefaultTimeout, "time limit of a tool call without progress")
	providerName := flag.String("provider", "",
		"anthropic, openai, openai-codex, openrouter, azure, bedrock, google or deepseek (default: whichever API key is set)")
	model := flag.String("model", "", "model ID (default: the provider's default)")
	allow := flag.String("allow", "", "comma-separated patterns of the server tools to allow (default: all)")
	deny := flag.String("deny", "", "comma-separated patterns of the tools to block")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, options{
		configPath:     *config,
		dir:            *dir,
		connectTimeout: *connectTimeout,
		callTimeout:    *callTimeout,
		providerName:   *providerName,
		modelID:        *model,
		policyGate:     toolPolicy(*allow, *deny),
	})
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "mcp:", err)
		os.Exit(1)
	}
}

type options struct {
	configPath     string
	dir            string
	connectTimeout time.Duration // per server
	callTimeout    time.Duration // per tool call without progress
	providerName   string
	modelID        string
	policyGate     policy.Gate
}

func run(ctx context.Context, opts options) (err error) {
	// The SDK's own retries are turned off: retry.Wrap repeats the call
	// instead, and the two would multiply.
	model, err := provider.FromEnv(opts.providerName, opts.modelID, provider.WithMaxRetries(0))
	if err != nil {
		return err
	}
	model = retry.Wrap(model, retry.Policy{
		OnRetry: func(_ context.Context, n int, delay time.Duration, err error) {
			fmt.Fprintf(os.Stderr, "  (retry %d in %s: %v)\n", n, delay.Round(time.Second), err)
		},
	})
	cfg, err := loadConfig(opts.configPath)
	if err != nil {
		return err
	}
	store, err := filestore.Open(opts.dir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()

	// Connecting is I/O, so it happens here, before Open; the extension only
	// registers the tools the servers listed.
	servers, closeServers := connectAll(ctx, cfg, filepath.Join(opts.dir, "logs"), opts.connectTimeout)
	defer closeServers()
	tools := mcp.Tools{Servers: servers, Timeout: opts.callTimeout}
	// Every tool its server does not mark read-only waits for the user. A
	// tool marked not destructive may still add things (an issue, a
	// message), so that hint is not enough.
	approvalGate := approval.Gate{Needs: func(s agent.ToolSpec) bool { return !s.Annotations.ReadOnly }}

	exts := []session.Extension{
		uncertain.Stop{},
		assistant{model: model},
		tools,
		askuser.Tool{},
		opts.policyGate, // before the approval gate: blocked calls are not asked about
		approvalGate,
		toolresult.Truncator{MaxBytes: 32 << 10, MaxLines: 1000}, // keep big results out of the context
		compact.Compactor{Compact: compact.Model(model), OnFailure: compactionFailed},
	}
	exts = append(exts, rules.Collect(nil, exts...)) // the approval gate tells the model about approvals
	sess, err := session.Open(ctx, store, session.Latest, exts...)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	t := &term{
		w:            os.Stdout,
		input:        newLineReader(ctx, os.Stdin, os.Stdout),
		policyGate:   opts.policyGate,
		approvalGate: approvalGate,
	}
	t.printf("%d tools from %d servers. Type /tools to list them.\n", len(tools.Specs()), len(servers))

	// Recovery: finish an interrupted turn or ask the approvals and
	// questions that were waiting when the program last stopped.
	if err := t.turn(ctx, sess); err != nil {
		return ignoreQuit(err)
	}
	for {
		text, err := t.ask(ctx, "> ")
		if err != nil {
			return ignoreQuit(err)
		}
		switch text {
		case "":
			continue
		case "/tools":
			t.listTools(sess.State(), tools.Specs())
			continue
		}
		if err := sess.Do(ctx, session.Send{Msg: ai.UserText(text)}); err != nil {
			return err
		}
		if err := t.turn(ctx, sess); err != nil {
			return ignoreQuit(err)
		}
	}
}

// toolPolicy blocks the tools of -deny and, when -allow is set, the server
// tools it does not match. The first rule that matches decides.
func toolPolicy(allow, deny string) policy.Gate {
	var checks []policy.Rule
	for _, p := range splitPatterns(deny) {
		checks = append(checks, policy.Rule{Tool: p, Decision: policy.DecisionDeny})
	}
	if allowed := splitPatterns(allow); len(allowed) > 0 {
		for _, p := range allowed {
			checks = append(checks, policy.Rule{Tool: p, Decision: policy.DecisionAllow})
		}
		checks = append(checks, policy.Rule{Tool: "mcp__*", Decision: policy.DecisionDeny}) // the other server tools
	}
	return policy.Gate{Rules: checks, Fallback: policy.DecisionAllow}
}

func splitPatterns(commaSeparated string) []string {
	var out []string
	for p := range strings.SplitSeq(commaSeparated, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// errQuit means the user left: end of input or Ctrl-C.
var errQuit = errors.New("quit")

func ignoreQuit(err error) error {
	if errors.Is(err, errQuit) {
		return nil
	}
	return err
}

// serverConfig is one entry of mcpServers.
type serverConfig struct {
	Type     string            `json:"type,omitempty"` // "stdio", "http" or "sse"; default from command or url
	Command  string            `json:"command,omitempty"`
	Args     []string          `json:"args,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	URL      string            `json:"url,omitempty"`
	Headers  map[string]string `json:"headers,omitempty"`
	Disabled bool              `json:"disabled,omitempty"`
}

type config struct {
	Servers map[string]serverConfig `json:"mcpServers"`
}

func loadConfig(path string) (config, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: the configuration the user chose
	if err != nil {
		return config{}, err
	}
	var cfg config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return config{}, fmt.Errorf("%s: %w", path, err)
	}
	if len(cfg.Servers) == 0 {
		return config{}, fmt.Errorf("%s: no servers in mcpServers", path)
	}
	return cfg, nil
}

// connectAll connects to the enabled servers in parallel. Servers that fail
// are reported on stderr and left out. The servers are returned in name
// order, so the tool list, and with it the prompt cache, is the same on
// every start.
func connectAll(ctx context.Context, cfg config, logDir string, timeout time.Duration) ([]*mcp.Server, func()) {
	names := slices.Sorted(maps.Keys(cfg.Servers))
	servers := make([]*mcp.Server, len(names))
	logFiles := make([]io.Closer, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		serverCfg := cfg.Servers[name]
		if serverCfg.Disabled {
			continue
		}
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			srv, logFile, err := connect(ctx, name, serverCfg, logDir)
			if err != nil {
				fmt.Fprintf(os.Stderr, "mcp: warning: server %s left out: %v\n", name, err)
				return
			}
			servers[i], logFiles[i] = srv, logFile
		})
	}
	wg.Wait()

	var connected []*mcp.Server
	for _, srv := range servers {
		if srv != nil {
			connected = append(connected, srv)
		}
	}
	return connected, func() {
		for i, srv := range servers {
			if srv != nil {
				// Stopping a stdio server often reports how it exited;
				// there is nothing to do about it at shutdown.
				_ = srv.Close()
			}
			if logFiles[i] != nil {
				_ = logFiles[i].Close()
			}
		}
	}
}

// connect connects to one server. The returned closer is the log file of a
// stdio server, nil otherwise.
func connect(ctx context.Context, name string, cfg serverConfig, logDir string) (*mcp.Server, io.Closer, error) {
	if !serverName.MatchString(name) {
		return nil, nil, errors.New("invalid name: use letters, digits, _ and -")
	}
	kind := cfg.Type
	if kind == "" {
		kind = "stdio"
		if cfg.URL != "" {
			kind = "http"
		}
	}
	switch kind {
	case "stdio":
		return connectStdio(ctx, name, cfg, logDir)
	case "http", "streamable-http", "sse":
		srv, err := connectHTTP(ctx, name, cfg, kind == "sse")
		return srv, nil, err
	}
	return nil, nil, fmt.Errorf("unknown type %q: want stdio, http or sse", cfg.Type)
}

func connectStdio(ctx context.Context, name string, cfg serverConfig, logDir string) (*mcp.Server, io.Closer, error) {
	command, err := expand(cfg.Command)
	if err != nil {
		return nil, nil, err
	}
	if command == "" {
		return nil, nil, errors.New("no command")
	}
	args := make([]string, len(cfg.Args))
	for i, a := range cfg.Args {
		if args[i], err = expand(a); err != nil {
			return nil, nil, err
		}
	}
	env := os.Environ()
	for _, k := range slices.Sorted(maps.Keys(cfg.Env)) {
		v, err := expand(cfg.Env[k])
		if err != nil {
			return nil, nil, err
		}
		env = append(env, k+"="+v)
	}
	if err := os.MkdirAll(logDir, 0o750); err != nil {
		return nil, nil, err
	}
	logPath := filepath.Join(logDir, name+".log")
	logFlags := os.O_WRONLY | os.O_CREATE | os.O_APPEND
	logFile, err := os.OpenFile(logPath, logFlags, 0o600) //nolint:gosec // G304: the name is checked by serverName
	if err != nil {
		return nil, nil, err
	}
	// ctx only bounds connecting, while the server lives until Close.
	serverCtx := context.WithoutCancel(ctx)
	cmd := exec.CommandContext(serverCtx, command, args...) //nolint:gosec // G204: the command the user configured
	cmd.Env = env
	cmd.Stderr = logFile
	srv, err := mcp.Connect(ctx, name, &sdk.CommandTransport{Command: cmd}, nil)
	if err != nil {
		_ = logFile.Close()
		return nil, nil, fmt.Errorf("%w (see %s)", err, logFile.Name())
	}
	return srv, logFile, nil
}

func connectHTTP(ctx context.Context, name string, cfg serverConfig, isSSE bool) (*mcp.Server, error) {
	endpoint, err := expand(cfg.URL)
	if err != nil {
		return nil, err
	}
	if endpoint == "" {
		return nil, errors.New("no url")
	}
	header := http.Header{}
	for k, v := range cfg.Headers {
		if v, err = expand(v); err != nil {
			return nil, err
		}
		header.Set(k, v)
	}
	client := mcpHTTPClient(header)
	var transport sdk.Transport = &sdk.StreamableClientTransport{Endpoint: endpoint, HTTPClient: client}
	if isSSE {
		transport = &sdk.SSEClientTransport{Endpoint: endpoint, HTTPClient: client}
	}
	return mcp.Connect(ctx, name, transport, nil)
}

// serverName is what mcp.Connect accepts; it also keeps log file names in
// logDir.
var serverName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

var envVar = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expand replaces ${VAR} with the value of the environment variable VAR. An
// unset variable is an error: an empty token would fail later, and less
// clearly.
func expand(s string) (string, error) {
	var missing []string
	out := envVar.ReplaceAllStringFunc(s, func(match string) string {
		name := match[len("${") : len(match)-len("}")]
		v, ok := os.LookupEnv(name)
		if !ok && !slices.Contains(missing, name) {
			missing = append(missing, name)
		}
		return v
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("environment variable %s is not set", strings.Join(missing, ", "))
	}
	return out, nil
}

// mcpHTTPClient sends header with every request. There is no overall
// timeout: a call's response, and the server's event stream, may stay open
// for long.
func mcpHTTPClient(header http.Header) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = time.Minute
	return &http.Client{Transport: headerTransport{base: transport, header: header}}
}

type headerTransport struct {
	base   http.RoundTripper
	header http.Header
}

func (h headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context()) // a RoundTripper must not modify the request
	maps.Copy(req.Header, h.header)
	return h.base.RoundTrip(req)
}

// assistant is the agent: a model and its instructions. The servers'
// own instructions are added by mcp.Tools.
type assistant struct {
	model ai.ChatModel
}

func (assistant) Name() string { return "assistant" }

func (a assistant) Install(b *session.Builder) error {
	b.AddModel("main", a.model)
	b.AddSection("system", "You are a helpful assistant. Use your tools to look things up and get things done "+
		"instead of guessing. Be concise.")
	return nil
}

// term renders a session on a terminal and asks the user questions.
type term struct {
	w            io.Writer
	input        *lineReader
	policyGate   policy.Gate
	approvalGate approval.Gate
	isMidLine    bool
}

func (t *term) printf(format string, args ...any) {
	_, _ = fmt.Fprintf(t.w, format, args...) // nowhere to report a broken terminal
}

func (t *term) endLine() {
	if t.isMidLine {
		t.printf("\n")
		t.isMidLine = false
	}
}

// ask prints prompt and waits for a line; errQuit at end of input or Ctrl-C.
func (t *term) ask(ctx context.Context, prompt string) (string, error) {
	if line, ok := t.input.readLine(ctx, prompt); ok {
		return strings.TrimSpace(line), nil
	}
	t.printf("\n")
	return "", errQuit
}

func (t *term) listTools(st session.State, specs []agent.ToolSpec) {
	if len(specs) == 0 {
		t.printf("  no tools: check the configuration and the warnings above\n")
		return
	}
	for _, s := range specs {
		mark := "  "
		switch {
		case !t.policyGate.Allows(s):
			mark = "x " // blocked
		case !t.approvalGate.Requires(s):
			mark = "r " // read-only
		case approval.IsAllowed(st, s.Name):
			mark = "a " // allowed for this conversation
		}
		t.printf("  %s%s  %s\n", mark, s.Name, oneLine(s.Description, 80))
	}
	t.printf("  (x: blocked; r: read-only, runs at once; a: allowed for this conversation; others ask first)\n")
}

// turn runs the agent until the turn ends, asking for approvals and answers
// whenever it pauses. A failed model call ends the turn but not the program;
// a failed store write does.
func (t *term) turn(ctx context.Context, sess *session.Session) error {
	for {
		var last agent.Event
		for ev, err := range sess.Run(ctx) {
			if err != nil {
				t.endLine()
				if errors.As(err, new(*session.StoreError)) {
					return err
				}
				t.printf("error: %v\n", err)
				return nil
			}
			t.show(ev)
			last = ev
		}
		st := sess.State()
		isWaitingForUser := last.Reason == session.ReasonSuspended && len(approval.Waiting(st))+len(askuser.Waiting(st)) > 0
		if !isWaitingForUser {
			return nil
		}
		// The calls not answered keep waiting; they are asked again on
		// restart.
		if err := approval.Answer(ctx, sess, t.approve); err != nil {
			return err
		}
		if err := askuser.Answer(ctx, sess, t.question); err != nil {
			return err
		}
	}
}

// question asks one of the assistant's questions until the answer is one
// the tool accepts. A number picks the option at that position, unless the
// number is itself an option.
func (t *term) question(ctx context.Context, q askuser.Question) (askuser.Reply, error) {
	t.endLine()
	t.printf("\n  %s\n", q.Text)
	for i, option := range q.Options {
		t.printf("    %d. %s\n", i+1, option)
	}
	prompt := "  answer (empty line to decline): "
	if q.OptionsOnly && len(q.Options) > 0 {
		prompt = "  choose a number (empty line to decline): "
	}
	for {
		text, err := t.ask(ctx, prompt)
		if err != nil || text == "" {
			return askuser.Reply{Declined: true}, err
		}
		answer, ok := q.Match(text)
		n, err := strconv.Atoi(text)
		isOptionNumber := err == nil && n >= 1 && n <= len(q.Options)
		if isOptionNumber && !slices.Contains(q.Options, answer) {
			answer, ok = q.Options[n-1], true
		}
		if ok {
			return askuser.Reply{Answer: answer}, nil
		}
		t.printf("  choose one of the options\n")
	}
}

func (t *term) approve(ctx context.Context, call session.PendingCall) (approval.Decision, error) {
	t.endLine()
	t.printf("\n  %s\n%s\n", call.Name, prettyArgs(call.Args))
	answer, err := t.ask(ctx, "  allow? [y]es, [a]lways allow this tool, [N]o or say why not: ")
	if err != nil {
		return approval.Decision{}, err
	}
	switch strings.ToLower(answer) {
	case "y", "yes":
		return approval.Decision{Approved: true}, nil
	case "a", "always":
		return approval.Decision{Always: true}, nil
	case "n", "no":
		answer = ""
	}
	return approval.Decision{Reason: answer}, nil
}

const maxArgLines = 30

// prettyArgs shows a call's arguments indented, at most maxArgLines lines.
// json.Indent keeps the keys in the model's order and leaves & < > as
// they are, where a round trip through any would sort them and escape them.
func prettyArgs(args json.RawMessage) string {
	const indent = "    "
	var b bytes.Buffer
	b.WriteString(indent)
	if json.Indent(&b, args, indent, "  ") != nil {
		b.Truncate(len(indent)) // not JSON: show it as it is
		b.Write(args)
	}
	head, more := headLines(b.String(), maxArgLines)
	if more > 0 {
		return fmt.Sprintf("%s\n%s… %d more lines", head, indent, more)
	}
	return head
}

// headLines returns the first n (> 0) lines of s and how many lines follow
// them, without splitting the rest of s.
func headLines(s string, n int) (head string, more int) {
	var end int
	for range n {
		i := strings.IndexByte(s[end:], '\n')
		if i < 0 {
			return s, 0
		}
		end += i + 1
	}
	return s[:end-1], strings.Count(s[end:], "\n") + 1
}

func (t *term) show(ev agent.Event) {
	switch ev.Kind {
	case agent.EventTextDelta:
		if !ev.Thinking && ev.Text != "" {
			t.printf("%s", ev.Text)
			t.isMidLine = !strings.HasSuffix(ev.Text, "\n")
		}
	case agent.EventToolUpdate:
		if ev.Result != nil { // progress notifications of the server
			t.endLine()
			t.printf("  … %s: %s\n", ev.Tool, oneLine(ev.Result.Text(), 100))
		}
	case agent.EventToolDone:
		t.endLine()
		mark := "✓"
		if ev.Result.IsError {
			mark = "✗"
		}
		t.printf("  %s %s: %s\n", mark, ev.Tool, oneLine(ev.Result.Text(), 100))
	case agent.EventCompacted:
		t.endLine()
		t.printf("  (older messages summarized to fit the context window)\n")
	case agent.EventDone:
		t.endLine()
		switch ev.Reason {
		case session.ReasonAborted:
			t.printf("  (stopped)\n")
		case session.ReasonError:
			t.printf("error: %v\n", ev.Err)
		case uncertain.Reason:
			t.printf("  (stopped: a tool's outcome is unknown; check what it did, then tell the assistant)\n")
		}
	}
}

// oneLine collapses the whitespace of s to single spaces and cuts it after
// limit runes, marking the cut with "…". It stops reading at the cut, so a
// 32 KiB tool result costs no more than the line printed for it.
func oneLine(s string, limit int) string {
	var b strings.Builder
	var runesWritten int
	for field := range strings.FieldsSeq(s) {
		if runesWritten > 0 {
			if runesWritten == limit {
				b.WriteString("…")
				return b.String()
			}
			b.WriteByte(' ')
			runesWritten++
		}
		for runeStart := range field {
			if runesWritten == limit {
				b.WriteString(field[:runeStart])
				b.WriteString("…")
				return b.String()
			}
			runesWritten++
		}
		b.WriteString(field)
	}
	return b.String()
}

// lineReader reads the user's lines. On a terminal it edits each line
// itself, in raw mode: the terminal's own editing erases one column per
// character, so Backspace leaves half of a wide (CJK) character on screen
// and the cursor out of place. The terminal is raw only while a line is
// read, so output printed in between keeps its newline translation and
// Ctrl-C its signal.
type lineReader struct {
	w       io.Writer
	inFd    int
	outFd   int
	isTTY   bool
	prompts chan string
	lines   chan string
	done    chan struct{} // closed at end of input

	mu        sync.Mutex
	cooked    *xterm.State // set while the terminal is raw
	isStopped bool         // readLine gave up: the terminal must stay cooked
}

// newLineReader reads lines from in until ctx ends; prompts and the line
// being edited are written to out.
func newLineReader(ctx context.Context, in, out *os.File) *lineReader {
	l := &lineReader{
		w:       out,
		inFd:    int(in.Fd()),
		outFd:   int(out.Fd()),
		prompts: make(chan string),
		lines:   make(chan string),
		done:    make(chan struct{}),
	}
	l.isTTY = xterm.IsTerminal(l.inFd) && xterm.IsTerminal(l.outFd)
	go l.serve(ctx, in)
	return l
}

// readLine prints prompt and waits for a line; false at end of input,
// Ctrl-D or Ctrl-C on the terminal, or when ctx ends.
func (l *lineReader) readLine(ctx context.Context, prompt string) (string, bool) {
	select {
	case l.prompts <- prompt:
	case <-l.done:
		return "", false
	case <-ctx.Done():
		return "", false
	}
	select {
	case line := <-l.lines:
		return line, true
	case <-l.done:
		return "", false
	case <-ctx.Done():
		l.stop() // the key that ends the edit may never come
		return "", false
	}
}

// serve reads a line for each prompt. The reader is kept between lines, so
// keys typed ahead or pasted after a newline go to the next line.
func (l *lineReader) serve(ctx context.Context, in io.Reader) {
	defer close(l.done)
	keys := bufio.NewReader(in)
	for {
		var prompt string
		select {
		case prompt = <-l.prompts:
		case <-ctx.Done():
			return
		}
		line, err := l.read(keys, prompt)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				fmt.Fprintln(os.Stderr, "mcp: read input:", err)
			}
			return
		}
		select {
		case l.lines <- line:
		case <-ctx.Done():
			return
		}
	}
}

func (l *lineReader) read(keys *bufio.Reader, prompt string) (string, error) {
	if l.isTTY {
		return l.edit(keys, prompt)
	}
	_, _ = io.WriteString(l.w, prompt)
	line, err := keys.ReadString('\n')
	if errors.Is(err, io.EOF) && line != "" {
		err = nil // the last line has no newline
	}
	return strings.TrimSuffix(line, "\n"), err
}

// Control characters a raw terminal sends for these keys.
const (
	keyCtrlC     = 0x03
	keyCtrlD     = 0x04
	keyCtrlU     = 0x15
	keyCtrlW     = 0x17
	keyEscape    = 0x1b
	keyBackspace = 0x7f
)

// edit reads keys until Enter. Ctrl-D on an empty line and Ctrl-C end the
// input as io.EOF.
func (l *lineReader) edit(keys *bufio.Reader, prompt string) (string, error) {
	if err := l.makeRaw(); err != nil {
		return "", err
	}
	defer l.restore()
	var line []rune
	var row int
	var isDrawn bool
	for {
		// A paste arrives in one read: draw once it is all in, not per key.
		if !isDrawn && keys.Buffered() == 0 {
			row = l.draw(prompt, line, row)
			isDrawn = true
		}
		key, _, err := keys.ReadRune()
		if err != nil {
			return "", err
		}
		length := len(line)
		switch key {
		case '\r', '\n':
			l.draw(prompt, line, row)
			_, _ = io.WriteString(l.w, "\r\n") // raw mode does not turn "\n" into "\r\n"
			return string(line), nil
		case keyBackspace, '\b':
			line = line[:max(len(line)-1, 0)]
		case keyCtrlW:
			line = []rune(strings.TrimRightFunc(strings.TrimRightFunc(string(line), unicode.IsSpace), isNotSpace))
		case keyCtrlU:
			line = nil
		case keyCtrlC:
			l.draw(prompt, line, row)
			return "", io.EOF
		case keyCtrlD:
			if len(line) == 0 {
				l.draw(prompt, line, row)
				return "", io.EOF
			}
		case keyEscape: // an arrow key, for instance: ignored
			skipEscape(keys)
		default:
			if unicode.IsPrint(key) {
				line = append(line, key)
			}
		}
		if len(line) != length {
			isDrawn = false
		}
	}
}

func isNotSpace(r rune) bool { return !unicode.IsSpace(r) }

// skipEscape reads the rest of an escape sequence ("\x1b[A", "\x1bOP"…).
func skipEscape(keys *bufio.Reader) {
	key, _, err := keys.ReadRune()
	isIntroducer := key == '[' || key == 'O'
	if err != nil || !isIntroducer {
		return
	}
	for {
		key, _, err = keys.ReadRune()
		isFinalByte := key >= 0x40 && key <= 0x7e
		if err != nil || isFinalByte {
			return
		}
	}
}

// draw rewrites the prompt and line, starting row rows above the cursor,
// and returns the row the cursor ends on. The rows are counted because a
// long line wraps, and "\r" alone returns only to the start of the last row.
func (l *lineReader) draw(prompt string, line []rune, row int) int {
	var b strings.Builder
	b.WriteByte('\r')
	if row > 0 {
		fmt.Fprintf(&b, "\x1b[%dA", row)
	}
	b.WriteString("\x1b[J") // clear to the end of the screen
	b.WriteString(prompt)
	b.WriteString(string(line))
	_, _ = io.WriteString(l.w, b.String()) // nowhere to report a broken terminal
	cols, _, err := xterm.GetSize(l.outFd)
	if err != nil {
		cols = 80
	}
	return cursorRow(prompt+string(line), cols)
}

// cursorRow returns the row the cursor is on after s is written from the
// start of a row cols columns wide. A character that does not fit wraps
// whole, and the cursor stays on a full row until the next character.
func cursorRow(s string, cols int) int {
	var row, col int
	for _, r := range s {
		w := runeWidth(r)
		if col > 0 && col+w > cols {
			row++
			col = 0
		}
		col += w
	}
	return row
}

// runeWidth returns the columns r takes on a terminal: two for wide (CJK)
// characters, none for combining marks.
func runeWidth(r rune) int {
	if unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf) {
		return 0
	}
	switch width.LookupRune(r).Kind() {
	case width.EastAsianWide, width.EastAsianFullwidth:
		return 2
	}
	return 1
}

func (l *lineReader) makeRaw() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.isStopped {
		return io.EOF
	}
	cooked, err := xterm.MakeRaw(l.inFd)
	if err != nil {
		return err
	}
	l.cooked = cooked
	return nil
}

func (l *lineReader) restore() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.restoreLocked()
}

func (l *lineReader) restoreLocked() {
	if l.cooked != nil {
		_ = xterm.Restore(l.inFd, l.cooked) // nowhere to report a broken terminal
		l.cooked = nil
	}
}

// stop restores the terminal for good, even while serve waits for a key.
func (l *lineReader) stop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.isStopped = true
	l.restoreLocked()
}

// compactionFailed tells the user an automatic compaction failed. The turn
// goes on; the compaction is not tried again in this turn.
func compactionFailed(_ context.Context, err error) {
	fmt.Fprintf(os.Stderr, "  (compaction failed: %v)\n", err)
}
