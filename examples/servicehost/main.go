// Command servicehost is a turn executor: an HTTP service that runs one
// agent turn per request with package agent alone, without package session
// (design doc chapter 3).
//
// The conversation belongs upstream, to a controller that sends the whole
// history with every request and keeps it between turns; the service keeps
// nothing. Each fact of a turn is appended to a journal, which stands in for
// the backend's durable log: the journal assigns the sequence number, and
// the turn moves on only once the append is fsynced, its acknowledgement.
// That append is the agent's Commit. The service never recovers from the
// journal: a turn whose last event is not a run_* one was lost (the journal
// failed or the process died), and the controller decides what to do.
//
// The journal's events, one JSON object per line:
//
//   - run_started: the turn was accepted; its model calls follow this event
//   - message_completed: a model reply (error: the model error that cut it short)
//   - tool_started: a tool call is about to run; its seq is the call's
//     idempotency key (agent.StepFrom(ctx).StepID)
//   - tool_completed: its result (outcome: ok, error, unknown, aborted or
//     panicked)
//   - run_completed (reason: stop or max_iterations), run_failed (failure:
//     model_panicked, tool_panicked, context_overflow, refused, transient or
//     error), run_aborted (cause: why it was cancelled)
//
// Tool events carry the call's index in its message, since call IDs may
// repeat. A cancelled turn (shutdown, timeout, client gone) first records an
// aborted result for every call still without one, so the history the
// controller sends next has no tool call without a result.
//
// While the turn runs, the response streams its text as NDJSON lines
// ({"type":"text"}), then {"type":"done"} with the terminal event, or
// {"type":"error"} when the journal failed. These lines are a live view and
// may be lost; the journal is the record.
//
// Usage:
//
//	export ANTHROPIC_API_KEY=...   # or OPENAI_API_KEY (and OPENAI_BASE_URL), OPENROUTER_API_KEY,
//	                               # AZURE_OPENAI_API_KEY, GEMINI_API_KEY…
//	go run ./examples/servicehost [-addr localhost:8080] [-journal $TMPDIR/harness/servicehost/journal.jsonl] \
//	    [-notes $TMPDIR/harness/servicehost/notes] [-provider anthropic|openai|openai-codex|openrouter|azure|bedrock|google|deepseek] [-model ID]
//
//	curl -N localhost:8080/v1/turns -d '{
//	  "runId": "run-1",
//	  "system": "You are a concise assistant.",
//	  "messages": [{"role": "user", "content": [{"type": "text", "text": "What time is it in Tokyo? Save it as a note."}]}],
//	  "tools": ["clock", "save_note"],
//	  "maxIterations": 4,
//	  "timeoutSeconds": 60
//	}'
//
// "tools" selects from clock and save_note (none when omitted). The limits
// are optional and capped by the service's flags. SIGINT or SIGTERM cancels
// the running turns, which record their abort, and exits once they have.
package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // clock must work where the OS has no zone database (Windows, scratch images)

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/agent/tool"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/provider"
	"github.com/xlanstar/harness/ai/retry"
)

func main() {
	// Outside the working directory, which is often a repository.
	dataDir := filepath.Join(os.TempDir(), "harness", "servicehost")
	addr := flag.String("addr", "localhost:8080", "address to listen on")
	journalPath := flag.String("journal", filepath.Join(dataDir, "journal.jsonl"), "append-only journal of the turns")
	notesDir := flag.String("notes", filepath.Join(dataDir, "notes"), "directory save_note writes to")
	providerName := flag.String("provider", "",
		"anthropic, openai, openai-codex, openrouter, azure, bedrock, google or deepseek (default: whichever API key is set)")
	model := flag.String("model", "", "model ID (default: the provider's default)")
	maxIterations := flag.Int("max-iterations", 8, "model calls per turn, at most")
	maxTurnTime := flag.Duration("max-turn-time", 5*time.Minute, "time a turn may take, at most")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, options{
		addr:          *addr,
		journalPath:   *journalPath,
		notesDir:      *notesDir,
		providerName:  *providerName,
		modelID:       *model,
		maxIterations: max(*maxIterations, 1),
		maxTurnTime:   *maxTurnTime,
	})
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "servicehost:", err)
		os.Exit(1)
	}
}

