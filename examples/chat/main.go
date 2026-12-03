// Command chat is a terminal chat agent whose conversation survives restarts
// and crashes.
//
// Every message is written to the store in -dir before the agent moves on.
// Start the program again and it continues the same conversation; a reply
// cut off by a crash is finished first. Long conversations are compacted
// automatically. A model call that fails before the reply starts (an
// overloaded server, a dropped stream) is retried with backoff. Each message
// carries the current time, so the model knows the date.
//
// With -analyze, every model call (the compaction ones too) is recorded in
// -dir/analyzer.jsonl and analyzed on a web page at that address: what the
// context is made of, what changed since the previous call, and the cache
// hits, cost and latency the provider reported. The page shows the whole
// conversation; keep the address on localhost.
//
// Usage:
//
//	export ANTHROPIC_API_KEY=...   # or OPENAI_API_KEY (and OPENAI_BASE_URL), OPENROUTER_API_KEY, AZURE_OPENAI_API_KEY, GEMINI_API_KEY…
//	go run ./examples/chat [-dir $TMPDIR/harness/chat] [-provider anthropic|openai|openrouter|azure|bedrock|google] [-model ID] [-analyze localhost:9000]
//
// Enter sends a message and Ctrl-D quits. Ctrl-C stops a reply in progress,
// records it as aborted, and quits. Use one process per -dir.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	xterm "golang.org/x/term"
	"golang.org/x/text/width"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/provider"
	"github.com/xlanstar/harness/ai/retry"
	"github.com/xlanstar/harness/extension/analyzer"
	"github.com/xlanstar/harness/extension/compact"
	"github.com/xlanstar/harness/extension/inject"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/filestore"
)

func main() {
	// Outside the working directory, which is often a repository.
	dir := flag.String("dir", filepath.Join(os.TempDir(), "harness", "chat"), "directory where the conversation is stored")
	providerName := flag.String("provider", "", "anthropic, openai, openrouter, azure, bedrock or google (default: whichever API key is set)")
	model := flag.String("model", "", "model ID (default: the provider's default)")
	system := flag.String("system", "You are a concise, friendly assistant.", "system instructions")
	analyze := flag.String("analyze", "", "record model calls and serve their analysis at this address (e.g. localhost:9000)")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, options{
		dir:          *dir,
		providerName: *providerName,
		modelID:      *model,
		system:       *system,
		analyzeAddr:  *analyze,
	})
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "chat:", err)
		os.Exit(1)
	}
}

type options struct {
	dir          string
	providerName string
	modelID      string
	system       string
	analyzeAddr  string // "": no analyzer
}

func run(ctx context.Context, opts options) (err error) {
	// The SDK's own retries are turned off: withRetries repeats the call
	// instead, and the two would multiply.
	model, err := provider.FromEnv(opts.providerName, opts.modelID, provider.WithMaxRetries(0))
	if err != nil {
		return err
	}
	model = withRetries(model)
	store, err := filestore.Open(opts.dir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()

	// The extensions are the whole configuration; nothing else is saved or
	// loaded.
	exts := []session.Extension{
		assistant{model: model, system: opts.system},
		// The model cannot know the date: every message is followed by the
		// user's local time, which stays in the conversation.
		inject.Inject{Sources: []inject.Source{inject.Clock{Location: time.Local}}},
	}
	if opts.analyzeAddr == "" {
		exts = append(exts, compact.Compactor{Compact: compact.Model(model), OnFailure: compactionFailed})
	} else {
		rec, url, stopAnalyzer, startErr := startAnalyzer(ctx, opts.dir, opts.analyzeAddr)
		if startErr != nil {
			return startErr
		}
		defer func() { err = errors.Join(err, stopAnalyzer()) }()
		fmt.Printf("Analyzing model calls at %s\n", url)
		// The compactor calls its model directly, so its calls are recorded
		// by wrapping the model. The analyzer goes last, so it sees the
		// requests as they are sent.
		exts = append(exts,
			compact.Compactor{Compact: compact.Model(rec.Wrap("compact", model)), OnFailure: compactionFailed},
			analyzer.Analyzer{Recorder: rec, Models: map[string]ai.ModelInfo{"main": model.Info()}},
		)
	}
	sess, err := session.Open(ctx, store, session.Latest, exts...)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	t := &term{w: os.Stdout, input: newLineReader(ctx, os.Stdin, os.Stdout)}
	if sess.State().LastUserText() != "" {
		t.printf("Resumed the conversation.\n")
	}
	// Recovery is just Run: it finishes an interrupted turn, and returns at
	// once when the conversation is settled.
	if err := t.turn(ctx, sess); err != nil {
		return err
	}
	for {
		text, ok := t.ask(ctx, "> ")
		if !ok {
			return nil
		}
		if text == "" {
			continue
		}
		if err := sess.Do(ctx, session.Send{Msg: ai.UserText(text)}); err != nil {
			return err
		}
		if err := t.turn(ctx, sess); err != nil {
			return err
		}
	}
}

// startAnalyzer records model calls in dir/analyzer.jsonl, after the calls
// of earlier runs, and serves their analysis on addr. stop shuts the server
// down and closes the log.
func startAnalyzer(
	ctx context.Context,
	dir, addr string,
) (rec *analyzer.Recorder, url string, stop func() error, err error) {
	path := filepath.Join(dir, "analyzer.jsonl")
	rec = &analyzer.Recorder{}
	earlierCalls, err := os.Open(path) //nolint:gosec // G304: in the directory the user chose
	switch {
	case err == nil:
		if err := errors.Join(rec.Load(earlierCalls), earlierCalls.Close()); err != nil {
			return nil, "", nil, err
		}
	case !errors.Is(err, fs.ErrNotExist):
		return nil, "", nil, err
	}
	logFile, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // G304: in the directory the user chose
	if err != nil {
		return nil, "", nil, err
	}
	rec.Log = logFile
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, "", nil, errors.Join(err, logFile.Close())
	}
	srv := &http.Server{Handler: rec.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }() // returns http.ErrServerClosed after Shutdown
	stop = func() error {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		return errors.Join(srv.Shutdown(shutdownCtx), rec.Err(), logFile.Close())
	}
	return rec, "http://" + ln.Addr().String() + "/", stop, nil
}

