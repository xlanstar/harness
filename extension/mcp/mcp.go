// Package mcp makes the tools of Model Context Protocol servers available to
// a session. It uses the official Go SDK
// (github.com/modelcontextprotocol/go-sdk) for the protocol and its
// transports, and follows the MCP support of pi (earendil-works/pi).
//
// Connecting is I/O, so it happens in the application, before Open; the
// extension only registers the tools listed when the server connected:
//
//	srv, err := mcp.Connect(ctx, "fs", &sdk.CommandTransport{
//		Command: exec.Command("npx", "-y", "@modelcontextprotocol/server-filesystem", "."),
//	}, nil)
//	if err != nil { ... }
//	defer srv.Close()
//
//	tools := mcp.Tools{Servers: []*mcp.Server{srv}}
//	sess, err := session.Open(ctx, store, head, model, tools)
//
// A Server is a long-lived connection owned by the application; any number
// of sessions may share it. Use sdk.StreamableClientTransport for remote
// servers.
//
// # Tools
//
// Each MCP tool becomes a tool named mcp__<server>__<tool>, where every
// character other than letters, digits and "_" becomes "_" (so the name is
// also the identifier codemode scripts call it by). Names longer than 64
// characters, or that collide after this, get a hash suffix.
//
// The server's annotations become agent.Annotations with MCP defaults, so a
// ToolGate can require approval for destructive tools. Read-only and
// idempotent tools are ReplaySafe; others are not run again after a crash.
//
// Results become text and image parts; audio, resource links and binary
// resources become short text notes. Structured content is the result's
// Data, which codemode scripts receive. A tool error (isError) is an error
// result; a protocol error or a timeout is too. A failure after the request
// may have reached the server (a timeout, cancellation or broken connection)
// is ambiguous (agent.IsAmbiguous): the tool may have run.
//
// # Exposure
//
// With ExposureDeferred, the tools are not declared to the model. Scripts
// of extension/codemode still call them, which keeps many MCP tools out of
// the context: pass Tools.Specs to codemode.Tool.Declared to list them in
// the codemode description, or let scripts find them with searchTools.
package mcp

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/session"
)

// DefaultTimeout is the Tools.Timeout used when it is zero.
const DefaultTimeout = 60 * time.Second

// Section is the name of the section Install adds with the servers'
// instructions.
const Section = "mcp"

// maxToolNameLen is the longest tool name providers accept.
const maxToolNameLen = 64

var serverNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// ConnectOptions configure Connect.
type ConnectOptions struct {
	// ClientInfo is the name and version sent to the server (default
	// "futurenestit-ai").
	ClientInfo *sdk.Implementation
	// Logger logs client activity. Optional.
	Logger *slog.Logger
}

// Server is a connected MCP server and the tools it lists. It is safe for
// concurrent use.
type Server struct {
	name             string
	session          *sdk.ClientSession
	progressHandlers sync.Map // progress token → func(*sdk.ProgressNotificationParams)
	progressSeq      atomic.Uint64

	mu    sync.RWMutex
	tools []*sdk.Tool
}

// Connect connects to an MCP server over t and lists its tools. name
// identifies the server in tool names; it may contain letters, digits, "_"
// and "-".
func Connect(ctx context.Context, name string, t sdk.Transport, opts *ConnectOptions) (*Server, error) {
	if !serverNamePattern.MatchString(name) {
		return nil, fmt.Errorf("mcp: invalid server name %q (use letters, digits, _ and -)", name)
	}
	if opts == nil {
		opts = &ConnectOptions{}
	}
	impl := opts.ClientInfo
	if impl == nil {
		impl = &sdk.Implementation{Name: "futurenestit-ai", Version: "0.1.0"}
	}
	s := &Server{name: name}
	client := sdk.NewClient(impl, &sdk.ClientOptions{
		Logger: opts.Logger,
		ProgressNotificationHandler: func(_ context.Context, req *sdk.ProgressNotificationClientRequest) {
			if req == nil || req.Params == nil {
				return
			}
			if fn, ok := s.progressHandlers.Load(fmt.Sprint(req.Params.ProgressToken)); ok {
				fn.(func(*sdk.ProgressNotificationParams))(req.Params)
			}
		},
	})
	clientSession, err := client.Connect(ctx, t, nil)
	if err != nil {
		return nil, fmt.Errorf("mcp: connect %s: %w", name, err)
	}
	s.session = clientSession
	if err := s.Refresh(ctx); err != nil {
		_ = clientSession.Close()
		return nil, err
	}
	return s, nil
}

