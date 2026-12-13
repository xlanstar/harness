// Command research answers a question by searching the web and reading
// pages, as a batch job that survives crashes.
//
// Progress goes to stderr and the final answer to stdout, so the output can
// be piped. Every step is written to -dir before the job moves on: if the
// process is killed (kill -9, OOM, a deploy), run it again without a
// question and it continues from the last step, without fetching again the
// pages it has already read.
//
// Usage:
//
//	export ANTHROPIC_API_KEY=...   # or OPENAI_API_KEY (and OPENAI_BASE_URL), OPENROUTER_API_KEY,
//	                               # AZURE_OPENAI_API_KEY, GEMINI_API_KEY…
//	export PARALLEL_API_KEY=...    # optional: search with Parallel, and read pages that refuse bots
//	export BRAVE_API_KEY=...       # optional: search with Brave; likewise TAVILY_API_KEY, EXA_API_KEY,
//	                               # SERPER_API_KEY, PERPLEXITY_API_KEY and JINA_API_KEY
//	export SEARXNG_URL=...         # optional: search with your SearXNG instance
//	go run ./examples/research "What changed in the latest Go release?"
//	go run ./examples/research    # continue the job after a crash
//
// The job is stored in $TMPDIR/harness/research; -dir keeps jobs apart.
//
// Long jobs keep a todo list, printed to stderr when it changes; the model
// is reminded of unfinished items before it answers. Each question has a
// budget of model calls, page fetches and dollars: when it runs out, the
// model answers with what it has found instead of stopping mid-way. An
// answer cut at the output limit is continued, up to twice. A model call
// that fails before the reply starts (an overloaded server, a dropped
// stream) is retried with backoff.
//
// Searches go to the configured providers in the order above, and to
// DuckDuckGo (keyless) when they fail or none is. Pages are read directly;
// with PARALLEL_API_KEY, a page whose site answers with an error status
// (often a bot check) is read through Parallel instead. Long pages are read
// in parts, and reading on reuses the page recorded in -dir instead of
// fetching it again.
//
// Asking another question in a finished job's -dir continues the same
// research conversation. Pages on private and loopback addresses are
// refused unless -allow-private is set.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/provider"
	"github.com/xlanstar/harness/ai/retry"
	"github.com/xlanstar/harness/extension/compact"
	"github.com/xlanstar/harness/extension/inject"
	"github.com/xlanstar/harness/extension/limit"
	"github.com/xlanstar/harness/extension/rules"
	"github.com/xlanstar/harness/extension/todo"
	"github.com/xlanstar/harness/extension/toolresult"
	"github.com/xlanstar/harness/extension/validate"
	"github.com/xlanstar/harness/extension/web"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/filestore"
)

func main() {
	// Outside the working directory, which is often a repository.
	dir := flag.String("dir", filepath.Join(os.TempDir(), "harness", "research"), "directory where the job is stored")
	allowPrivate := flag.Bool("allow-private", false, "allow fetching private and loopback addresses")
	maxSteps := flag.Int("max-steps", 30, "maximum model calls per question")
	maxUSD := flag.Float64("max-usd", 2, "maximum cost per question in US dollars (0: no limit)")
	providerName := flag.String("provider", "",
		"anthropic, openai, openai-codex, openrouter, azure, bedrock, google or deepseek (default: whichever API key is set)")
	model := flag.String("model", "", "model ID (default: the provider's default)")
	flag.Usage = func() {
		_, _ = fmt.Fprintf(flag.CommandLine.Output(), "usage: research [flags] [question]\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, options{
		dir:          *dir,
		allowPrivate: *allowPrivate,
		budget:       limit.Limit{MaxModelCalls: *maxSteps, MaxToolCalls: 3 * *maxSteps, MaxTurnUSD: *maxUSD},
		providerName: *providerName,
		modelID:      *model,
		question:     strings.Join(flag.Args(), " "),
	})
	stop()
	switch {
	case errors.Is(err, errInterrupted):
		fmt.Fprintln(os.Stderr, "research: interrupted; the job is recorded as aborted")
		os.Exit(130)
	case err != nil:
		fmt.Fprintln(os.Stderr, "research:", err)
		os.Exit(1)
	}
}

