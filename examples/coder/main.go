// Command coder is a terminal coding agent, after pi (earendil-works/pi). It
// works in a project with the official read, ls, find, grep, write, edit
// and bash tools.
//
// For long tasks the model keeps a todo list, shown when it changes, and is
// reminded of unfinished items before it ends its turn. It can ask you a
// question when it cannot go on without an answer: type the answer, or the
// number of an option, or an empty line to decline. A reply cut at the
// output limit is continued, and a model call that fails before the reply
// starts (an overloaded server, a dropped stream) is retried with backoff.
// Every message tells the model the local time.
//
// A turn has a budget of model calls (-max-steps): when it runs out, the
// model sums up what it did instead of stopping mid-way. A tool call that
// runs longer than -tool-timeout is cancelled. When a call's outcome is
// unknown (a command cut short may or may not have taken effect), the turn
// stops so that you can check before the agent goes on.
//
// Reading and searching are free; every write, edit and command waits for
// your approval. Answer y to allow the call, a to allow that tool for the
// rest of the conversation, or anything else to decline: your answer is
// passed to the agent as the reason. Approvals are durable: quit at the
// question (Ctrl-D) and it is asked again when the program starts; an "a"
// is recorded in the conversation, so it survives restarts too.
//
// The model can also run codemode scripts: JavaScript that chains, batches
// and filters calls to the other tools, so that only what it prints enters
// the context. A script needs no approval itself, but every call it makes
// goes through the same approval: a script cannot stop to ask, so its
// writes, edits and commands run only for tools you always allowed, and
// are declined otherwise.
//
// The project's AGENTS.md (or CLAUDE.md) is part of the instructions. Skills
// in .agents/skills, in the project and then in your home directory, are
// listed for the model, which loads one when a task matches it.
//
// Every run starts a new session unless told to continue one. A session has
// an ID such as 20250612-142233-k3f9qa and is stored in its own directory
// under $TMPDIR/harness/coder/sessions/<project>, where <project> is the project path
// with its separators replaced by dashes, as Claude Code does. A session in
// which nothing was said is not kept.
//
// With -analyze, every model call of the session (the compaction ones too)
// is recorded in the session directory, in analyzer.jsonl, and analyzed on
// a web page at that address: what the context is made of, what changed
// since the previous call, and the cache hits, cost and latency the
// provider reported. The page of the open session is at /<session ID>/,
// and / leads to it. The page shows the whole conversation; keep the
// address on localhost.
//
// Usage:
//
//	export ANTHROPIC_API_KEY=...   # or OPENAI_API_KEY (and OPENAI_BASE_URL), OPENROUTER_API_KEY,
//	                               # AZURE_OPENAI_API_KEY, GEMINI_API_KEY…
//	go run ./examples/coder [-root .] [-c | -r ID] [-sessions DIR] \
//	    [-cmd-timeout 5m] [-tool-timeout 30m] [-max-steps 80] \
//	    [-provider anthropic|openai|openai-codex|openrouter|azure|bedrock|google|deepseek] [-model ID] [-analyze localhost:9000]
//	go run ./examples/coder -l    # list the sessions of the project
//
// -c continues the most recently updated session of the project; -r
// resumes the session with that ID, or the one whose ID starts or ends
// with it.
//
// Commands:
//
//	/sessions      list the sessions of the project
//	/new           start a new session
//	/resume ID     switch to another session
//
// Enter sends a message and Ctrl-D quits. Ctrl-C stops a reply in progress,
// records it as aborted, and quits. Use one process per session.
package main

import (
	"bufio"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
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
	"github.com/xlanstar/harness/extension/analyzer"
	"github.com/xlanstar/harness/extension/approval"
	"github.com/xlanstar/harness/extension/askuser"
	"github.com/xlanstar/harness/extension/bash"
	"github.com/xlanstar/harness/extension/codemode"
	"github.com/xlanstar/harness/extension/compact"
	"github.com/xlanstar/harness/extension/edit"
	"github.com/xlanstar/harness/extension/find"
	"github.com/xlanstar/harness/extension/grep"
	"github.com/xlanstar/harness/extension/inject"
	"github.com/xlanstar/harness/extension/limit"
	"github.com/xlanstar/harness/extension/ls"
	"github.com/xlanstar/harness/extension/read"
	"github.com/xlanstar/harness/extension/rules"
	"github.com/xlanstar/harness/extension/skill"
	"github.com/xlanstar/harness/extension/todo"
	"github.com/xlanstar/harness/extension/uncertain"
	"github.com/xlanstar/harness/extension/validate"
	"github.com/xlanstar/harness/extension/write"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/filestore"
)