type options struct {
	addr, journalPath, notesDir string
	providerName, modelID       string
	// Caps of the service; a request may ask for less.
	maxIterations int
	maxTurnTime   time.Duration
}

const (
	maxParallelTools = 4
	toolTimeout      = 30 * time.Second
	ackTimeout       = 10 * time.Second // for the journal to acknowledge a fact
	drainTimeout     = 30 * time.Second // for cancelled turns to record their abort on shutdown
)

var errShuttingDown = errors.New("the service is shutting down")

func run(ctx context.Context, opts options) (err error) {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	model, err := provider.FromEnv(opts.providerName, opts.modelID, provider.WithRetry(retryPolicy(log)))
	if err != nil {
		return err
	}
	if opts.maxTurnTime <= 0 {
		return errors.New("-max-turn-time must be positive")
	}
	if err := os.MkdirAll(opts.notesDir, 0o750); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(opts.journalPath), 0o750); err != nil {
		return err
	}
	j, err := openJournal(opts.journalPath)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, j.close()) }()

	s := &server{
		model:   model,
		journal: j,
		tools:   []agent.Tool{clockTool(), saveNoteTool(opts.notesDir)},
		opts:    opts,
		log:     log,
	}
	// Every request's ctx derives from runs, so that cancelling it aborts the
	// running turns with a cause they record.
	runs, cancelRuns := context.WithCancelCause(context.WithoutCancel(ctx))
	defer cancelRuns(nil)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/turns", s.handleTurn)
	// No WriteTimeout: a turn may stream for minutes. liveStream bounds
	// each write instead.
	srv := &http.Server{
		Addr:              opts.addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		BaseContext:       func(net.Listener) context.Context { return runs },
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	log.Info("listening", "addr", opts.addr, "model", model.Info().ID, "journal", opts.journalPath)
	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	cancelRuns(errShuttingDown)
	// ctx is already cancelled; the drain needs a deadline of its own.
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), drainTimeout)
	defer cancel()
	if err := srv.Shutdown(drainCtx); err != nil {
		return errors.Join(err, srv.Close())
	}
	return nil
}

// retryPolicy repeats model calls that fail before the reply starts, on a
// fixed schedule (1s, 2s, 4s): the controller sets each turn's deadline,
// and without jitter the most retries can add is known. The cost is that
// turns failing together retry together.
func retryPolicy(log *slog.Logger) retry.Policy {
	return retry.Policy{
		MaxRetries: 3,
		BaseDelay:  time.Second,
		MaxDelay:   8 * time.Second,
		Jitter:     retry.NoJitter,
		OnRetry: func(ctx context.Context, n int, delay time.Duration, err error) {
			log.WarnContext(ctx, "model call retried",
				"step", agent.StepFrom(ctx).StepID, "retry", n, "delay", delay.String(), "err", err)
		},
	}
}

type server struct {
	model   ai.ChatModel
	journal *journal
	tools   []agent.Tool
	opts    options
	log     *slog.Logger
}

// turnRequest is a turn as the controller assembles it.
type turnRequest struct {
	RunID          string       `json:"runId"`
	System         string       `json:"system,omitempty"`
	Messages       []ai.Message `json:"messages"`
	Tools          []string     `json:"tools,omitempty"`
	MaxIterations  int          `json:"maxIterations,omitempty"`
	TimeoutSeconds int          `json:"timeoutSeconds,omitempty"`
}

const maxRequestBytes = 32 << 20 // histories carry images and documents

var errTurnTimeout = errors.New("the turn took longer than its timeout")

