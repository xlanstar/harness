// Command steer is a terminal agent for trying Steer and FollowUp: talking
// to an agent while it works (extension/steer).
//
// The agent has one tool, sleep, and is told to call it before it answers
// each new message, so every turn leaves a few seconds to type in.
//
// Enter sends a message. While the agent works, messages wait in a queue
// as follow-ups: they enter when the agent is about to finish, in order,
// and are answered in the same turn. Tab turns the first waiting follow-up
// into a steer: it enters as soon as the running tool is done, ahead of the
// others, and the agent changes course before it answers. A line
// "→ steer: …" or "→ follow_up: …" shows where a message entered the
// conversation. The conversation is kept in memory only.
//
// Usage:
//
//	export ANTHROPIC_API_KEY=...   # or OPENAI_API_KEY (and OPENAI_BASE_URL), OPENROUTER_API_KEY,
//	                               # AZURE_OPENAI_API_KEY, GEMINI_API_KEY…
//	go run ./examples/steer [-sleep 5] [-provider anthropic|openai|openai-codex|openrouter|azure|bedrock|google|deepseek] [-model ID]
//
// Try: "count to three", then while it sleeps "then in German" and "in
// French instead", and press Tab twice.
//
// Ctrl-D quits. Ctrl-C stops the turn in progress and quits.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"golang.org/x/term"
	"golang.org/x/text/width"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/agent/tool"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/provider"
	"github.com/xlanstar/harness/ai/retry"
	"github.com/xlanstar/harness/extension/steer"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
)

func main() {
	providerName := flag.String("provider", "",
		"anthropic, openai, openai-codex, openrouter, azure, bedrock, google or deepseek (default: whichever API key is set)")
	model := flag.String("model", "", "model ID (default: the provider's default)")
	seconds := flag.Int("sleep", 5, "seconds the agent sleeps before each answer (1-30)")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, *providerName, *model, min(max(*seconds, 1), 30))
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "steer:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, providerName, modelID string, seconds int) error {
	m, err := provider.FromEnv(providerName, modelID, provider.WithRetry(retry.Policy{}))
	if err != nil {
		return err
	}
	queue := &steer.Queue{}
	sess, err := session.Open(ctx, memstore.New(), "", sleeper{model: m, seconds: seconds}, queue)
	if err != nil {
		return err
	}

	// Raw mode delivers each key as it is pressed, so Tab works while a
	// line is being typed. Without a terminal (input from a pipe), lines
	// are read as they come.
	c := &console{w: os.Stdout, queue: queue}
	if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) {
		saved, err := term.MakeRaw(fd)
		if err != nil {
			return err
		}
		defer func() { _ = term.Restore(fd, saved) }()
		c.isInteractive = true
	}
	defer c.close()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c.printLine("Enter sends. While the agent works, messages wait as follow-ups; Tab makes the first one a steer.")
	go c.readKeys(os.Stdin, cancel)

	for ctx.Err() == nil {
		if err := c.turn(ctx, sess); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
		case <-queue.Ready():
		}
	}
	return nil
}

// sleeper is the agent: a model, its instructions and the sleep tool.
type sleeper struct {
	model   ai.ChatModel
	seconds int
}

func (sleeper) Name() string { return "sleeper" }

func (s sleeper) Install(b *session.Builder) error {
	b.AddModel("main", s.model)
	b.AddSection("system", fmt.Sprintf(`You are a test agent for steering: the user may send messages while you work.
Follow these rules exactly:
1. When the last message is from the user, call the sleep tool with seconds=%d, and do nothing else.
2. After a sleep result, answer in one or two sentences. Say which user messages you are answering, and follow the latest instruction.
Never call sleep twice in a row.`, s.seconds))
	b.AddTool(sleepTool(s.seconds))
	return nil
}

type sleepArgs struct {
	Seconds int `json:"seconds,omitempty" jsonschema:"How long to sleep, 1 to 30 seconds"`
}

func sleepTool(defaultSeconds int) agent.Tool {
	spec := agent.ToolSpec{
		Name:        "sleep",
		Description: "Wait for some seconds before answering.",
		Annotations: agent.Annotations{ReadOnly: true, Idempotent: true},
		Replay:      agent.ReplaySafe,
	}
	return tool.MustNew(spec, func(ctx context.Context, in sleepArgs) (string, error) {
		if in.Seconds == 0 {
			in.Seconds = defaultSeconds
		}
		d := time.Duration(min(max(in.Seconds, 1), 30)) * time.Second
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-timer.C:
			return fmt.Sprintf("slept %s", d), nil
		}
	})
}

const prompt = "> "

// console prints the agent's turns above a line the user types in. Keys and
// the agent's output arrive at once, so printing is serialized.
type console struct {
	w             io.Writer
	isInteractive bool // raw terminal: echo the input line and keep it at the bottom
	queue         *steer.Queue
	isRunning     atomic.Bool

	mu      sync.Mutex
	input   []rune // the line being typed
	row     int    // the cursor's row below the input line's first
	partial string // the agent's text after its last newline
	sent    int    // numbers the message IDs
}

// Control characters a raw terminal sends for these keys.
const (
	keyCtrlC     = 0x03
	keyCtrlD     = 0x04
	keyCtrlU     = 0x15
	keyEscape    = 0x1b
	keyBackspace = 0x7f
)