type options struct {
	root, sessionsDir                  string
	shouldContinueLast, shouldListOnly bool
	resumeRef                          string
	cmdTimeout                         time.Duration
	toolTimeout                        time.Duration
	maxSteps                           int
	providerName, modelID              string
	analyzeAddr                        string
}

func main() {
	var o options
	flag.StringVar(&o.root, "root", ".", "project directory the agent works in")
	flag.StringVar(&o.sessionsDir, "sessions", "",
		"directory where the sessions of the project are stored (default: $TMPDIR/harness/coder/sessions/<project>)")
	flag.BoolVar(&o.shouldContinueLast, "c", false, "continue the most recently updated session of the project")
	flag.StringVar(&o.resumeRef, "r", "",
		"resume the session with this ID, or the one whose ID starts or ends with it")
	flag.BoolVar(&o.shouldListOnly, "l", false, "list the sessions of the project and exit")
	flag.DurationVar(&o.cmdTimeout, "cmd-timeout", 5*time.Minute, "time limit of a command when the model sets none")
	flag.DurationVar(&o.toolTimeout, "tool-timeout", 30*time.Minute,
		"time limit of any tool call, commands and scripts included")
	flag.IntVar(&o.maxSteps, "max-steps", 80, "maximum model calls per turn")
	flag.StringVar(&o.providerName, "provider", "",
		"anthropic, openai, openai-codex, openrouter, azure, bedrock, google or deepseek (default: whichever API key is set)")
	flag.StringVar(&o.modelID, "model", "", "model ID (default: the provider's default)")
	flag.StringVar(&o.analyzeAddr, "analyze", "",
		"record model calls and serve their analysis at this address (e.g. localhost:9000)")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, o)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "coder:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, o options) (err error) {
	if o.shouldContinueLast && o.resumeRef != "" {
		return errors.New("use -c or -r, not both")
	}
	root, err := projectRoot(o.root)
	if err != nil {
		return err
	}
	sessionsDir, err := resolveSessionsDir(o.sessionsDir, root)
	if err != nil {
		return err
	}
	if o.shouldListOnly {
		return listSessions(ctx, os.Stdout, sessionsDir, "")
	}
	// Find the session before anything slower, so a wrong ID fails at once.
	id, err := sessionToOpen(sessionsDir, o)
	if err != nil {
		return err
	}

	model, err := newModel(o)
	if err != nil {
		return err
	}
	// Extensions must not do I/O, so everything they show the model is read
	// now: the project instructions and the skill catalog.
	project, err := projectInstructions(root)
	if err != nil {
		return err
	}
	skills := loadSkills(ctx, root)

	cfg := conversationConfig{exts: extensions(o, root, model, project, skills)}
	if o.analyzeAddr != "" {
		var stopAnalysis func() error
		if cfg.analysis, stopAnalysis, err = startAnalysis(ctx, o.analyzeAddr); err != nil {
			return err
		}
		defer func() { err = errors.Join(err, stopAnalysis()) }()
	}
	c := &chat{sessionsDir: sessionsDir, cfg: cfg}
	if c.conv, err = openConversation(ctx, sessionsDir, id, cfg); err != nil {
		return err
	}
	defer func() {
		if c.conv.sess.State().Head != "" {
			fmt.Printf("session %s · continue it with -r %s\n", c.conv.id, c.conv.id)
		}
		err = errors.Join(err, c.conv.close())
	}()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c.term = &term{w: os.Stdout, input: newLineReader(ctx, os.Stdin, os.Stdout)}
	c.term.greet(root, project, skills)
	c.term.banner(c.conv)
	return ignoreQuit(c.converse(ctx))
}

// projectRoot returns the absolute path of dir, which must be a directory.
func projectRoot(dir string) (string, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(root)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", root)
	}
	return root, nil
}

func newModel(o options) (ai.ChatModel, error) {
	// The SDK's own retries are turned off: retry.Wrap repeats the call
	// instead, and the two would multiply.
	model, err := provider.FromEnv(o.providerName, o.modelID, provider.WithMaxRetries(0))
	if err != nil {
		return nil, err
	}
	return retry.Wrap(model, retry.Policy{
		OnRetry: func(_ context.Context, n int, delay time.Duration, err error) {
			fmt.Fprintf(os.Stderr, "  (retry %d in %s: %v)\n", n, delay.Round(time.Second), err)
		},
	}), nil
}