var errInterrupted = errors.New("interrupted")

type options struct {
	dir          string
	allowPrivate bool
	budget       limit.Limit // per question
	providerName string
	modelID      string
	question     string // "": continue or reprint the job in dir
}

func run(ctx context.Context, opts options) (err error) {
	// The SDK's own retries are turned off: retry.Wrap repeats the call
	// instead, and the two would multiply. The compactor uses the same
	// wrapped model.
	model, err := provider.FromEnv(opts.providerName, opts.modelID, provider.WithMaxRetries(0))
	if err != nil {
		return err
	}
	model = retry.Wrap(model, retry.Policy{
		OnRetry: func(_ context.Context, n int, delay time.Duration, err error) {
			logf("  (retry %d in %s: %v)\n", n, delay.Round(time.Second), err)
		},
	})
	store, err := filestore.Open(opts.dir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()

	exts := []session.Extension{
		researcher{model: model, maxSteps: opts.budget.MaxModelCalls},
		web.Tools{Search: searcher(), Fetch: fetcher(opts.allowPrivate)},
		// "Latest" needs today's date, which the model cannot know: every
		// question is followed by the current time (UTC).
		inject.Inject{Sources: []inject.Source{inject.Clock{}}},
		opts.budget,
		todo.Tool{},
		todo.Guard{},
		validate.Reply{MaxContinues: 2},
		toolresult.Truncator{MaxBytes: 24 << 10},
		compact.Compactor{Compact: compact.Model(model)},
	}
	exts = append(exts, rules.Collect(nil, exts...)) // how to keep the todo list
	sess, err := session.Open(ctx, store, session.Latest, exts...)
	if err != nil {
		return err
	}
	st := sess.State()
	isUnfinished := st.LastUserText() != "" && !st.Settled
	switch {
	case isUnfinished && opts.question != "":
		return errors.New("this -dir has an unfinished job; run without a question to finish it first")
	case isUnfinished:
		logf("continuing the unfinished job at step %s\n", st.Head)
	case opts.question == "" && st.Settled:
		// Reprinting the last answer keeps a finished job idempotent.
		_, err := fmt.Println(st.LastAnswer())
		return err
	case opts.question == "":
		return errors.New("give a question")
	default:
		if err := sess.Do(ctx, session.Send{Msg: ai.UserText(opts.question)}); err != nil {
			return err
		}
	}

	var final agent.Event
	shownPlan := todo.List(sess.State())
	for ev, err := range sess.Run(ctx) {
		if err != nil {
			return err
		}
		if ev.Kind == agent.EventIterationStart {
			shownPlan = showPlan(shownPlan, todo.List(sess.State()))
		}
		logProgress(ev)
		if ev.Kind == agent.EventDone {
			final = ev
		}
	}
	switch final.Reason {
	case session.ReasonAborted:
		return errInterrupted
	case session.ReasonError:
		return final.Err
	}
	_, err = fmt.Println(final.Text)
	return err
}

func logf(format string, args ...any) {
	_, _ = fmt.Fprintf(os.Stderr, format, args...) // progress is best effort
}

func logProgress(ev agent.Event) {
	switch ev.Kind {
	case agent.EventModelDone:
		// Text the model writes between tool calls is its reasoning so far.
		if ev.Message != nil && len(ev.Message.ToolCalls()) > 0 {
			if text := strings.TrimSpace(ev.Message.Text()); text != "" {
				logf("%s\n", text)
			}
		}
	case agent.EventToolStart:
		logf("  → %s %s\n", ev.Tool, ev.Args)
	case agent.EventToolDone:
		if ev.Result.IsError {
			logf("  ✗ %s\n", firstLine(ev.Result.Text()))
		}
	case agent.EventCompacted:
		logf("  (older steps summarized to fit the context window)\n")
	case agent.EventDone:
		switch ev.Reason {
		case limit.ReasonModelCalls, limit.ReasonToolCalls, limit.ReasonCost:
			logf("  (%s reached: the answer is what was found so far)\n", strings.ReplaceAll(ev.Reason, "_", " "))
		case agent.ReasonMaxIterations:
			logf("  (step limit reached; the answer may be incomplete)\n")
		case validate.ReasonLength:
			logf("  (the answer was cut at the output limit)\n")
		case validate.ReasonEmpty:
			logf("  (the model gave no answer)\n")
		}
	}
}

// showPlan prints plan unless it equals shown, and returns the plan now shown.
func showPlan(shown, plan []todo.Item) []todo.Item {
	if slices.Equal(shown, plan) {
		return shown
	}
	marks := map[todo.Status]string{
		todo.StatusPending:    " ",
		todo.StatusInProgress: ">",
		todo.StatusCompleted:  "x",
		todo.StatusCancelled:  "-",
	}
	logf("  plan:\n")
	for _, item := range plan {
		logf("    [%s] %s\n", marks[item.Status], item.Content)
	}
	return plan
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

// researcher is the agent: a model and its instructions. The web tools
// come from extension/web.
type researcher struct {
	model    ai.ChatModel
	maxSteps int // model calls per question, to size the circuit breaker
}

func (researcher) Name() string { return "researcher" }

func (r researcher) Install(b *session.Builder) error {
	b.AddModel("main", r.model)
	b.AddSection("system", "You are a careful researcher. Answer the user's question by searching the web "+
		"with web_search and reading the relevant pages with web_fetch; prefer primary sources. "+
		"Finish with a concise answer that cites the URLs you used. "+
		"Say so when the sources do not settle the question.")
	// Only a backstop (it counts per run): the limit extension ends the
	// question first, with an answer.
	b.SetMaxIterations(max(2*r.maxSteps, session.DefaultMaxIterations))
	return nil
}

// searcher tries the configured search providers first: DuckDuckGo needs no
// key, but may answer a bot check.
func searcher() web.Searcher {
	var providers web.Fallback
	keyed := []struct {
		env         string
		newSearcher func(key string) web.Searcher
	}{
		{"PARALLEL_API_KEY", func(key string) web.Searcher { return web.Parallel{APIKey: key} }},
		{"BRAVE_API_KEY", func(key string) web.Searcher { return web.Brave{APIKey: key} }},
		{"TAVILY_API_KEY", func(key string) web.Searcher { return web.Tavily{APIKey: key} }},
		{"EXA_API_KEY", func(key string) web.Searcher { return web.Exa{APIKey: key} }},
		{"SERPER_API_KEY", func(key string) web.Searcher { return web.Serper{APIKey: key} }},
		{"PERPLEXITY_API_KEY", func(key string) web.Searcher { return web.Perplexity{APIKey: key} }},
		{"JINA_API_KEY", func(key string) web.Searcher { return web.Jina{APIKey: key} }},
	}
	for _, k := range keyed {
		if key := os.Getenv(k.env); key != "" {
			providers = append(providers, k.newSearcher(key))
		}
	}
	if u := os.Getenv("SEARXNG_URL"); u != "" {
		providers = append(providers, web.SearXNG{URL: u})
	}
	return append(providers, web.DuckDuckGo{})
}

func fetcher(allowPrivate bool) web.Fetcher {
	if allowPrivate {
		return web.HTTP{Client: &http.Client{Timeout: 30 * time.Second}}
	}
	direct := web.HTTP{} // public addresses only
	key := os.Getenv("PARALLEL_API_KEY")
	if key == "" {
		return direct
	}
	viaParallel := web.Parallel{APIKey: key}
	return web.FetcherFunc(func(ctx context.Context, url string) (web.Page, error) {
		page, err := direct.Fetch(ctx, url)
		// Only a public site answered: private addresses are refused before
		// any status, so their URLs are never sent to Parallel.
		if _, isStatus := errors.AsType[*web.StatusError](err); isStatus {
			return viaParallel.Fetch(ctx, url)
		}
		return page, err
	})
}
