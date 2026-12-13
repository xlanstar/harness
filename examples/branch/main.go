// Command branch is a terminal chat whose conversation is a tree: go back to
// any earlier message, ask it differently, and keep both versions as
// branches you can return to.
//
// Every step of the conversation is a node of a tree in the store, linked to
// the step before it. Going back moves the session to an earlier step
// (Session.Checkout), and what you send next is written after it: a new
// branch next to the old one. Nothing else is recorded, and branches have
// no names: /tree draws them from the store. The instructions follow the
// branch too: /system changes them on the current branch only. So does the
// time each message was sent at, which the model is told.
//
// Commands:
//
//	/tree             draw the messages of every branch; * marks where you are
//	/edit N           go back to just before message N; your next message replaces it
//	/goto N           continue after the answer to message N
//	/system [text]    show or set the instructions of this branch
//
// Everything you send is durable, and the program starts again where you
// last wrote. Going back without sending anything is not recorded.
//
// Usage:
//
//	export ANTHROPIC_API_KEY=...   # or OPENAI_API_KEY (and OPENAI_BASE_URL), OPENROUTER_API_KEY,
//	                               # AZURE_OPENAI_API_KEY, GEMINI_API_KEY…
//	go run ./examples/branch [-dir $TMPDIR/harness/branch] \
//	    [-provider anthropic|openai|openai-codex|openrouter|azure|bedrock|google|deepseek] [-model ID]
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
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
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
	"github.com/xlanstar/harness/extension/compact"
	"github.com/xlanstar/harness/extension/inject"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/filestore"
)

const defaultSystem = "You are a concise, friendly assistant."