func loadSkills(ctx context.Context, root string) skill.Skills {
	sources := []skill.Source{skill.Dir(filepath.Join(root, ".agents", "skills"))}
	if home, err := os.UserHomeDir(); err == nil {
		sources = append(sources, skill.Dir(filepath.Join(home, ".agents", "skills")))
	}
	skills, err := skill.Load(ctx, sources...)
	if err != nil {
		fmt.Fprintln(os.Stderr, "coder: warning:", err) // the skills that loaded are still usable
	}
	return skills
}

func extensions(
	o options,
	root string,
	model ai.ChatModel,
	project instructions,
	skills skill.Skills,
) []session.Extension {
	exts := []session.Extension{
		// Stop and Limit end turns from AfterIteration, so they come before
		// validate.Reply and codemode, which write steps there: a crash in
		// between would lose the End.
		uncertain.Stop{},
		// Before approval too: calls over the limit are blocked, not asked about.
		limit.Limit{MaxModelCalls: o.maxSteps, ToolTimeout: o.toolTimeout},
		validate.Reply{MaxContinues: 2},
		assistant{model: model, root: root, project: project, maxSteps: o.maxSteps},
		// The model cannot know the date: every message is followed by the
		// local time, which stays in the conversation.
		inject.Inject{Sources: []inject.Source{inject.Clock{Location: time.Local}}},
		read.Tool{Dir: root},
		ls.Tool{Dir: root},
		find.Tool{Dir: root},
		grep.Tool{Dir: root},
		write.Tool{Dir: root},
		edit.Tool{Dir: root},
		bash.Tool{Dir: root, Timeout: o.cmdTimeout},
		skills,
		codemode.Tool{},
		todo.Tool{},
		todo.Guard{},
		askuser.Tool{},
		// Reading and searching are free; writes, edits and commands wait for the user.
		approval.Gate{Needs: needsApproval},
	}
	// rules.Collect also gathers the rules of approval.Gate and todo.Tool.
	return append(exts,
		rules.Collect(codingRules, exts...),
		compact.Compactor{Compact: compact.Model(model), OnFailure: compactionFailed},
	)
}

// chat is the conversation with the user, who may switch between sessions.
type chat struct {
	term        *term
	sessionsDir string
	cfg         conversationConfig
	conv        *conversation
}

// converse runs a turn for every message until the user quits (errQuit).
func (c *chat) converse(ctx context.Context) error {
	// Recovery: finish an interrupted turn or ask the approvals that were
	// waiting when the program last stopped.
	if err := c.term.turn(ctx, c.conv.sess); err != nil {
		return err
	}
	for {
		text, err := c.term.ask(ctx, "> ")
		if err != nil {
			return err
		}
		if text == "" {
			continue
		}
		hasTurn, err := c.handle(ctx, text)
		if err != nil {
			return err
		}
		if !hasTurn {
			continue
		}
		if err := c.term.turn(ctx, c.conv.sess); err != nil {
			return err
		}
	}
}

// handle sends a message or carries out a command, and reports whether the
// session has a turn to run then: a session switched to may have one to
// finish.
func (c *chat) handle(ctx context.Context, text string) (hasTurn bool, err error) {
	switch name, arg := parseCommand(text); name {
	case commandSessions:
		if err := listSessions(ctx, c.term.w, c.sessionsDir, c.conv.id); err != nil {
			c.term.printf("error: %v\n", err)
		}
		return false, nil
	case commandNew, commandResume:
		next, err := c.term.switchTo(ctx, c.sessionsDir, c.conv, name, arg, c.cfg)
		if err != nil || next == nil {
			return false, err
		}
		c.conv = next
		c.term.banner(next)
		return true, nil
	default:
		return true, c.conv.sess.Do(ctx, session.Send{Msg: ai.UserText(text)})
	}
}

// sessionToOpen returns the session -r or -c asks for, or "" for a new one.
func sessionToOpen(sessionsDir string, o options) (string, error) {
	switch {
	case o.resumeRef != "":
		return findSession(sessionsDir, o.resumeRef)
	case o.shouldContinueLast:
		id, err := latestSession(sessionsDir)
		if err == nil && id == "" {
			fmt.Println("no session to continue; starting a new one")
		}
		return id, err
	}
	return "", nil
}