func (s *server) handleTurn(w http.ResponseWriter, r *http.Request) {
	if r.Context().Err() != nil {
		// Shutting down: the controller can send the turn elsewhere, which an
		// aborted turn in the journal would not tell it.
		http.Error(w, errShuttingDown.Error(), http.StatusServiceUnavailable)
		return
	}
	req, err := decodeTurnRequest(w, r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	log := s.log.With("run", req.RunID)
	// Per request, so that the middleware logs under the run's ID.
	exec, err := agent.NewExecutor(s.tools, nil, []agent.ToolMiddleware{boundToolCalls(log)})
	if err != nil {
		log.Error("tools", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	isActive := map[string]bool{}
	var decls []ai.ToolDecl
	for _, name := range req.Tools {
		spec, ok := exec.Spec(name)
		if !ok {
			http.Error(w, fmt.Sprintf("unknown tool %q", name), http.StatusBadRequest)
			return
		}
		if !isActive[name] {
			isActive[name] = true
			decls = append(decls, spec.Decl())
		}
	}

	timeout := capped(time.Duration(req.TimeoutSeconds)*time.Second, s.opts.maxTurnTime)
	ctx, cancel := context.WithTimeoutCause(r.Context(), timeout, errTurnTimeout)
	defer cancel()
	t := &turn{
		runID:           req.RunID,
		journal:         s.journal,
		log:             log,
		model:           s.model,
		modelMiddleware: []agent.ModelMiddleware{logModelCalls(log)},
		system:          req.System,
		tools:           decls,
		history:         req.Messages,
	}
	if _, err := t.record(ctx, journalEvent{Kind: eventRunStarted, Tools: req.Tools}); err != nil {
		log.Error("journal", "err", err)
		http.Error(w, "the journal is unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	live := &liveStream{w: w, rc: http.NewResponseController(w)}
	loop := agent.Loop{
		Exec:             exec,
		Hooks:            t,
		Commit:           t.commit,
		Emit:             live.emit,
		Active:           func(name string) bool { return isActive[name] },
		MaxIterations:    capped(req.MaxIterations, s.opts.maxIterations),
		MaxParallelTools: maxParallelTools,
	}
	outcome, err := loop.Run(ctx, agent.Start{})
	var last journalEvent
	if err == nil {
		last, err = t.finish(ctx, outcome)
	}
	if err != nil {
		// A fact was not acknowledged: nothing more may be recorded (Loop
		// contract item 1). The controller sees a turn without a run_*
		// event, as after a crash.
		log.Error("turn lost", "err", err)
		live.send(liveLine{Type: "error", Error: "the journal did not acknowledge the turn"})
		return
	}
	live.send(liveLine{Type: "done", Kind: last.Kind, Seq: last.Seq})
}

func decodeTurnRequest(w http.ResponseWriter, r *http.Request) (turnRequest, error) {
	var req turnRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return req, fmt.Errorf("invalid request: %w", err)
	}
	// Reading to EOF also lets the server notice a client that goes away,
	// which cancels the turn: it watches the connection only once the body
	// is consumed.
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return req, errors.New("invalid request: data after the turn")
	}
	switch {
	case req.RunID == "":
		return req, errors.New("runId is required")
	case len(req.Messages) == 0:
		return req, errors.New("messages is required")
	}
	return req, nil
}

func capped[T int | time.Duration](requested, limit T) T {
	if requested <= 0 || requested > limit {
		return limit
	}
	return requested
}

// turn is the agent.Hooks and Commit of one run. The Loop calls them one at
// a time, on the goroutine running it (Loop contract item 2), so turn needs
// no lock.
type turn struct {
	runID           string
	journal         *journal
	log             *slog.Logger
	model           ai.ChatModel
	modelMiddleware []agent.ModelMiddleware
	system          string
	tools           []ai.ToolDecl
	history         []ai.Message // the controller's, then the messages recorded since
	lastID          string       // the latest fact recorded: what the next model call follows
	calls           []ai.ToolCall
	hasResult       []bool // by call index (Fact.Index) in calls
}

var errToolPanicked = errors.New("tool panicked")

// PrepareModel is the whole context assembly: the controller's history and
// what this turn recorded since.
func (t *turn) PrepareModel(_ context.Context, overflow error) (agent.Prepared, error) {
	if overflow != nil {
		// The history is the controller's to shorten: the turn fails with
		// failure context_overflow, and the controller compacts and retries.
		return agent.Prepared{}, agent.FailTurn(overflow)
	}
	info := t.model.Info()
	msgs := make([]ai.Message, 0, len(t.history)+1)
	if t.system != "" {
		msgs = append(msgs, ai.SystemText(t.system))
	}
	msgs = append(msgs, t.history...)
	req := ai.ChatRequest{
		Model:     info.ID,
		Messages:  ai.Normalize(msgs, info.Provider),
		Tools:     t.tools,
		MaxTokens: info.MaxOutput,
	}
	stream := agent.ChainModel(t.model.Stream, t.modelMiddleware...)
	// The Loop leaves a model call's StepInfo to PrepareModel (design doc
	// 4.3): the fact it follows is its idempotency key, for every retry.
	step := agent.StepInfo{StepID: t.lastID}
	return agent.Prepared{
		Request: req,
		Model: func(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
			return stream(agent.WithStep(ctx, step), req)
		},
	}, nil
}

// AfterIteration fails the turn on a tool panic: it is a bug in the tool,
// not an error the model can work around.
func (t *turn) AfterIteration(_ context.Context, it agent.Iteration) (agent.Control, error) {
	for _, r := range it.Results {
		if agent.IsPanicked(r.Result) {
			t.log.Error("tool panicked", "tool", r.Name, "call", r.CallID)
			return agent.Control{}, agent.FailTurn(fmt.Errorf("%w: %s (call %s)", errToolPanicked, r.Name, r.CallID))
		}
	}
	return agent.Control{}, nil
}

func (*turn) BeforeSettle(context.Context) (agent.Control, error) { return agent.Control{}, nil }

func (t *turn) commit(ctx context.Context, fact agent.Fact) (string, error) {
	ev, err := eventOf(fact)
	if err != nil {
		return "", err
	}
	if ev, err = t.record(ctx, ev); err != nil {
		return "", err
	}
	switch fact.Kind {
	case agent.FactAssistant:
		t.history = append(t.history, fact.Message)
		t.calls = fact.Message.ToolCalls()
		t.hasResult = make([]bool, len(t.calls))
	case agent.FactToolResult:
		t.history = append(t.history, fact.Message)
		if fact.Index < len(t.hasResult) {
			t.hasResult[fact.Index] = true
		}
	}
	return strconv.FormatInt(ev.Seq, 10), nil
}

// record appends ev under the run and returns it as acknowledged. It ignores
// the run's cancellation: the facts that follow it (aborted results,
// run_aborted) must still be recorded (Loop contract item 2), so ackTimeout
// bounds the wait for the journal instead; the local fsync itself is not
// bounded, where a networked journal's client would take ctx. It does not
// retry: a failed append ends the run (Loop contract item 1), so no fact is
// ever given two IDs.
func (t *turn) record(ctx context.Context, ev journalEvent) (journalEvent, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ackTimeout)
	defer cancel()
	ev.RunID = t.runID
	ev, err := t.journal.append(ctx, ev)
	if err != nil {
		return journalEvent{}, err
	}
	t.lastID = strconv.FormatInt(ev.Seq, 10)
	return ev, nil
}

func (t *turn) finish(ctx context.Context, outcome agent.Outcome) (journalEvent, error) {
	var ev journalEvent
	switch outcome.Status {
	case agent.StatusSettled:
		ev = journalEvent{Kind: eventRunCompleted, Reason: outcome.Reason}
	case agent.StatusFailed:
		failure := failureOf(outcome.Err)
		if failure == failureModelPanicked {
			t.log.Error("model panicked", "err", outcome.Err)
		}
		ev = journalEvent{Kind: eventRunFailed, Failure: failure, Error: errorText(outcome.Err)}
	case agent.StatusAborted:
		if err := t.abortOpenCalls(ctx); err != nil {
			return journalEvent{}, err
		}
		// Outcome.Err is what the interrupted model call returned, if one
		// was: kept beside the cause to tell a provider failure from its
		// echo of the cancellation.
		ev = journalEvent{Kind: eventRunAborted, Cause: errorText(context.Cause(ctx)), Error: errorText(outcome.Err)}
	default:
		// StatusSuspended: commit refuses suspensions, so it never gets here.
		return journalEvent{}, fmt.Errorf("unexpected status %d", outcome.Status)
	}
	return t.record(ctx, ev)
}

// abortOpenCalls records an aborted result for every call of the latest
// reply still without one. The Loop leaves some of them to its caller (Loop
// contract item 8), and the controller's next request would carry tool
// calls without results, which providers reject.
func (t *turn) abortOpenCalls(ctx context.Context) error {
	for i, call := range t.calls {
		if t.hasResult[i] {
			continue
		}
		aborted := agent.AbortedResult()
		fact := agent.Fact{
			Kind:   agent.FactToolResult,
			CallID: call.ID,
			Name:   call.Name,
			Index:  i,
			Detail: aborted.Detail,
			Message: ai.Message{
				Role:       ai.RoleTool,
				ToolCallID: call.ID,
				ToolName:   call.Name,
				Content:    aborted.Content,
				IsError:    aborted.IsError,
			},
		}
		if _, err := t.commit(ctx, fact); err != nil {
			return err
		}
	}
	return nil
}

func eventOf(fact agent.Fact) (journalEvent, error) {
	switch fact.Kind {
	case agent.FactAssistant:
		return journalEvent{Kind: eventMessageCompleted, Message: &fact.Message, Error: errorText(fact.Err)}, nil
	case agent.FactToolStarted:
		return journalEvent{
			Kind:   eventToolStarted,
			CallID: fact.CallID,
			Tool:   fact.Name,
			Index:  new(fact.Index),
			Args:   fact.Args,
		}, nil
	case agent.FactToolResult:
		result := agent.Result{IsError: fact.Message.IsError, Detail: fact.Detail}
		return journalEvent{
			Kind:    eventToolCompleted,
			CallID:  fact.CallID,
			Tool:    fact.Name,
			Index:   new(fact.Index),
			Message: &fact.Message,
			Outcome: outcomeOf(result),
		}, nil
	default:
		// Nothing here suspends, and a suspended call could never be
		// resumed: the controller sends a new turn instead.
		return journalEvent{}, fmt.Errorf("unexpected fact kind %d", fact.Kind)
	}
}

func outcomeOf(r agent.Result) string {
	switch {
	case agent.IsAborted(r):
		return "aborted"
	case agent.IsPanicked(r):
		return "panicked"
	case agent.IsAmbiguous(r):
		return "unknown"
	case r.IsError:
		return "error"
	default:
		return "ok"
	}
}

const failureModelPanicked = "model_panicked"

// failureOf classifies the error that failed a turn, for the controller to
// act on: compact and retry, retry later, give up, or alert (a panic is a
// bug in the model adapter or the tool).
func failureOf(err error) string {
	switch {
	case errors.Is(err, agent.ErrModelPanicked):
		return failureModelPanicked
	case errors.Is(err, errToolPanicked):
		return "tool_panicked"
	case errors.Is(err, ai.ErrContextOverflow):
		return "context_overflow"
	case errors.Is(err, ai.ErrRefused):
		return "refused"
	case retry.IsTransient(err):
		return "transient"
	default:
		return "error"
	}
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func logModelCalls(log *slog.Logger) agent.ModelMiddleware {
	return func(next agent.ModelFunc) agent.ModelFunc {
		return func(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
			log.InfoContext(ctx, "model call", "step", agent.StepFrom(ctx).StepID, "messages", len(req.Messages))
			return next(ctx, req)
		}
	}
}

// boundToolCalls gives each tool call toolTimeout and logs how it ended.
func boundToolCalls(log *slog.Logger) agent.ToolMiddleware {
	return func(next agent.ToolFunc) agent.ToolFunc {
		return func(ctx context.Context, call agent.Call) agent.Result {
			start := time.Now()
			callCtx, cancel := context.WithTimeout(ctx, toolTimeout)
			// A panic unwinds past this middleware (agent.IsPanicked), so
			// AfterIteration logs it, not the line below.
			defer cancel()
			result := next(callCtx, call)
			log.InfoContext(ctx, "tool call",
				"tool", call.Name,
				"call", call.ID,
				"step", agent.StepFrom(ctx).StepID,
				"outcome", outcomeOf(result),
				"duration", time.Since(start).String(),
			)
			return result
		}
	}
}

type clockArgs struct {
	Zone string `json:"zone,omitempty" jsonschema:"IANA time zone, such as Asia/Tokyo; empty for UTC"`
}

func clockTool() agent.Tool {
	spec := agent.ToolSpec{
		Name:        "clock",
		Description: "Tell the current date and time in a time zone.",
		Annotations: agent.Annotations{ReadOnly: true},
	}
	return tool.MustNew(spec, func(_ context.Context, in clockArgs) (string, error) {
		loc, err := time.LoadLocation(cmp.Or(in.Zone, "UTC"))
		if err != nil {
			return "", err
		}
		return time.Now().In(loc).Format(time.RFC1123), nil
	})
}

type noteArgs struct {
	Text string `json:"text" jsonschema:"The note"`
}

// saveNoteTool names each note by the call's idempotency key, the journal
// seq of its tool_started, which ties the note to that event. A file of that
// name with other text is not this call's note (the journal was replaced, or
// another journal shares the directory), so it is an error, not a success.
func saveNoteTool(dir string) agent.Tool {
	spec := agent.ToolSpec{
		Name:        "save_note",
		Description: "Save a short note for the user.",
		Annotations: agent.Annotations{Idempotent: true},
	}
	return tool.MustNew(spec, func(ctx context.Context, in noteArgs) (string, error) {
		name := "note-" + agent.StepFrom(ctx).StepID + ".txt"
		path := filepath.Join(dir, name)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: the name is a sequence number
		if errors.Is(err, fs.ErrExist) {
			saved, readErr := os.ReadFile(path) //nolint:gosec // G304: the name is a sequence number
			if readErr != nil {
				return "", readErr
			}
			if string(saved) != in.Text {
				return "", fmt.Errorf("%s exists with other text", name)
			}
			return "already saved as " + name, nil
		}
		if err != nil {
			return "", err
		}
		_, err = f.WriteString(in.Text)
		if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
			// A partial note would pass for a saved one on the next attempt.
			return "", errors.Join(err, os.Remove(path))
		}
		return "saved as " + name, nil
	})
}

// liveLine is a line of the NDJSON response.
type liveLine struct {
	Type  string    `json:"type"` // text, done or error
	Text  string    `json:"text,omitempty"`
	Kind  eventKind `json:"kind,omitempty"` // done: the terminal journal event
	Seq   int64     `json:"seq,omitempty"`  // done
	Error string    `json:"error,omitempty"`
}

// liveStream writes a turn's text to the client while it runs. After a
// write fails it writes nothing more: the run goes on and is recorded, and
// a client that is gone has cancelled the request's ctx anyway.
type liveStream struct {
	mu  sync.Mutex // Emit is called from parallel tool calls too
	w   http.ResponseWriter
	rc  *http.ResponseController
	err error
}

// liveWriteTimeout bounds each write. Text deltas are written on the Loop's
// goroutine before it reads the next chunk (Loop contract item 12), so a
// client that stops reading would otherwise stall the turn.
const liveWriteTimeout = 10 * time.Second

func (l *liveStream) emit(ev agent.Event) {
	if ev.Kind == agent.EventTextDelta && !ev.Thinking {
		l.send(liveLine{Type: "text", Text: ev.Text})
	}
}

func (l *liveStream) send(line liveLine) {
	b, err := json.Marshal(line)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return
	}
	if err != nil {
		l.err = err
		return
	}
	l.err = l.rc.SetWriteDeadline(time.Now().Add(liveWriteTimeout))
	if l.err == nil {
		_, l.err = l.w.Write(append(b, '\n'))
	}
	if l.err == nil {
		l.err = l.rc.Flush()
	}
}

type eventKind string

const (
	eventRunStarted       eventKind = "run_started"
	eventMessageCompleted eventKind = "message_completed"
	eventToolStarted      eventKind = "tool_started"
	eventToolCompleted    eventKind = "tool_completed"
	eventRunCompleted     eventKind = "run_completed"
	eventRunFailed        eventKind = "run_failed"
	eventRunAborted       eventKind = "run_aborted"
)

// journalEvent is one line of the journal.
type journalEvent struct {
	Seq     int64           `json:"seq"`
	Time    time.Time       `json:"time"`
	RunID   string          `json:"runId"`
	Kind    eventKind       `json:"kind"`
	CallID  string          `json:"callId,omitempty"`
	Tool    string          `json:"tool,omitempty"`
	Index   *int            `json:"index,omitempty"` // tool events; 0 is a valid index
	Args    json.RawMessage `json:"args,omitempty"`
	Message *ai.Message     `json:"message,omitempty"`
	Outcome string          `json:"outcome,omitempty"` // tool_completed
	Tools   []string        `json:"tools,omitempty"`   // run_started
	Reason  string          `json:"reason,omitempty"`  // run_completed
	Failure string          `json:"failure,omitempty"` // run_failed
	Cause   string          `json:"cause,omitempty"`   // run_aborted
	Error   string          `json:"error,omitempty"`
}

// journal is an append-only JSON Lines file. append returns once the event
// is fsynced; the file is shared by all turns, so the sequence numbers are
// the service's.
type journal struct {
	slot chan struct{} // held while appending; a channel so that a wait can time out
	f    *os.File
	next int64
	err  error // set when a write failed: the file may end in a torn line
}

func openJournal(path string) (*journal, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // G304: the path the operator chose
	if err != nil {
		return nil, err
	}
	last, size, err := readJournal(f)
	if err == nil {
		// A line without its newline was being written when the process
		// died, so it was never acknowledged.
		err = f.Truncate(size)
	}
	if err == nil {
		_, err = f.Seek(size, io.SeekStart)
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("journal %s: %w", path, err), f.Close())
	}
	return &journal{slot: make(chan struct{}, 1), f: f, next: last + 1}, nil
}

