// Command customsearcher shows a custom web.Searcher: web_search that only
// finds pages on a list of sites, such as a product's documentation, by
// wrapping the built-in providers.
//
// Usage:
//
//	export ANTHROPIC_API_KEY=...   # or OPENAI_API_KEY (and OPENAI_BASE_URL), OPENROUTER_API_KEY,
//	                               # AZURE_OPENAI_API_KEY, GEMINI_API_KEY…
//	export SEARCH_SITES=go.dev,pkg.go.dev
//	export BRAVE_API_KEY=...       # optional: search with Brave before DuckDuckGo
//	go run ./examples/customsearcher "How do I cancel a running HTTP request?"
package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/provider"
	"github.com/xlanstar/harness/ai/retry"
	"github.com/xlanstar/harness/extension/web"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
)

// siteSearcher is a web.Searcher: one method that turns a query into hits.
// It asks next for pages on its sites only, and drops any other hit, since
// not every provider honors the site: operator.
type siteSearcher struct {
	next  web.Searcher
	sites []string
}

func (s siteSearcher) Search(ctx context.Context, q web.Query) ([]web.Hit, error) {
	operators := make([]string, len(s.sites))
	for i, site := range s.sites {
		operators[i] = "site:" + site
	}
	q.Text += " (" + strings.Join(operators, " OR ") + ")"
	hits, err := s.next.Search(ctx, q)
	if err != nil {
		return nil, err // the model sees errors as the tool result
	}
	return slices.DeleteFunc(hits, func(hit web.Hit) bool { return !s.isOnSite(hit.URL) }), nil
}

func (s siteSearcher) isOnSite(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, site := range s.sites {
		if host == site || strings.HasSuffix(host, "."+site) {
			return true
		}
	}
	return false
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := run(ctx, strings.Join(os.Args[1:], " "))
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "customsearcher:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, question string) error {
	var sites []string
	for site := range strings.SplitSeq(os.Getenv("SEARCH_SITES"), ",") {
		if site = strings.ToLower(strings.TrimSpace(site)); site != "" {
			sites = append(sites, site)
		}
	}
	if question == "" || len(sites) == 0 {
		return errors.New("usage: SEARCH_SITES=example.com,... customsearcher <question>")
	}
	model, err := provider.FromEnv("", "", provider.WithRetry(retry.Policy{}))
	if err != nil {
		return err
	}
	var providers web.Fallback
	if key := os.Getenv("BRAVE_API_KEY"); key != "" {
		providers = append(providers, web.Brave{APIKey: key})
	}
	providers = append(providers, web.DuckDuckGo{})
	sess, err := session.Open(ctx, memstore.New(), "",
		assistant{model: model, sites: sites},
		web.Tools{Search: siteSearcher{next: providers, sites: sites}}, // web_fetch uses the default fetcher
	)
	if err != nil {
		return err
	}
	if err := sess.Do(ctx, session.Send{Msg: ai.UserText(question)}); err != nil {
		return err
	}
	for ev, err := range sess.Run(ctx) {
		if err != nil {
			return err
		}
		if ev.Kind == agent.EventToolStart {
			fmt.Fprintf(os.Stderr, "→ %s %s\n", ev.Tool, ev.Args)
		}
		if ev.Kind == agent.EventDone {
			if ev.Err != nil {
				return ev.Err
			}
			fmt.Println(ev.Text)
		}
	}
	return nil
}

type assistant struct {
	model ai.ChatModel
	sites []string
}

func (a assistant) Install(b *session.Builder) error {
	b.AddModel("main", a.model)
	b.AddSection("system", "Answer from the pages of "+strings.Join(a.sites, ", ")+
		": find them with web_search, read them with web_fetch, and cite the URLs you used.")
	return nil
}