const (
	commandSessions = "/sessions"
	commandNew      = "/new"
	commandResume   = "/resume"
)

// parseCommand returns an empty name for anything but a command: the line
// is then a message.
func parseCommand(text string) (name, arg string) {
	name, arg, _ = strings.Cut(text, " ")
	switch name {
	case commandSessions, commandNew, commandResume:
		return name, strings.TrimSpace(arg)
	}
	return "", ""
}

// switchTo opens the session a /new or /resume asks for and closes the
// current one. A mistake the user can correct is reported and returns a nil
// conversation; only a failure to close the current session is an error.
func (t *term) switchTo(
	ctx context.Context,
	sessionsDir string,
	current *conversation,
	name, arg string,
	cfg conversationConfig,
) (*conversation, error) {
	var id string
	if name == commandResume {
		if arg == "" {
			t.printf("usage: /resume ID (see /sessions)\n")
			return nil, nil
		}
		var err error
		if id, err = findSession(sessionsDir, arg); err != nil {
			t.printf("error: %v\n", err)
			return nil, nil
		}
		if id == current.id {
			t.printf("already in session %s\n", id)
			return nil, nil
		}
	}
	next, err := openConversation(ctx, sessionsDir, id, cfg)
	if err != nil {
		t.printf("error: %v\n", err)
		return nil, nil
	}
	if err := current.close(); err != nil {
		return nil, errors.Join(err, next.close())
	}
	return next, nil
}

func (t *term) greet(root string, project instructions, skills skill.Skills) {
	t.printf("coder in %s", root)
	if project.path != "" {
		t.printf(" · %s", filepath.Base(project.path))
	}
	if len(skills) > 0 {
		t.printf(" · %d skills", len(skills))
	}
	t.printf("\n")
}

func (t *term) banner(c *conversation) {
	if c.isNew {
		t.printf("session %s (new)\n", c.id)
	} else {
		t.printf("session %s (resumed)\n", c.id)
		if last := c.sess.State().LastUserText(); last != "" {
			t.printf("  last asked: %s\n", oneLine(last, 100))
		}
	}
	if c.analysisURL != "" {
		t.printf("  model calls analyzed at %s\n", c.analysisURL)
	}
}

// conversationConfig is what every conversation is opened with.
type conversationConfig struct {
	// exts lack the analyzer: openConversation adds it because it records
	// into the session directory.
	exts     []session.Extension
	analysis *analysisServer // nil without -analyze
}

// conversation is an open session and the store it lives in: one directory
// per session, named by its ID.
type conversation struct {
	id, dir string
	isNew   bool
	store   *filestore.Store
	sess    *session.Session

	// Set only with -analyze.
	closeRecorderLog func() error
	analysisURL      string
}

// openConversation opens a new session when id is empty.
func openConversation(ctx context.Context, sessionsDir, id string, cfg conversationConfig) (*conversation, error) {
	c := &conversation{id: id}
	if id == "" {
		var err error
		if c.id, err = createSession(sessionsDir); err != nil {
			return nil, err
		}
		c.isNew = true
	}
	c.dir = filepath.Join(sessionsDir, c.id)
	store, err := filestore.Open(c.dir)
	if err != nil {
		return nil, err
	}
	c.store = store
	exts := slices.Clone(cfg.exts)
	var recorder *analyzer.Recorder
	if cfg.analysis != nil {
		// The model calls of earlier runs are loaded from analyzer.jsonl in
		// the session directory, and the new ones appended to it.
		recorder = &analyzer.Recorder{}
		if c.closeRecorderLog, err = recorder.OpenLog(filepath.Join(c.dir, "analyzer.jsonl")); err != nil {
			return nil, errors.Join(err, store.Close())
		}
		// After every model middleware, so it sees the requests as they
		// are sent, the compactor's summaries included.
		exts = append(exts, analyzer.Analyzer{Recorder: recorder})
	}
	if c.sess, err = session.Open(ctx, store, session.Latest, exts...); err != nil {
		return nil, errors.Join(err, c.closeFiles())
	}
	if cfg.analysis != nil {
		c.analysisURL = cfg.analysis.serve(c.id, recorder.Handler())
	}
	return c, nil
}

// closeFiles also reports the recorder's log write errors, which it could
// not return when they happened.
func (c *conversation) closeFiles() error {
	err := c.store.Close()
	if c.closeRecorderLog != nil {
		err = errors.Join(err, c.closeRecorderLog())
	}
	return err
}