// Name returns the server name given to Connect.
func (s *Server) Name() string { return s.name }

// Session returns the underlying client session, for prompts, resources and
// other requests this package does not wrap.
func (s *Server) Session() *sdk.ClientSession { return s.session }

// Instructions returns the instructions the server sent when it connected.
func (s *Server) Instructions() string {
	if r := s.session.InitializeResult(); r != nil {
		return strings.TrimSpace(r.Instructions)
	}
	return ""
}

// Tools returns the tools listed by the last Connect or Refresh.
func (s *Server) Tools() []*sdk.Tool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.tools)
}

// Refresh lists the tools again, for example after the server notified that
// its tool list changed. Sessions opened afterwards see the new list.
func (s *Server) Refresh(ctx context.Context) error {
	var tools []*sdk.Tool
	for t, err := range s.session.Tools(ctx, nil) {
		if err != nil {
			return fmt.Errorf("mcp: list tools of %s: %w", s.name, err)
		}
		tools = append(tools, t)
	}
	s.mu.Lock()
	s.tools = tools
	s.mu.Unlock()
	return nil
}

// Close closes the connection (and stops a stdio server).
func (s *Server) Close() error { return s.session.Close() }

// Tools is the extension that registers the tools of MCP servers.
type Tools struct {
	Servers []*Server
	// Exposure of the tools (default ExposureDirect). ExposureDeferred keeps
	// them out of the model's tool list; codemode scripts still call them.
	Exposure agent.Exposure
	// Timeout of one call, restarted by every progress notification
	// (default 60s; negative: none).
	Timeout time.Duration
}

// Name implements the optional extension name.
func (Tools) Name() string { return "mcp" }

// Install implements session.Extension. It adds the tools and a section with
// the servers' instructions.
func (t Tools) Install(b *session.Builder) error {
	for _, tool := range t.build() {
		b.AddTool(tool)
	}
	if text := t.sectionText(); text != "" {
		b.AddSection(Section, text)
	}
	return nil
}

// Specs returns the specs of the tools Install registers, for example for
// codemode.Tool.Declared.
func (t Tools) Specs() []agent.ToolSpec {
	var out []agent.ToolSpec
	for _, tool := range t.build() {
		out = append(out, tool.Spec())
	}
	return out
}

func (t Tools) build() []*remoteTool {
	timeout := t.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	var out []*remoteTool
	taken := map[string]bool{}
	for _, srv := range t.Servers {
		if srv == nil {
			continue
		}
		for _, remote := range srv.Tools() {
			name := ToolName(srv.name, remote.Name, func(n string) bool { return taken[n] })
			taken[name] = true
			out = append(out, &remoteTool{
				server:  srv,
				remote:  remote,
				spec:    toolSpec(name, srv.name, remote, t.Exposure),
				timeout: timeout,
			})
		}
	}
	return out
}

func (t Tools) sectionText() string {
	var names []string
	var instructions strings.Builder
	for _, srv := range t.Servers {
		if srv == nil {
			continue
		}
		names = append(names, srv.name)
		if text := srv.Instructions(); text != "" {
			fmt.Fprintf(&instructions, "\n## %s\n%s\n", srv.name, text)
		}
	}
	isDeferred := t.Exposure == agent.ExposureDeferred
	if instructions.Len() == 0 && !isDeferred {
		return ""
	}
	head := "Tools named mcp__<server>__<tool> come from these MCP servers."
	if isDeferred {
		head += " They are not in your tool list: call them from a codemode script as " +
			"tools.mcp__<server>__<tool>(args), and find them with searchTools() or describeTool()."
	}
	return "<mcp_servers>\n" + head +
		"\nServers: " + strings.Join(names, ", ") + "\n" +
		instructions.String() + "</mcp_servers>"
}