func main() {
	// Outside the working directory, which is often a repository.
	dir := flag.String("dir", filepath.Join(os.TempDir(), "harness", "branch"),
		"directory where the conversation tree is stored")
	providerName := flag.String("provider", "",
		"anthropic, openai, openai-codex, openrouter, azure, bedrock, google or deepseek (default: whichever API key is set)")
	model := flag.String("model", "", "model ID (default: the provider's default)")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, *dir, *providerName, *model)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "branch:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, dir, providerName, modelID string) (err error) {
	// The SDK's own retries are turned off: withRetries repeats the call
	// instead, and the two would multiply.
	model, err := provider.FromEnv(providerName, modelID, provider.WithMaxRetries(0))
	if err != nil {
		return err
	}
	model = withRetries(model)
	store, err := filestore.Open(dir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()

	// The current time follows every message, so it is part of the branch:
	// a message asked again gets the time it was asked at.
	clock := inject.Inject{Sources: []inject.Source{inject.Clock{Location: time.Local}}}
	compactor := compact.Compactor{Compact: compact.Model(model), OnFailure: compactionFailed}
	// Latest opens at the last step written, which is where the user last wrote.
	sess, err := session.Open(ctx, store, session.Latest, assistant{model: model}, clock, compactor)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	t := &term{w: os.Stdout, input: newLineReader(ctx, os.Stdin, os.Stdout)}
	path, err := sess.Path(ctx)
	if err != nil {
		return err
	}
	t.printf("%s on this branch. Type /help for the commands.\n", messageCount(len(session.Turns(path))))
	// Recovery: finish a turn interrupted on this branch.
	if err := t.turn(ctx, sess); err != nil {
		return err
	}

	cmds := commands{t: t, store: store, sess: sess}
	for {
		text, ok := t.ask(ctx, "> ")
		if !ok {
			return nil
		}
		switch {
		case text == "":
			continue
		case strings.HasPrefix(text, "/"):
			if err := cmds.run(ctx, text); err != nil {
				return err
			}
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

const help = `  /tree             draw the messages of every branch; * marks where you are
  /edit N           go back to just before message N; your next message replaces it
  /goto N           continue after the answer to message N
  /system [text]    show or set the instructions of this branch
`

// commands runs the slash commands. Only store failures are returned;
// mistakes are reported to the user.
type commands struct {
	t     *term
	store treeStore
	sess  *session.Session
}

func (c commands) run(ctx context.Context, text string) error {
	name, arg, _ := strings.Cut(text, " ")
	arg = strings.TrimSpace(arg)
	switch name {
	case "/help":
		c.t.printf("%s", help)
		return nil
	case "/tree":
		return c.showTree(ctx)
	case "/edit", "/goto":
		return c.moveTo(ctx, name, arg)
	case "/system":
		return c.setSystem(ctx, arg)
	}
	c.t.printf("  unknown command %s\n%s", name, help)
	return nil
}

func (c commands) showTree(ctx context.Context) error {
	roots, numbered, err := readTree(ctx, c.store)
	if err != nil {
		return err
	}
	if len(numbered) == 0 {
		c.t.printf("  no messages yet\n")
		return nil
	}
	path, err := c.sess.Path(ctx)
	if err != nil {
		return err
	}
	// The next message follows the last one on this branch.
	var currentID string
	if turns := session.Turns(path); len(turns) > 0 {
		currentID = turns[len(turns)-1].ID
	}
	c.t.drawTree(roots, "", currentID)
	if currentID == "" {
		c.t.printf("  * at the start: your next message begins a new conversation\n")
	}
	return nil
}

// moveTo checks out the step before message arg for /edit, or the end of
// its answer for /goto.
func (c commands) moveTo(ctx context.Context, name, arg string) error {
	_, numbered, err := readTree(ctx, c.store)
	if err != nil {
		return err
	}
	n, err := strconv.Atoi(arg)
	isMessageNumber := err == nil && n >= 1 && n <= len(numbered)
	if !isMessageNumber {
		c.t.printf("  usage: %s N, with N from 1 to %d (see /tree)\n", name, len(numbered))
		return nil
	}
	target := numbered[n-1].turn
	if name == "/edit" {
		// ParentID is "" before the first message: the root.
		if err := c.sess.Checkout(ctx, target.ParentID); err != nil {
			return err
		}
		c.t.printf("  back before message %d: %s\n", n, oneLine(target.Text, 60))
		c.t.printf("  type the message that replaces it (the same text asks for another answer)\n")
		return nil
	}
	if err := c.sess.Checkout(ctx, target.EndID); err != nil {
		return err
	}
	c.t.printf("  after message %d: %s\n", n, oneLine(target.Text, 60))
	if target.Answer != "" {
		c.t.printf("     → %s\n", oneLine(target.Answer, 70))
	}
	// The turn may have been interrupted there; finish it, as on start.
	return c.t.turn(ctx, c.sess)
}

// setSystem shows the instructions of this branch when text is empty.
func (c commands) setSystem(ctx context.Context, text string) error {
	if text == "" {
		c.t.printf("  %s\n", systemText(c.sess.State()))
		return nil
	}
	// A Config step on this branch's path: other branches keep theirs.
	if err := c.sess.Do(ctx, session.SetSection{Name: "system", Text: text}); err != nil {
		return err
	}
	c.t.printf("  instructions of this branch changed\n")
	return nil
}

func messageCount(n int) string {
	if n == 1 {
		return "1 message"
	}
	return strconv.Itoa(n) + " messages"
}

func systemText(st session.State) string {
	for _, s := range st.Sections {
		if s.Name == "system" {
			return s.Text
		}
	}
	return ""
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

// assistant is the agent: a model and its default instructions.
type assistant struct {
	model ai.ChatModel
}

func (assistant) Name() string { return "assistant" }

func (a assistant) Install(b *session.Builder) error {
	b.AddModel("main", a.model)
	b.AddSection("system", defaultSystem)
	return nil
}

// treeStore is a store that can list the conversation tree, as filestore can.
type treeStore interface {
	session.Store
	session.Tree
}

// node is a user message in the tree; children holds the first message of
// each branch that follows it.
type node struct {
	number   int
	turn     session.Turn
	children []*node
}

// readTree builds the tree of user messages from the end of every branch.
// numbered[i] is message i+1, in the order /tree draws them. The store is
// read once; the path to each end is followed in memory.
func readTree(ctx context.Context, store treeStore) (roots, numbered []*node, err error) {
	steps, err := store.Steps(ctx)
	if err != nil {
		return nil, nil, &session.StoreError{Err: err}
	}
	byID := make(map[string]session.Step, len(steps))
	for _, step := range steps {
		byID[step.ID] = step
	}
	nodes := map[string]*node{}
	for _, leaf := range session.Leaves(steps) {
		var parent *node
		for _, turn := range session.Turns(pathTo(byID, leaf.ID)) {
			n, seen := nodes[turn.ID]
			if !seen {
				n = &node{turn: turn}
				nodes[turn.ID] = n
				if parent == nil {
					roots = append(roots, n)
				} else {
					parent.children = append(parent.children, n)
				}
			}
			parent = n
		}
	}
	var numberNodes func([]*node)
	numberNodes = func(nodes []*node) {
		for _, n := range nodes {
			numbered = append(numbered, n)
			n.number = len(numbered)
			numberNodes(n.children)
		}
	}
	numberNodes(roots)
	return roots, numbered, nil
}

// pathTo returns the steps from the root to id.
func pathTo(byID map[string]session.Step, id string) []session.Step {
	var path []session.Step
	for step, ok := byID[id]; ok; step, ok = byID[step.ParentID] {
		path = append(path, step)
	}
	slices.Reverse(path)
	return path
}

// drawTree prints nodes under prefix. A message with one reply continues
// the line; where the conversation branches, each branch is drawn under it.
func (t *term) drawTree(nodes []*node, prefix, currentID string) {
	for i, n := range nodes {
		linePrefix, childPrefix := prefix, prefix
		if len(nodes) > 1 {
			if i == len(nodes)-1 {
				linePrefix, childPrefix = prefix+"└─ ", prefix+"   "
			} else {
				linePrefix, childPrefix = prefix+"├─ ", prefix+"│  "
			}
		}
		mark := " "
		if n.turn.ID == currentID {
			mark = "*"
		}
		t.printf("  %s %s%d. %s\n", mark, linePrefix, n.number, oneLine(n.turn.Text, 60))
		if n.turn.Answer != "" {
			t.printf("    %s   → %s\n", childPrefix, oneLine(n.turn.Answer, 60))
		}
		t.drawTree(n.children, childPrefix, currentID)
	}
}

// term renders a session on a terminal and reads the user's input.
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
	return nil
}

func (t *term) show(ev agent.Event) {
	switch ev.Kind {
	case agent.EventTextDelta:
		if !ev.Thinking && ev.Text != "" {
			t.printf("%s", ev.Text)
			t.isMidLine = !strings.HasSuffix(ev.Text, "\n")
		}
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
				fmt.Fprintln(os.Stderr, "branch: read input:", err)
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