// close closes the conversation's files, and removes a new session in which
// nothing was said so that it does not clutter the list.
func (c *conversation) close() error {
	isEmpty := c.sess.State().Head == ""
	if err := c.closeFiles(); err != nil {
		return err
	}
	if c.isNew && isEmpty {
		return os.RemoveAll(c.dir)
	}
	return nil
}

// analysisServer serves the analysis of the open conversation at
// /<session ID>/; / leads there. It follows /new and /resume.
type analysisServer struct {
	base string // http://host:port

	mu      sync.Mutex
	path    string // /<session ID>/, or "" before the first session
	handler http.Handler
}

// startAnalysis serves the analysis on addr until stop.
func startAnalysis(ctx context.Context, addr string) (s *analysisServer, stop func() error, err error) {
	s = &analysisServer{}
	ctx, stopServing := context.WithCancel(ctx)
	base, waitServer, err := analyzer.Serve(ctx, addr, s)
	if err != nil {
		stopServing()
		return nil, nil, err
	}
	s.base = base
	stop = func() error {
		stopServing()
		return waitServer()
	}
	return s, stop, nil
}

// serve makes handler the analysis of session id and returns its URL.
func (s *analysisServer) serve(id string, handler http.Handler) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.path, s.handler = "/"+id+"/", http.StripPrefix("/"+id, handler)
	return s.base + s.path
}

func (s *analysisServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	path, handler := s.path, s.handler
	s.mu.Unlock()
	switch {
	case path == "":
		http.Error(w, "no session is open", http.StatusNotFound)
	case r.URL.Path == "/":
		http.Redirect(w, r, path, http.StatusFound)
	case strings.HasPrefix(r.URL.Path, path):
		handler.ServeHTTP(w, r)
	default:
		http.Error(w, "that session is not open; the open one is at "+path, http.StatusNotFound)
	}
}

// resolveSessionsDir defaults flagDir to the per-project directory under
// $TMPDIR/harness/coder, outside the project, which is often a repository.
func resolveSessionsDir(flagDir, root string) (string, error) {
	if flagDir != "" {
		return filepath.Abs(flagDir)
	}
	return filepath.Join(os.TempDir(), "harness", "coder", "sessions", projectSlug(root)), nil
}

// projectSlug names a project directory as a single path element:
// /Users/me/app becomes -Users-me-app.
func projectSlug(root string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(`/\:`, r) {
			return '-'
		}
		return r
	}, root)
}

// createSession makes the directory of a new session and returns its ID:
// the UTC time, so IDs sort by age, and a random suffix.
func createSession(sessionsDir string) (string, error) {
	if err := os.MkdirAll(sessionsDir, 0o750); err != nil {
		return "", err
	}
	for {
		id := time.Now().UTC().Format("20060102-150405") + "-" + strings.ToLower(rand.Text()[:6])
		err := os.Mkdir(filepath.Join(sessionsDir, id), 0o750)
		if errors.Is(err, fs.ErrExist) {
			continue // the same second and suffix: draw again
		}
		if err != nil {
			return "", err
		}
		return id, nil
	}
}

type sessionInfo struct {
	id      string
	updated time.Time
}

// nonEmptySessions returns the sessions in which something was said, the
// most recently updated first.
func nonEmptySessions(sessionsDir string) ([]sessionInfo, error) {
	entries, err := os.ReadDir(sessionsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []sessionInfo
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if updated, ok := lastWrite(filepath.Join(sessionsDir, e.Name())); ok {
			list = append(list, sessionInfo{id: e.Name(), updated: updated})
		}
	}
	slices.SortFunc(list, func(a, b sessionInfo) int { return b.updated.Compare(a.updated) })
	return list, nil
}

// lastWrite is when the files of a session directory were last written;
// false when none of them has content.
func lastWrite(dir string) (time.Time, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return time.Time{}, false
	}
	var last time.Time
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		hasContent := info.Mode().IsRegular() && info.Size() != 0
		if !hasContent {
			continue
		}
		if info.ModTime().After(last) {
			last = info.ModTime()
		}
	}
	return last, !last.IsZero()
}

// latestSession is the most recently updated session, or "" when there is
// none.
func latestSession(sessionsDir string) (string, error) {
	list, err := nonEmptySessions(sessionsDir)
	if err != nil || len(list) == 0 {
		return "", err
	}
	return list[0].id, nil
}