// ToolName returns mcp__<server>__<tool> with every character other than
// letters, digits and "_" replaced by "_". A name longer than 64 characters,
// or one taken reports as used, is shortened and gets a hash suffix.
func ToolName(server, tool string, taken func(string) bool) string {
	name := []byte("mcp__" + server + "__" + tool)
	for i, c := range name {
		if !isIdentByte(c) {
			name[i] = '_'
		}
	}
	isWithinLimit := len(name) <= maxToolNameLen
	if isWithinLimit && (taken == nil || !taken(string(name))) {
		return string(name)
	}
	sum := sha256.Sum256([]byte(server + "\x00" + tool))
	suffix := hex.EncodeToString(sum[:4])
	return string(name[:min(len(name), maxToolNameLen-len(suffix)-1)]) + "_" + suffix
}

func isIdentByte(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '_'
}

func toolSpec(name, server string, remote *sdk.Tool, exposure agent.Exposure) agent.ToolSpec {
	desc := strings.TrimSpace(remote.Description)
	if desc == "" {
		desc = strings.TrimSpace(remote.Title)
	}
	if desc == "" {
		desc = "Tool " + remote.Name + " of the MCP server " + server + "."
	}
	spec := agent.ToolSpec{
		Name:        name,
		Description: desc,
		Schema:      objectSchema(remote.InputSchema),
		Exposure:    exposure,
	}
	if hints := remote.Annotations; hints != nil {
		spec.Annotations = agent.Annotations{
			ReadOnly:    hints.ReadOnlyHint,
			Destructive: hints.DestructiveHint == nil || *hints.DestructiveHint,
			Idempotent:  hints.IdempotentHint,
			OpenWorld:   hints.OpenWorldHint == nil || *hints.OpenWorldHint,
		}
		if hints.ReadOnlyHint || hints.IdempotentHint {
			spec.Replay = agent.ReplaySafe
		}
	}
	return spec
}

// objectSchema returns the tool's input schema as an object schema with
// properties, which providers require.
func objectSchema(v any) json.RawMessage {
	m, isDecoded := v.(map[string]any)
	if isDecoded {
		// The client decodes schemas into maps of plain JSON values, which
		// encode the same without the round trip that every session
		// opening paid for each tool. Cloned: sessions share the tool.
		m = maps.Clone(m)
	} else {
		m = map[string]any{}
		if raw, err := json.Marshal(v); err == nil {
			_ = json.Unmarshal(raw, &m)
		}
	}
	if m == nil {
		m = map[string]any{}
	}
	m["type"] = "object"
	if _, ok := m["properties"].(map[string]any); !ok {
		m["properties"] = map[string]any{}
	}
	return agent.JSON(m)
}

type remoteTool struct {
	server  *Server
	remote  *sdk.Tool
	spec    agent.ToolSpec
	timeout time.Duration
}

func (t *remoteTool) Spec() agent.ToolSpec { return t.spec }

var errCallTimeout = errors.New("mcp: call timed out")

func (t *remoteTool) Call(ctx context.Context, args json.RawMessage) agent.Result {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var timer *time.Timer
	if t.timeout > 0 {
		timer = time.AfterFunc(t.timeout, func() { cancel(errCallTimeout) })
		defer timer.Stop()
	}

	token := t.server.name + "/" + strconv.FormatUint(t.server.progressSeq.Add(1), 10)
	t.server.progressHandlers.Store(token, func(p *sdk.ProgressNotificationParams) {
		if timer != nil {
			timer.Reset(t.timeout)
		}
		agent.Progress(ctx, agent.TextResult(progressText(p)))
	})
	defer t.server.progressHandlers.Delete(token)

	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	params := &sdk.CallToolParams{Name: t.remote.Name, Arguments: args}
	params.SetProgressToken(token)
	res, err := t.server.session.CallTool(ctx, params)
	if err != nil {
		return t.failed(ctx, err)
	}
	return ToResult(res, t.remote.Name)
}