// withRetries repeats model calls that fail before the reply starts, such
// as an overloaded server or a dropped stream.
func withRetries(m ai.ChatModel) ai.ChatModel {
	return retry.Wrap(m, retry.Policy{
		OnRetry: func(_ context.Context, n int, delay time.Duration, err error) {
			fmt.Fprintf(os.Stderr, "  (retry %d in %s: %v)\n", n, delay.Round(time.Second), err)
		},
	})
}

// assistant is the agent: a model and its instructions.
type assistant struct {
	model  ai.ChatModel
	system string
}

func (assistant) Name() string { return "assistant" }

func (a assistant) Install(b *session.Builder) error {
	b.AddModel("main", a.model)
	b.AddSection("system", a.system)
	return nil
}

// term renders a session on a terminal and reads the user's messages.
type term struct {
	w         io.Writer
	input     *lineReader
	isMidLine bool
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

// ask prints prompt and waits for a line; false when the user leaves (end
// of input or Ctrl-C).
func (t *term) ask(ctx context.Context, prompt string) (string, bool) {
	if line, ok := t.input.readLine(ctx, prompt); ok {
		return strings.TrimSpace(line), true
	}
	t.printf("\n")
	return "", false
}

// turn runs the agent until the turn ends, streaming the reply. A failed
// model call ends the turn but not the program; a failed store write does,
// because nothing more can be recorded.
func (t *term) turn(ctx context.Context, sess *session.Session) error {
	before := sess.State().Usage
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
	}
	if u := sess.State().Usage; u.Output > before.Output {
		t.printf("  %s\n", turnUsage(before, u))
	}
	return nil
}

// turnUsage sums up what a turn used from the conversation's usage before
// and after it. Input counts cached tokens too, output counts thinking, and
// the cost is shown only when the model's pricing is known.
func turnUsage(before, after ai.Usage) string {
	allInput := func(u ai.Usage) int { return u.Input + u.CacheRead + u.CacheWrite }
	var b strings.Builder
	fmt.Fprintf(&b, "[%d in", allInput(after)-allInput(before))
	if cached := after.CacheRead - before.CacheRead; cached > 0 {
		fmt.Fprintf(&b, " (%d cached)", cached)
	}
	fmt.Fprintf(&b, " · %d out tokens", after.Output-before.Output)
	if cost := after.CostUSD - before.CostUSD; cost > 1e-9 {
		fmt.Fprintf(&b, " · $%.4f", cost)
	}
	b.WriteByte(']')
	return b.String()
}

func (t *term) show(ev agent.Event) {
	switch ev.Kind {
	case agent.TextDelta:
		if !ev.Thinking && ev.Text != "" {
			t.printf("%s", ev.Text)
			t.isMidLine = !strings.HasSuffix(ev.Text, "\n")
		}
	case agent.Compacted:
		t.endLine()
		t.printf("  (older messages summarized to fit the context window)\n")
	case agent.Done:
		t.endLine()
		switch ev.Reason {
		case session.ReasonAborted:
			t.printf("  (stopped)\n")
		case session.ReasonError:
			t.printf("error: %v\n", ev.Err)
		}
	}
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
				fmt.Fprintln(os.Stderr, "chat: read input:", err)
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
	row := 0
	isDrawn := false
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
	if key, _, err := keys.ReadRune(); err != nil || (key != '[' && key != 'O') {
		return
	}
	for {
		key, _, err := keys.ReadRune()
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
	row, col := 0, 0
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