// findSession resolves ref to a session ID: the ID itself, or the only one
// that starts or ends with ref, so that the random suffix is enough.
func findSession(sessionsDir, ref string) (string, error) {
	list, err := nonEmptySessions(sessionsDir)
	if err != nil {
		return "", err
	}
	var matches []string
	for _, s := range list {
		if s.id == ref {
			return s.id, nil
		}
		if strings.HasPrefix(s.id, ref) || strings.HasSuffix(s.id, ref) {
			matches = append(matches, s.id)
		}
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("no session %q in %s", ref, sessionsDir)
	case 1:
		return matches[0], nil
	}
	return "", fmt.Errorf("%q matches %d sessions: %s", ref, len(matches), strings.Join(matches, ", "))
}

// listSessions marks currentID with a star.
func listSessions(ctx context.Context, w io.Writer, sessionsDir, currentID string) error {
	list, err := nonEmptySessions(sessionsDir)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		_, err := fmt.Fprintf(w, "no sessions in %s\n", sessionsDir)
		return err
	}
	for _, s := range list {
		mark := " "
		if s.id == currentID {
			mark = "*"
		}
		updated := s.updated.Local().Format("2006-01-02 15:04")
		asked := lastAsked(ctx, filepath.Join(sessionsDir, s.id))
		if _, err := fmt.Fprintf(w, "%s %s  %s  %s\n", mark, s.id, updated, asked); err != nil {
			return err
		}
	}
	return nil
}

func lastAsked(ctx context.Context, dir string) string {
	store, err := filestore.Open(dir)
	if err != nil {
		return "(" + err.Error() + ")"
	}
	defer func() { _ = store.Close() }() // only read
	path, err := store.Path(ctx, session.Latest)
	if err != nil {
		return "(" + err.Error() + ")"
	}
	return oneLine(session.Project(path, session.Defaults{}).LastUserText(), 60)
}

// errQuit means the user left: end of input or Ctrl-C.
var errQuit = errors.New("quit")

func ignoreQuit(err error) error {
	if errors.Is(err, errQuit) {
		return nil
	}
	return err
}

// needsApproval is approval.MayChange, except for codemode: a script only
// acts through its nested calls, and the gate sees each of them.
func needsApproval(spec agent.ToolSpec) bool {
	return spec.Name != codemode.ToolName && approval.MayChange(spec)
}

// codingRules are the application's own rules; approval.Gate and todo.Tool
// add their own (see rules.Collect).
var codingRules = []string{
	"Use codemode to batch independent reads, chain calls or filter large output instead of making many separate calls.",
	"A codemode script cannot wait for approval: its write, edit and bash calls are declined " +
		"unless the user always allowed that tool, so make such calls directly.",
	"Call todo_write and ask_user directly, not from a codemode script: " +
		"a script cannot wait for an answer, and its calls do not update the todo list.",
	"Read a file before you edit it, and read enough of it to understand the code you change.",
	"Use edit for changes to existing files and write only for new files or complete rewrites.",
	"Keep changes focused on the task: do not reformat or refactor unrelated code.",
	"After changing code, build it or run the relevant tests when the project has them, and fix what you broke.",
	"Explore with ls, find and grep and look at files with read, not with their bash equivalents; " +
		"use bash for git, builds and tests.",
	"Be concise. Mention file paths when you talk about files.",
}

// instructions is the zero value when the project has no instructions file.
type instructions struct {
	path, text string
}

const maxInstructionBytes = 64 << 10

func projectInstructions(root string) (instructions, error) {
	for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
		path := filepath.Join(root, name)
		data, err := os.ReadFile(path) //nolint:gosec // G304: a file of the project the user chose
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return instructions{}, err
		case len(data) > maxInstructionBytes:
			return instructions{}, fmt.Errorf("%s is larger than %d KiB", path, maxInstructionBytes>>10)
		}
		return instructions{path: path, text: strings.TrimSpace(string(data))}, nil
	}
	return instructions{}, nil
}

type assistant struct {
	model    ai.ChatModel
	root     string
	project  instructions
	maxSteps int // model calls per turn, to size the circuit breaker
}

func (assistant) Name() string { return "assistant" }

func (a assistant) Install(b *session.Builder) error {
	b.AddModel("main", a.model)
	b.AddSection("system", "You are an expert coding agent working in the project at "+a.root+
		" on "+runtime.GOOS+". You help the user by reading code, editing files and running commands. "+
		"Relative paths are relative to the project directory.")
	if a.project.text != "" {
		b.AddSection("project", "<project_instructions path=\""+a.project.path+"\">\n"+
			a.project.text+"\n</project_instructions>")
	}
	// Only a backstop (it counts per run): the limit extension ends the
	// turn first, with an answer.
	b.SetMaxIterations(max(2*a.maxSteps, session.DefaultMaxIterations))
	return nil
}