// readJournal returns the last sequence number and the size of the complete
// lines.
func readJournal(r io.Reader) (lastSeq, size int64, err error) {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			return lastSeq, size, nil
		}
		if err != nil {
			return 0, 0, err
		}
		var ev struct {
			Seq int64 `json:"seq"`
		}
		if err := json.Unmarshal(line, &ev); err != nil {
			return 0, 0, fmt.Errorf("the line after seq %d: %w", lastSeq, err)
		}
		lastSeq, size = ev.Seq, size+int64(len(line))
	}
}

func (j *journal) append(ctx context.Context, ev journalEvent) (journalEvent, error) {
	select {
	case j.slot <- struct{}{}:
	case <-ctx.Done():
		return journalEvent{}, fmt.Errorf("journal: no acknowledgement: %w", context.Cause(ctx))
	}
	defer func() { <-j.slot }()
	if j.err != nil {
		return journalEvent{}, j.err
	}
	ev.Seq, ev.Time = j.next, time.Now().UTC()
	line, err := json.Marshal(ev)
	if err != nil {
		return journalEvent{}, err
	}
	_, err = j.f.Write(append(line, '\n'))
	if err == nil {
		err = j.f.Sync()
	}
	if err != nil {
		j.err = fmt.Errorf("journal: %w", err)
		return journalEvent{}, j.err
	}
	j.next++
	return ev, nil
}

func (j *journal) close() error { return j.f.Close() }