// failed returns the result of a call that failed with err; it is
// ambiguous when the server may have run the tool.
func (t *remoteTool) failed(ctx context.Context, err error) agent.Result {
	msg := fmt.Sprintf("MCP server %s: %v", t.server.name, err)
	if errors.Is(context.Cause(ctx), errCallTimeout) {
		msg = fmt.Sprintf("MCP tool %s of %s timed out after %s without progress",
			t.remote.Name, t.server.name, t.timeout)
	}
	if !mayHaveRun(err) {
		return agent.ErrorResult(msg)
	}
	return agent.ResultFromError(fmt.Errorf("%s; the server may have run it (%w)", msg, agent.ErrOutcomeUnknown))
}

// mayHaveRun reports whether a call that failed with err may have reached
// the server. It did not when the connection was closed before the request
// was written (sdk.ErrConnectionClosed), and the server did not run it when
// the server or transport answered with a JSON-RPC error. Any other failure
// (timeout, cancellation, a connection that broke) may come after the
// request was sent: the SDK does not tell a failed write from a failed read.
func mayHaveRun(err error) bool {
	var rpcErr *jsonrpc.Error
	return !errors.Is(err, sdk.ErrConnectionClosed) && !errors.As(err, &rpcErr)
}

// progressText is the snapshot a progress notification reports: the
// server's message, if any, and the progress so far (agent.Progress takes
// snapshots, and MCP progress replaces the previous one).
func progressText(p *sdk.ProgressNotificationParams) string {
	progress := "progress " + strconv.FormatFloat(p.Progress, 'f', -1, 64)
	if p.Total > 0 {
		progress += "/" + strconv.FormatFloat(p.Total, 'f', -1, 64)
	}
	if p.Message == "" {
		return progress
	}
	return p.Message + " (" + progress + ")"
}

// ToResult turns an MCP tool result into an agent.Result. Adjacent text
// blocks are joined with newlines; structured content becomes Data, and the
// text when there are no content blocks.
func ToResult(res *sdk.CallToolResult, toolName string) agent.Result {
	var parts []ai.Part
	// Adjacent texts are collected and joined once: appending to the last
	// part copied it per block, quadratic in the number of blocks.
	var texts []string
	addText := func(s string) { texts = append(texts, s) }
	flushTexts := func() {
		if len(texts) > 0 {
			parts = append(parts, ai.TextPart(strings.Join(texts, "\n")))
			texts = texts[:0]
		}
	}
	addPart := func(p ai.Part) {
		flushTexts()
		parts = append(parts, p)
	}
	for _, block := range res.Content {
		switch block := block.(type) {
		case *sdk.TextContent:
			addText(block.Text)
		case *sdk.ImageContent:
			addPart(ai.Part{Type: ai.PartImage, MediaType: block.MIMEType, Data: block.Data})
		case *sdk.AudioContent:
			addText("[audio " + block.MIMEType + " omitted]")
		case *sdk.ResourceLink:
			addText(block.Name + ": " + block.URI)
		case *sdk.EmbeddedResource:
			resource := block.Resource
			switch {
			case resource == nil:
			case resource.Blob == nil:
				addText(resource.Text)
			case strings.HasPrefix(resource.MIMEType, "image/"):
				addPart(ai.Part{Type: ai.PartImage, MediaType: resource.MIMEType, Data: resource.Blob})
			default:
				mimeType := cmp.Or(resource.MIMEType, "unknown type")
				addText(fmt.Sprintf("[binary resource %s (%s) omitted]", resource.URI, mimeType))
			}
		default:
			addText(fmt.Sprintf("[unsupported MCP content %T]", block))
		}
	}
	flushTexts()
	var data json.RawMessage
	if res.StructuredContent != nil {
		data = agent.JSON(res.StructuredContent)
	}
	if len(parts) == 0 && data != nil {
		parts = append(parts, ai.TextPart(string(data)))
	}
	if len(parts) == 0 && res.IsError {
		parts = append(parts, ai.TextPart("MCP tool "+toolName+" failed"))
	}
	return agent.Result{Content: parts, Data: data, IsError: res.IsError}
}