// term renders a session on a terminal and asks the user questions.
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

// ask prints prompt and waits for a line; errQuit at end of input or Ctrl-C.
func (t *term) ask(ctx context.Context, prompt string) (string, error) {
	if line, ok := t.input.readLine(ctx, prompt); ok {
		return strings.TrimSpace(line), nil
	}
	t.printf("\n")
	return "", errQuit
}

// turn runs the agent until the turn ends, asking for approvals and
// answers whenever it pauses. A failed model call ends the turn but not the
// program; a failed store write does.
func (t *term) turn(ctx context.Context, sess *session.Session) error {
	before := sess.State().Usage
	plan := todo.List(sess.State())
	for {
		var lastEvent agent.Event
		for ev, err := range sess.Run(ctx) {
			if err != nil {
				t.endLine()
				if errors.As(err, new(*session.StoreError)) {
					return err
				}
				t.printf("error: %v\n", err)
				return nil
			}
			if ev.Kind == agent.EventIterationStart {
				plan = t.showPlan(plan, todo.List(sess.State()))
			}
			t.showEvent(ev)
			lastEvent = ev
		}
		st := sess.State()
		isWaitingForUser := lastEvent.Reason == session.ReasonSuspended &&
			len(approval.Waiting(st))+len(askuser.Waiting(st)) > 0
		if !isWaitingForUser {
			if u := st.Usage; u.Output > before.Output {
				t.printf("  %s\n", turnUsage(before, u))
			}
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

// showPlan prints the todo list when it differs from the one shown, and
// returns it.
func (t *term) showPlan(shown, plan []todo.Item) []todo.Item {
	if slices.Equal(shown, plan) {
		return shown
	}
	t.endLine()
	marks := map[todo.Status]string{
		todo.StatusPending:    " ",
		todo.StatusInProgress: ">",
		todo.StatusCompleted:  "x",
		todo.StatusCancelled:  "-",
	}
	for _, item := range plan {
		t.printf("  [%s] %s\n", marks[item.Status], item.Content)
	}
	return plan
}

// question asks one of the model's questions until the answer is one the
// tool accepts. A number picks an option, unless it is an option.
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
		choice, err := strconv.Atoi(text)
		isOptionNumber := err == nil && choice >= 1 && choice <= len(q.Options)
		if isOptionNumber && !slices.Contains(q.Options, answer) {
			answer, ok = q.Options[choice-1], true
		}
		if ok {
			return askuser.Reply{Answer: answer}, nil
		}
		t.printf("  choose one of the options\n")
	}
}

func (t *term) approve(ctx context.Context, call session.PendingCall) (approval.Decision, error) {
	t.endLine()
	t.printf("\n%s\n", describeCall(call))
	answer, err := t.ask(ctx, fmt.Sprintf("  allow? [y]es, [a]lways allow %s, [N]o or say why not: ", call.Name))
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

// maxPreviewLines bounds what an approval question shows of a call.
const maxPreviewLines = 40

// describeCall shows what a call will do, in the terms of its tool.
func describeCall(call session.PendingCall) string {
	var in struct {
		Path    string `json:"path"`
		Command string `json:"command"`
		Timeout int    `json:"timeout"`
		Content string `json:"content"`
		Edits   []struct {
			OldText string `json:"oldText"`
			NewText string `json:"newText"`
		} `json:"edits"`
	}
	var ex excerpt
	switch err := json.Unmarshal(call.Args, &in); {
	case err == nil && call.Name == "bash":
		ex.addLines("  $ ", "    ", in.Command)
		if in.Timeout > 0 {
			ex.addLinef("  (timeout %ds)", in.Timeout)
		}
	case err == nil && call.Name == "write":
		ex.addLinef("  write %s (%d lines)", in.Path, strings.Count(in.Content, "\n")+1)
		ex.addLines("    ", "    ", in.Content)
	case err == nil && call.Name == "edit":
		ex.addLinef("  edit %s", in.Path)
		for _, e := range in.Edits {
			ex.addLines("  - ", "  - ", e.OldText)
			ex.addLines("  + ", "  + ", e.NewText)
		}
	default:
		ex.addLinef("  %s %s", call.Name, call.Args)
	}
	return ex.String()
}

// excerpt is the text of an approval question, cut after maxPreviewLines
// lines. The lines past the cut are only counted, not copied: approving a
// 1 MiB write builds 40 lines, not a 1 MiB string split into a slice.
type excerpt struct {
	sb        strings.Builder
	lineCount int
}

func (e *excerpt) addLinef(format string, args ...any) {
	e.addLines("", "", fmt.Sprintf(format, args...))
}

// addLines drops the trailing newlines of s, which would only add empty
// lines to the question.
func (e *excerpt) addLines(firstPrefix, restPrefix, s string) {
	s = strings.TrimRight(s, "\n")
	for prefix := firstPrefix; ; prefix = restPrefix {
		if e.lineCount >= maxPreviewLines {
			e.lineCount += strings.Count(s, "\n") + 1
			return
		}
		line, rest, hasMore := strings.Cut(s, "\n")
		if e.lineCount > 0 {
			e.sb.WriteByte('\n')
		}
		e.sb.WriteString(prefix)
		e.sb.WriteString(line)
		e.lineCount++
		if !hasMore {
			return
		}
		s = rest
	}
}

func (e *excerpt) String() string {
	if more := e.lineCount - maxPreviewLines; more > 0 {
		return fmt.Sprintf("%s\n  … %d more lines", e.sb.String(), more)
	}
	return e.sb.String()
}

// turnUsage counts input tokens cached or not, output tokens thinking
// included, and shows the cost only when the model's pricing is known.
func turnUsage(before, after ai.Usage) string {
	in := after.Input + after.CacheRead + after.CacheWrite - before.Input - before.CacheRead - before.CacheWrite
	var b strings.Builder
	fmt.Fprintf(&b, "[%d in", in)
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

func (t *term) showEvent(ev agent.Event) {
	switch ev.Kind {
	case agent.EventTextDelta:
		if !ev.Thinking && ev.Text != "" {
			t.printf("%s", ev.Text)
			t.isMidLine = !strings.HasSuffix(ev.Text, "\n")
		}
	case agent.EventToolDone:
		t.endLine()
		mark := "✓"
		if ev.Result.IsError {
			mark = "✗"
		}
		indent := "  "
		if ev.ParentCallID != "" {
			indent = "      " // a call made by a codemode script
		}
		t.printf("%s%s %s %s\n", indent, mark, ev.Tool, callSummary(ev))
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
		case validate.ReasonLength:
			t.printf("  (the reply was cut at the output limit)\n")
		case validate.ReasonEmpty:
			t.printf("  (the model gave no reply)\n")
		case limit.ReasonModelCalls:
			t.printf("  (step limit reached: the reply is what was done so far)\n")
		case uncertain.Reason:
			t.printf("  (stopped: a tool's outcome is unknown; check what it did, then tell the agent)\n")
		}
	}
}

// callSummary is one line: what the call was made with, and the result when
// it failed.
func callSummary(ev agent.Event) string {
	var in struct {
		Path    string `json:"path"`
		Command string `json:"command"`
		Name    string `json:"name"`
		Code    string `json:"code"`
		Pattern string `json:"pattern"`
	}
	_ = json.Unmarshal(ev.Args, &in) // best effort: the line is informational
	what := cmp.Or(in.Path, in.Command, in.Name, in.Code)
	if in.Pattern != "" { // find and grep
		what = strings.TrimSpace(in.Pattern + " " + in.Path)
	}
	if ev.Result.IsError {
		return oneLine(what, 60) + ": " + oneLine(ev.Result.Text(), 100)
	}
	if ev.Tool == "bash" {
		var out bash.Output
		if json.Unmarshal(ev.Result.Data, &out) == nil && out.ExitCode != 0 {
			return fmt.Sprintf("%s (exit %d)", oneLine(what, 80), out.ExitCode)
		}
	}
	return oneLine(what, 100)
}

// oneLine collapses whitespace to single spaces and cuts after limit runes,
// marking the cut with "…". It stops reading at the cut, so a 32 KiB tool
// result costs no more than the line printed for it.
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
				fmt.Fprintln(os.Stderr, "coder: read input:", err)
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

// compactionFailed only informs: the turn goes on, and the compaction is not
// tried again in this turn.
func compactionFailed(_ context.Context, err error) {
	fmt.Fprintf(os.Stderr, "  (compaction failed: %v)\n", err)
}