// readKeys handles keys until the user quits or the input ends.
func (c *console) readKeys(r io.Reader, quit func()) {
	defer quit()
	keys := bufio.NewReader(r)
	for {
		key, _, err := keys.ReadRune()
		if err != nil {
			return
		}
		switch key {
		case '\r', '\n':
			c.sendInput()
		case '\t':
			c.steerFirst()
		case keyBackspace, '\b':
			c.editInput(func(input []rune) []rune { return input[:max(len(input)-1, 0)] })
		case keyCtrlU:
			c.editInput(func([]rune) []rune { return nil })
		case keyCtrlC:
			return
		case keyCtrlD:
			if c.isInputEmpty() {
				return
			}
		case keyEscape: // an arrow key, for instance: ignored
			skipEscape(keys)
		default:
			if unicode.IsPrint(key) {
				c.editInput(func(input []rune) []rune { return append(input, key) })
			}
		}
	}
}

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

// sendInput queues the typed line: it starts a turn when the agent is idle
// and waits as a follow-up while it works.
func (c *console) sendInput() {
	c.mu.Lock()
	defer c.mu.Unlock()
	text := strings.TrimSpace(string(c.input))
	c.input = nil
	if text == "" {
		c.printLocked()
		return
	}
	c.sent++
	m := steer.Message{ID: fmt.Sprintf("m%d", c.sent), Msg: ai.UserText(text), Mode: session.ModeFollowUp}
	if err := c.queue.Push(m); err != nil {
		c.printLocked("error: " + err.Error())
		return
	}
	var note string
	if c.isRunning.Load() {
		note = "   (waiting: follow-up)"
	}
	c.flushTextLocked()
	c.printLocked(prompt + text + note)
}

// steerFirst turns the first waiting follow-up into a steer.
func (c *console) steerFirst() {
	for _, m := range c.queue.Pending() {
		if m.Mode != session.ModeFollowUp {
			continue // already a steer
		}
		m.Mode = session.ModeSteer
		if err := c.queue.Edit(m); err != nil {
			c.printLine("  (too late: %q already entered)", m.Msg.Text())
			return
		}
		c.printLine("  (steer: %s)", m.Msg.Text())
		return
	}
	c.printLine("  (no follow-up waiting)")
}

// turn runs the agent until the waiting messages are answered. A failed
// model call ends the turn; only a failed store write ends the program.
func (c *console) turn(ctx context.Context, sess *session.Session) error {
	c.isRunning.Store(true)
	defer c.isRunning.Store(false)
	var isInRun bool
	// A message written between Runs starts a turn as it was typed; only
	// those entering a Run show where they entered.
	showEntered := func(msgs []steer.Message) {
		if !isInRun {
			return
		}
		for _, m := range msgs {
			c.printLine("→ %s: %s", m.Mode, m.Msg.Text())
		}
	}
	for ev, err := range steer.Drive(ctx, c.queue, sess, showEntered) {
		if err != nil {
			if errors.As(err, new(*session.StoreError)) {
				return err
			}
			c.printLine("error: %v", err)
			return nil
		}
		switch ev.Kind {
		case agent.EventTextDelta:
			if !ev.Thinking {
				c.streamText(ev.Text)
			}
		case agent.EventModelDone:
			c.endText()
		case agent.EventToolStart:
			c.printLine("[%s %s]", ev.Tool, ev.Args)
		case agent.EventRunStart:
			isInRun = true
		case agent.EventDone:
			isInRun = false
			switch ev.Reason {
			case session.ReasonAborted:
				c.printLine("(stopped)")
			case session.ReasonError:
				c.printLine("error: %v", ev.Err)
			}
			c.endText()
		}
	}
	return nil
}

// printLine prints a line above the input line.
func (c *console) printLine(format string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.flushTextLocked()
	c.printLocked(fmt.Sprintf(format, args...))
}

// streamText prints the agent's streamed text a whole line at a time, so
// the input line stays below it.
func (c *console) streamText(s string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.partial += s
	i := strings.LastIndexByte(c.partial, '\n')
	if i < 0 {
		return
	}
	lines := strings.Split(strings.ReplaceAll(c.partial[:i], "\r", ""), "\n")
	c.partial = c.partial[i+1:]
	c.printLocked(lines...)
}

func (c *console) endText() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.flushTextLocked()
}

func (c *console) flushTextLocked() {
	if c.partial == "" {
		return
	}
	partial := c.partial
	c.partial = ""
	c.printLocked(partial)
}

func (c *console) editInput(edit func([]rune) []rune) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.input = edit(c.input)
	c.printLocked()
}

func (c *console) isInputEmpty() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.input) == 0
}

// printLocked clears the input line, prints lines, and draws the input
// line again below them. Raw mode does not turn "\n" into "\r\n".
func (c *console) printLocked(lines ...string) {
	var b strings.Builder
	if c.isInteractive {
		c.clearInputLocked(&b)
	}
	for _, line := range lines {
		b.WriteString(line)
		b.WriteString("\r\n")
	}
	if c.isInteractive {
		b.WriteString(prompt)
		b.WriteString(string(c.input))
		c.row = cursorRow(prompt+string(c.input), c.columns())
	}
	_, _ = io.WriteString(c.w, b.String()) // nowhere to report a broken terminal
}

// clearInputLocked erases the input line. It counts the rows because a long
// line wraps, and "\r" alone returns only to the start of the last row.
func (c *console) clearInputLocked(b *strings.Builder) {
	b.WriteByte('\r')
	if c.row > 0 {
		fmt.Fprintf(b, "\x1b[%dA", c.row)
	}
	b.WriteString("\x1b[J") // clear to the end of the screen
	c.row = 0
}

func (c *console) columns() int {
	cols, _, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil {
		return 80
	}
	return cols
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

// close leaves the cursor on a fresh line.
func (c *console) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.flushTextLocked()
	if c.isInteractive {
		var b strings.Builder
		c.clearInputLocked(&b)
		_, _ = io.WriteString(c.w, b.String())
	}
}
